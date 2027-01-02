# SyncStream design document

| | |
|---|---|
| Status | MVP implemented |
| Author | Munna |
| Last updated | 2026-12-30 |

## 1. Summary

SyncStream is a real-time collaboration server written in Go. People join a room
over a WebSocket, see each other's cursors live, and edit a shared board of
sticky notes. The server gives every edit a sequence number, so all clients
end up with the same board. It keeps the room in memory for speed and saves it
to PostgreSQL in the background.

The engineering focus is on what makes long-lived, stateful connections hard:
fan-out to many clients, slow clients, ordering, reconnecting, and restarting
without losing data.

## 2. Goals

1. **Live sync.** A change made in one browser shows up in every other browser
   in the same room. Target: p99 under 50 ms on one server instance with
   5,000 connections.
2. **Everyone converges.** After any mix of concurrent edits, every client and
   the server hold exactly the same board.
3. **Slow clients are isolated.** One client on a bad network cannot raise
   latency for anyone else in the room.
4. **Reconnect without loss.** A client that drops for a few seconds catches up
   on exactly the edits it missed.
5. **Restarts are invisible.** A deploy saves every room, tells clients to
   reconnect, and loses no acknowledged edit.
6. **Observable and testable.** Every behaviour above has an automated test,
   and the server reports metrics for it.

## 3. Non-goals (for the MVP)

- **Offline editing and CRDTs.** Clients must be online to edit. See decision D1.
- **Character-level text merging.** Two people typing in the same note at the
  same moment: the later edit replaces the earlier one.
- **Splitting one room across instances.** Several instances are supported
  (section 7.6), but each room runs on exactly one of them. Scaling is across rooms.
- **Social login, email verification, password reset.** Accounts are
  username and password only.
- **Rich content:** drawing, images, undo/redo.

## 4. Users and main flows

- **Participant:** opens a room link, picks a name, adds and moves notes, sees
  others' cursors.
- **Operator:** deploys the server, watches metrics, restarts it safely.
- **Integrating app:** gets tokens from `POST /api/token` with an API key and
  opens WebSockets on behalf of its users.

## 5. Requirements

### Functional

| ID | Requirement |
|---|---|
| F1 | Short-lived signed tokens authorise one user for one room. |
| F2 | Join, leave, and a list of who is in the room. |
| F3 | Live cursors for everyone in the room. |
| F4 | Create, move, edit, delete notes; every client sees the same result. |
| F5 | Invalid edits (for example, moving a deleted note) are rejected only to the sender. |
| F6 | Reconnecting clients receive the ops they missed, or the full board if too far behind. |
| F7 | Rooms survive server restarts. |
| F8 | Health, readiness and metrics endpoints. |
| F9 | Accounts: sign up, sign in, sign out; guests may still join open rooms. |
| F10 | Private rooms: the owner invites users as editor or viewer; nobody else may join. |
| F11 | Viewers see everything live but cannot change the board. |

### Non-functional

| Area | Target |
|---|---|
| Latency | p99 fan-out under 50 ms at 5,000 connections per instance |
| Isolation | A slow client is disconnected within seconds; others' p99 is unchanged |
| Durability, graceful restart | No acknowledged op lost |
| Durability, crash | At most about 1 second of acknowledged ops lost (flush interval) |
| Memory | Bounded per client: fixed send queue, fixed kernel send buffer |
| Abuse | Per-connection rate limit, message size limit, room size limit |

## 6. Design overview

```
 Browser ──WebSocket──▶ Gateway ──▶ Client (readPump) ──inbox──▶ Room goroutine ──▶ Persister ──▶ PostgreSQL
    ▲                                                              │
    └──────────── Client (writePump) ◀── send queue ◀──────────────┘
```

| Component | Responsibility | Concurrency |
|---|---|---|
| `gateway` | HTTP routes, token check, WebSocket upgrade, health, metrics, static files | one goroutine per HTTP request |
| `realtime.Client` | one connection: read, decode, rate-limit; write queued messages and pings | two goroutines per connection |
| `realtime.Room` | owns the board, members, cursors, recent-op history; sequences and broadcasts ops | one goroutine per room |
| `realtime.Hub` | finds or creates rooms; starts and stops them | a mutex around the rooms map only |
| `realtime.persister` | writes ops and snapshots, with retries; keeps the room's lease alive | one goroutine per room |
| `lease` | shared types for room ownership between instances | none |
| Caddy (`deploy/Caddyfile`) | proxy in front of several instances; routes each room to one of them | separate process |
| `board` | the notes and the rules for changing them; pure and deterministic | none |
| `accounts` | users, password hashing, sessions, room roles (one `RoleIn` function) | none |
| `store` | Postgres and in-memory implementations of load, append, snapshot | `database/sql` pool |

**Ownership rule:** room data is touched only by the room goroutine. Everyone
else sends it messages on channels. This removes locks from the hot path and
makes the order of edits well defined: it is the order the room receives them.

## 7. Key flows

### 7.1 Joining

1. The page calls `POST /api/token {user, room}` and gets a token valid for 60 s.
2. It opens `GET /ws?token=…`. The gateway verifies the HMAC signature and expiry,
   then upgrades.
3. The page sends `hello {session, last_seq}`. `session` is random per page load
   and stays the same across reconnects.
4. The room replies with `replay` (only the missed ops) if `last_seq` is still
   in its in-memory history of 1,000 ops, otherwise `welcome` (the full board).
5. Others get `user_joined`, unless this is the same session reconnecting, in
   which case the old "ghost" connection is closed with 4003.

### 7.2 Making an edit

1. The page applies the op locally at once (optimistic) and keeps it as pending.
2. readPump decodes and validates it (in parallel with every other connection).
3. The room applies it to the board. On success it assigns `seq = board.seq + 1`,
   records it in history and pending-save list, encodes the broadcast once, and
   queues the same bytes for every member, including the sender (that echo is
   the acknowledgement).
4. On failure only the sender gets `op_rejected`; no sequence number is used.
5. Every client applies ops in `seq` order. A client that sees a gap reconnects
   instead of guessing.

### 7.3 Presence

Cursor messages update an in-memory map. Every 50 ms, if anything changed, the
room encodes one `presence` message and puts it in each client's single-slot
"ephemeral" lane, replacing any unsent older one.

### 7.4 Saving

Every second (or after 100 ops) the room hands its unsaved ops to its persister
without blocking. Every 200 ops (or 30 s if changed) it also hands over a
snapshot of the whole board. The persister writes in order and retries with
backoff. Loading a room = newest snapshot + ops after it.

### 7.5 Graceful shutdown

On SIGTERM: report not ready → each room sends `reconnect {after_ms}` with a
random 0.5–3 s delay → saves everything and waits for the write → closes every
socket with 1012 → HTTP server stops. Clients reconnect after their delay and
receive a `replay` from the new process.

### 7.6 Several instances

Caddy hashes the `room` query parameter of `/ws` (rendezvous hashing), so a
room's connections reach one instance. Before loading a room, an instance
acquires its lease in Postgres (`room_leases`: owner, epoch, expiry by the
database clock) and renews it every 5 s. Every write checks owner and epoch in
the same transaction, so an instance that lost the room can no longer write
(fencing). An instance that is refused asks for the room (`wanted_by`); the
owner saves, releases, and sends its clients to reconnect, and routing takes
them to the instance that asked. See [ADR 0005](decisions/0005-multiple-instances.md).

### 7.7 Accounts and roles

A user signs in (password checked against a PBKDF2 hash; a session cookie is
set, its hash stored). When the page asks for a room token, the gateway
works out the role (owner, editor, viewer, or refused) from room ownership
and membership, and signs it into the token. The room rejects ops from
viewers. Guests get `guest-<name>` and only open rooms. See
[ADR 0006](decisions/0006-accounts-and-permissions.md).

## 8. Protocol and data model

The full message list and close codes are in [protocol.md](protocol.md).

PostgreSQL tables: `users`, `sessions`, `rooms` (with owner and private flag), `room_members`, `room_leases (room_id)`, `room_ops (room_id, seq)` primary key,
`room_snapshots (room_id, seq)` primary key. The primary keys make writes
idempotent: a retried insert does nothing.

## 9. Key decisions

| # | Decision | Alternatives considered | Why |
|---|---|---|---|
| D1 | Server assigns sequence numbers | CRDTs | Far simpler, deterministic, and enough when clients are online. Cost: no offline editing. [ADR 0001](decisions/0001-server-ordering.md) |
| D2 | One goroutine owns each room | A mutex around shared room state | No locks on the hot path; ordering is free; no deadlocks between rooms. Cost: one room is limited to one CPU core. [ADR 0002](decisions/0002-room-goroutine.md) |
| D3 | Two-lane send queue; disconnect when the reliable lane is full | Unbounded queues; blocking broadcast; dropping ops | Bounded memory, and no one waits for the slowest client. [ADR 0003](decisions/0004-backpressure.md) |
| D4 | Op log + periodic snapshots, written asynchronously | Write every op before broadcasting; snapshots only | Fast broadcasts, exact replay, bounded load time. Cost: a crash can lose about 1 s. [ADR 0004](decisions/0004-oplog-and-snapshots.md) |
| D5 | Session ID chosen by the page, kept across reconnects | A new identity on every connection | Lets the server recognise a reconnect, replace ghost connections, and lets the page match its own echoed ops. |
| D6 | Ops are idempotent by design | Exactly-once delivery | Re-sending a pending op after a reconnect is safe: a duplicate create or delete is rejected, a repeated move or edit is harmless. |
| D7 | `database/sql` + `lib/pq` | pgx | Standard interface, zero transitive dependencies; switching drivers touches one file. |
| D8 | Plain JavaScript client served from the Go binary | React + a build step | One deployable artifact; the client is a test harness, not the product. |
| D9 | Token in the WebSocket URL query | Cookie; first-message auth | Browsers cannot set headers on WebSockets. 60 s lifetime limits leaks from logs. |
| D11 | Database sessions with hashed tokens; PBKDF2 passwords; role checked once per connection and carried in the token | Signed session cookies; bcrypt or argon2; a permission check on every op | Real logout; standard library only; no database query on the hot path. Cost: role changes apply on reconnect. [ADR 0006](decisions/0006-accounts-and-permissions.md) |
| D10 | Several instances: route rooms by hash at the proxy, guarantee one owner with fenced leases in Postgres | Redis pub/sub relay; routing only | No new service, no extra hop per op, and correctness never depends on routing. [ADR 0005](decisions/0005-multiple-instances.md) |

## 10. Failure modes

| Failure | How it is detected | What the system does | Impact |
|---|---|---|---|
| Client on a slow network | Its reliable queue (256) fills | Room disconnects it with 4008; it reconnects and replays | Others unaffected; that client sees a brief reconnect |
| Client vanishes without closing (Wi-Fi drop) | No pong for 60 s | Read deadline fails; connection cleaned up; `user_left` sent | Ghost cursor for up to 60 s (or replaced at once if the same page reconnects) |
| Network write hangs | 10 s write deadline | writePump exits and closes the socket | Same as above |
| Client floods messages | Token bucket (50/s, burst 100) | Closed with 4029 | None for others |
| Malformed or oversized message | Decode error; 16 KB read limit | Closed with 4002 | None for others |
| Invalid op for current board | `board.Apply` error | `op_rejected` to sender only | Sender's optimistic change is rolled back |
| Client misses ops | Gap in `seq` | Client reconnects; server sends `replay` or `welcome` | Brief reconnect |
| Database slow or down | Write errors | Persister retries with backoff (100 ms → 5 s); live editing continues; after 10,000 unsaved ops they are replaced by a snapshot | Durability reduced while down; latency unaffected |
| Database down when a room is first opened | Load error | Join refused with 1013; client retries with backoff | Room unavailable until the database returns |
| Server crash (kill -9, OOM) | n/a | On restart, rooms load the last saved state | Up to about 1 s of acknowledged ops lost; clients that were ahead receive a full `welcome` |
| Graceful restart (deploy) | SIGTERM | Save, `reconnect` with jitter, close 1012 | No data loss; 0.5–3 s pause per client |
| Two connections claim the same session | Same session, different user | Second is refused with 4002 | Prevents kicking someone else out |
| Same page reconnects before the old socket times out | Same session, same user | Old connection closed with 4003, replaced quietly | No join/leave noise |
| Reconnect storm after restart | n/a | Random 0.5–3 s delays; exponential backoff with jitter on errors | Load spread out |
| Too many connections | Active connection count | New upgrades get HTTP 503 | New users wait; existing users unaffected |
| One of several instances crashes | Its leases stop being renewed | Caddy health checks stop routing to it; after the lease expires (≤15 s) another instance takes each room | Rooms on it unavailable up to 15 s; clients retry (1013) |
| Instance restarts or is added | Routing now points some rooms at it | It is refused, asks for the room; the owner hands over within about 5 s | Clients of those rooms reconnect once |
| Owner cut off from the database or paused | Its renewals fail; lease expires | Another instance takes over with a higher epoch; the old owner's next write is refused and it closes the room | Ops it acknowledged after losing the lease are lost; its clients get a full `welcome` |

## 11. Limits

| Limit | Value | Reason |
|---|---|---|
| Message from client | 16 KB | Bounds memory per read |
| Notes per board | 500 | Bounds board size and `welcome` size |
| Text per note | 500 characters | Same |
| Members per room | 50 (configurable) | Fan-out cost grows with room size |
| Reliable queue per client | 256 messages | Bounds memory per slow client |
| Kernel send buffer per socket | 64 KB | Makes slowness visible to the room quickly, and caps kernel memory |
| History for replay | 1,000 ops per room, grown on demand | Bounds memory; older reconnects get the full board |
| Room inbox | 256 messages | Absorbs bursts; when full, senders wait |
| Saved snapshots | newest 3 per room; ops older than the oldest are deleted | Storage stays bounded per room |
| Token lifetime | 60 s | Limits damage from a leaked URL |

## 12. Security

- Tokens: HMAC-SHA256, constant-time comparison, expiry checked, names and role validated.
- Passwords: PBKDF2-HMAC-SHA256, 600,000 iterations, per-password salt; unknown
  usernames cost the same time and return the same error as wrong passwords.
- Sessions: random token in an `HttpOnly`, `SameSite=Lax` (and `Secure` on HTTPS)
  cookie; only its SHA-256 is stored; logout deletes it.
- CSRF: `SameSite=Lax` plus `Content-Type: application/json` required on every change.
- Login and sign-up rate limited per client IP.
- Roles enforced by the room, not only hidden in the page.
- A backend can get tokens for any user with an API key (`X-API-Key`), compared in constant time.
- Origin check on WebSocket upgrade prevents cross-site WebSocket hijacking.
- All client input is validated (types, ranges, lengths, UTF-8) before it reaches a room.
- Limits in section 11 cap the cost one client can impose.
- Docker image is distroless and runs as a non-root user.
- Not built: TLS termination (Caddy does it, see deployment), email
  verification, password reset, kicking a removed member's live connection.

## 13. Observability and testing

**Metrics** at `/metrics` (Prometheus format): active connections and rooms,
messages received and queued, ops applied and rejected, presence updates
coalesced, slow-client and rate-limit disconnects, ops and snapshots saved,
storage errors, goroutines, heap and stack memory, plus two latency
histograms: op handling inside the room, and storage writes. **Profiling:**
Go's pprof on a separate, private address when `SYNCSTREAM_DEBUG_ADDR` is set.
**Logs** are JSON via `log/slog`, with room and user on every line.
**Health:** `/healthz` (process alive) and `/readyz` (accepting traffic and
database reachable).

**Tests**

| Kind | Examples |
|---|---|
| Unit | token signing and expiry; board rules; protocol decoding; history ring; token bucket; queue lanes |
| Property-style | the same ops always give the same board; snapshot + tail equals the live board |
| Room behaviour (no sockets) | ordering; rejection; replay; ghost replacement; slow-client isolation; presence coalescing; idle save and reload; graceful shutdown |
| Concurrency | 8 clients sending conflicting ops under `-race` all converge |
| Storage contract | the same test suite runs against the in-memory store and real Postgres |
| End to end | real HTTP server and WebSockets: sync, bad token 4001, bad message 4002, rate limit 4029, origin check |
| Load | `cmd/loadgen`: thousands of clients, fan-out latency percentiles, slow-client experiment |

## 14. Future work

1. **Text merging** inside a note (an RGA or Yjs-style CRDT for that one field).
2. **Write-ahead option:** save each op before broadcasting it, for rooms that
   cannot lose even 1 s, at the cost of latency.
3. **Live permission changes:** disconnect a member the moment they are removed.
4. **Faster failover after a crash:** a shorter lease TTL, at the cost of more
   renewal writes.
