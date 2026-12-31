# Running several instances

**Problem:** SyncStream's correctness rests on one goroutine ordering each
room's ops. With two servers, both could run the same room, both would hand
out seq 42 to different ops, and the board would fork. That is called **split
brain**. How do we get more servers without it?

## The idea in one sentence

The proxy sends every room to one instance (fast path), and a lease in
Postgres guarantees only one instance can run a room (safety net).

## 1. Routing: send a room to the same instance every time

`deploy/Caddyfile`: for `/ws`, Caddy uses `lb_policy query room`. It hashes
the `room` query parameter that the page adds to the WebSocket URL
(`app.js: connect`), so everyone in a room reaches the same instance.

Caddy uses **rendezvous hashing**: each (room, instance) pair gets a score
and the highest score wins. If an instance disappears, only the rooms that
were on it move; every other room stays put. (Plain `hash % n` would move
almost every room when n changes.)

The room in the URL is only a hint. The server still uses the room inside
the signed token, so a wrong hint cannot get anyone into another room.

## 2. Leases: only one owner, ever

Routing is not enough on its own. While an instance restarts, health checks
lag, connections already open stay where they are, and for a few seconds two
instances could each think a room is theirs. So ownership is written down:

```
room_leases: room_id | owner          | epoch | expires_at | wanted_by
             demo    | app1-3fa9c2d1  | 7     | 12:00:15   |
```

- **Acquire** (`room.go: load`, `postgres.go: AcquireLease`): before loading a
  room, insert or take over the row. It succeeds only if the row is free,
  expired, or already ours. The epoch goes up by one each time the owner changes.
- **Renew** (`persister.go: renew`): every 5 s (TTL/3) the owner pushes
  `expires_at` 15 s ahead.
- **Database clock:** expiry uses Postgres's `now()`, never a server's clock,
  so two servers with different clocks still agree.

## 3. Fencing: the part most designs forget

Picture instance A freezing for 20 s (a long GC pause, or its network to the
database drops). Its lease expires, B takes the room with epoch 8. Then A wakes
up, still believing it owns the room, and writes. Expiry alone cannot stop that.

So every write checks the epoch in the same transaction
(`postgres.go: checkLease`):

```sql
SELECT 1 FROM room_leases WHERE room_id = $1 AND owner = $2 AND epoch = $3 FOR UPDATE
```

A's write carries epoch 7, the row says 8, so the write is refused with
`lease.ErrLost`. A's persister signals the room, which closes and sends its
clients to reconnect, and they land on B. The epoch is called a **fencing
token**. `FOR UPDATE` locks the row, so a takeover and a write can never
interleave: the takeover waits for the write's transaction, or the write sees
the new epoch.

## 4. Handover: moving a room to where routing points

When an instance comes back, rendezvous hashing sends its old rooms back to
it, but another instance still owns them. The returning instance is refused
and writes its name into `wanted_by`. On the owner's next renewal it sees the
request, saves, releases the lease, and tells its clients to reconnect (the
same path as a graceful restart). They reconnect through Caddy to the
instance that asked. Measured: about 5 s from the refusal to the room moving.

## 5. Release on clean close

Idle close, shutdown and handover all expire the lease right away
(`persister.go: release`), so the next instance does not wait 15 s. After a
crash there is no release, so the room waits for the lease to expire; clients
retry with backoff in the meantime (close code 1013).

## How it was tested

- `realtime/instances_test.go`: two hubs share one store (two servers, one
  database). One owner at a time; handover moves the room and keeps its data;
  an instance cut off from renewing loses the room and its next write is fenced.
- `store/contract_test.go`: the same lease rules against the in-memory store
  and real Postgres.
- By hand with real Caddy and two processes: stop the owner, the browsers
  fail over and keep the note; start it again, a new visitor triggers a
  handover, everyone ends on the returning instance, editing still syncs.

## Questions to answer without notes

1. What is split brain, and why would it break SyncStream specifically?
2. Why route by room hash *and* use leases? What does each give you?
3. Why rendezvous hashing instead of `hash(room) % n`?
4. A paused instance wakes up after its lease expired. What stops it from corrupting the room?
5. Why compare expiry with the database clock?
6. What happens to a room when its instance crashes? How long until it is back?
7. How does a room move back to an instance that restarts?
