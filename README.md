# SyncStream

A real-time collaboration server in Go. People in the same room see each
other's cursors live and edit a shared board of sticky notes that stays in
sync, survives restarts, and is not slowed down by anyone's bad network.

- **WebSockets** with two goroutines per connection and one goroutine per room
- **Server-ordered edits**: every op gets a sequence number, so every client converges
- **Backpressure**: bounded per-client queues; slow clients are disconnected, nobody else waits
- **Reconnect and catch up** from the last sequence number seen
- **PostgreSQL persistence** with an op log and snapshots, written in the background
- **Graceful shutdown**: save, tell clients to reconnect, then exit
- **Several instances** behind Caddy: rooms routed by hash, one owner per room guaranteed by fenced leases in Postgres
- **Accounts and private rooms**: sign-up and login (PBKDF2, database sessions), owner/editor/viewer roles enforced by the room; guests still welcome in open rooms
- **Measured performance**: ~19 KB heap per connection, latency histograms, pprof

## Run it

Requires Go 1.24+. Docker is optional (only for Postgres).

```bash
# In-memory, no database:
make run                 # or: SYNCSTREAM_DEV=true go run ./cmd/server

# With Postgres:
make db-up               # starts Postgres in Docker
make run-db
```

Open <http://localhost:8080/?room=demo> in two browser windows, join as a
guest with two names, and double-click the board to add a note. Create an
account to make a private room and invite someone as editor or viewer.

Two instances behind a proxy, all in Docker:

```bash
make multi-up            # Postgres + 2 servers + Caddy on http://localhost:8080
docker compose stop app1 # stop one: its rooms fail over to the other
docker compose start app1
make multi-down
```

## Test it

```bash
make race                # all tests with the race detector
make test-db             # also runs the Postgres tests (needs make db-up)
make loadgen ARGS="-rooms 10 -clients 20 -duration 30s"
make loadgen ARGS="-rooms 1 -clients 50 -slow 5 -op-rate 5 -duration 20s"
```

## How it works

```
 Browser ──WebSocket──▶ Gateway ──▶ Client (readPump) ──inbox──▶ Room goroutine ──▶ Persister ──▶ PostgreSQL
    ▲                                                              │
    └──────────── Client (writePump) ◀── send queue ◀──────────────┘
```

When you drag a note: your page moves it immediately and sends an `op`;
readPump validates it; the room gives it the next sequence number, applies it,
and queues the same encoded bytes for everyone; each writePump sends them; the
persister saves the op within a second.

| Doc | What is in it |
|---|---|
| [docs/design.md](docs/design.md) | Goals, non-goals, flows, decisions, failure modes, limits |
| [docs/protocol.md](docs/protocol.md) | Every message and close code |
| [docs/decisions/](docs/decisions) | Why server ordering, room goroutines, backpressure, op log + snapshots |
| [docs/benchmarks.md](docs/benchmarks.md) | Measured latency, memory, slow-client isolation |
| [learn/](learn) | Plain-language walkthroughs of every concept, and interview questions |

## Project layout

```
cmd/server        main: config, storage, hub, HTTP server, graceful shutdown
cmd/loadgen       load generator
internal/config   environment variables
internal/auth     signed room tokens (user, room, role)
internal/accounts users, passwords, sessions, room roles
internal/metrics  Prometheus counters
internal/board    notes and ops (pure logic)
internal/protocol message types and validation
internal/store    in-memory and Postgres storage
internal/lease    room ownership types shared by store and realtime
internal/realtime connections, rooms, hub, persister
internal/gateway  HTTP routes and WebSocket upgrade
web/static        the browser client (plain JavaScript)
deploy/Caddyfile  proxy config for several instances
```

## Configuration

All settings are environment variables; see [.env.example](.env.example).
In production set `SYNCSTREAM_TOKEN_SECRET` (32+ bytes) and `SYNCSTREAM_DATABASE_URL`.

## Deploy

`fly.toml` is ready for Fly.io: `fly launch --no-deploy`, set the two secrets,
`fly deploy`. Any platform that runs a Docker image and supports WebSockets works.

## Future work

Text merging inside a note, accounts and room permissions, a write-ahead
option for zero loss on crashes. See
[design.md section 14](docs/design.md#14-future-work).
