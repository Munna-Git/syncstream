# 0005: Several instances, one owner per room (routing + fenced leases)

**Status:** accepted

## Context

One server process has a CPU and memory limit, and a single process is a
single point of failure. Running several instances is the obvious fix, but
the whole design relies on one goroutine ordering each room's ops (ADR 0001,
0002). If two instances ran the same room, both would hand out sequence
number 42 to different ops and the board would fork ("split brain").

## Options considered

1. **Relay through a message broker** (Redis pub/sub): any instance accepts any
   connection and forwards ops to the room's owner. Needs a new service, an
   extra network hop on every op, and still needs an owner per room.
2. **Route every room to one instance** at the proxy, by hashing the room
   name. No extra hop and no broker, but routing alone cannot guarantee a
   single owner while instances start and stop.
3. **Route + leases with fencing** (chosen): option 2 for the normal path, and
   a lease in Postgres as the safety guarantee.

## Decision

- **Routing:** Caddy picks the instance with `lb_policy query room` (rendezvous
  hashing on the `room` query parameter of `/ws`). When an instance leaves,
  only its rooms move. The room name in the URL is only a hint; the server
  trusts the room inside the signed token.
- **Lease:** before loading a room, an instance must acquire its row in
  `room_leases` (owner, epoch, expires_at). It renews every TTL/3 (TTL 15 s).
  Expiry is compared with the database clock, so server clocks do not matter.
- **Fencing:** every write locks the lease row and checks owner and epoch in
  the same transaction. After a takeover the epoch has changed, so a stale
  owner's writes fail with `ErrLost`, and it closes the room.
- **Handover:** an instance that is refused records itself in `wanted_by`. The
  owner sees this on its next renewal, saves, releases the lease, and tells
  its clients to reconnect; the proxy sends them to the instance that asked.
  This moves a room to wherever routing now points, within about 5 s.
- **Release:** a clean close (idle, shutdown, handover) expires the lease at
  once instead of waiting for the TTL, so failover on deploys is immediate.

## Consequences

- No new infrastructure: Caddy and Postgres were already needed.
- Correctness never depends on routing being right; routing only affects speed.
- A crashed instance's rooms are unavailable for up to one TTL (15 s) until the
  lease expires. Clients retry with backoff and get in after that.
- During a network partition, an owner that cannot renew keeps serving its
  clients until its next write is fenced. Ops it acknowledged in that window
  are lost; clients that saw them get a full `welcome` from the new owner.
- One room is still limited to one instance (one CPU core). Scaling is across
  rooms, which fits a product of many small rooms.
- Every instance must share `SYNCSTREAM_TOKEN_SECRET`.
