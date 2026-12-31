# 0004: Op log plus snapshots, saved in the background

**Status:** accepted

## Context

Rooms must survive restarts, but writing to the database before every
broadcast would add the database's latency to every edit.

## Decision

- The room keeps the board in memory and broadcasts first.
- A per-room persister goroutine writes accepted ops in batches (every second
  or every 100 ops) and a full snapshot every 200 ops or 30 seconds.
- Loading a room means: newest snapshot, then every op with a higher seq.
- Writes are idempotent (`ON CONFLICT DO NOTHING` on `(room_id, seq)`), so
  retries after timeouts are safe.
- If storage falls more than 10,000 ops behind, the pending ops are replaced by
  a snapshot, which contains their combined effect.
- Graceful shutdown and idle room close wait for the final write.

## Consequences

- Edits are as fast as memory; the database is off the hot path.
- A crash can lose the ops of the last flush interval (about 1 s). A graceful
  restart loses nothing.
- Load time stays bounded because replay starts from a recent snapshot.
- The op log doubles as an audit trail of who changed what.
- Alternative for stricter durability: write each op before broadcasting
  (a write-ahead log), at the cost of database latency on every edit.
