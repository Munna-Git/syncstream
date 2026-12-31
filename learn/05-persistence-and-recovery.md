# Persistence and recovery

**Goal:** rooms survive restarts, without the database slowing down live edits.

## What is stored (`internal/store/migrations/001_init.sql`)

- `room_ops`: every accepted op. Primary key `(room_id, seq)`.
- `room_snapshots`: the whole board at some seq. The newest 3 are kept, and
  ops at or below the oldest of them are deleted in the same transaction
  (retention): no load can ever need them.

**Loading a room** = newest snapshot, then every op with a higher seq, applied
in order (`room.go: load`). The snapshot keeps loading fast; the ops make it exact.

## Memory first, database second

The room applies and broadcasts an op immediately, then adds it to a
`pending` list. Its persister goroutine does the slow part:

1. Every second, or once 100 ops are waiting, the room hands `pending` to the
   persister with a non-blocking send (`room.go: flush`).
2. Every 200 ops, or every 30 s if anything changed, the job also includes a
   snapshot.
3. The persister writes ops first, then the snapshot, strictly in order.

The database is off the hot path: a slow query delays saving, never editing.

## Retries and idempotency

If a write fails, the persister retries after 100 ms, 200 ms, 400 ms … up to
5 s between tries (exponential backoff, so a struggling database is not
hammered). Retries are safe because writes are **idempotent**:
`INSERT … ON CONFLICT (room_id, seq) DO NOTHING`. If an earlier attempt
actually succeeded but the reply was lost, the retry inserts nothing.

The batch insert is a single statement with many rows
(`($1,…,$6), ($7,…,$12) …`), so 100 ops cost one round trip, not 100.

## When the database is down for a long time

Pending ops would grow forever. Past 10,000 unsaved ops the room drops them and
marks a snapshot as needed: one snapshot at the current seq contains
everything those ops did. The op log then has a gap, so `load` replays only
while seqs are consecutive (`board.ApplyAll` stops at a gap). Correct state,
bounded memory, at the cost of history detail.

## Crash versus graceful restart

| Event | What happens | Data lost |
|---|---|---|
| Graceful (SIGTERM) | Each room saves and waits for the write, then closes sockets with 1012 | None |
| Room idle for 30 s | Saves, waits, then leaves the hub | None |
| Crash (kill -9, out of memory) | Nothing runs | Ops since the last flush, about 1 s |

After a crash a client may hold a higher seq than the server. The room sees
`last_seq > board.Seq` and sends a full `welcome` instead of a replay, so the
client resets to the server's truth.

To lose nothing even on a crash, you would write each op before broadcasting
it (a write-ahead log), and pay the database latency on every edit. That is
the trade-off to name in an interview.

## Schema changes

`postgres.go: migrate` runs each `migrations/NNN_*.sql` file once, inside a
transaction, recording it in `schema_migrations`. A Postgres advisory lock
stops two server instances from migrating at the same moment.

## Tests

`store/contract_test.go` defines what any store must do. The same suite runs
against the in-memory store and real Postgres, so they cannot drift apart.
`room_test.go: TestIdleRoomSavesAndReloads` and
`TestShutdownAsksClientsToReconnectAndSaves` cover the save-then-close paths.

## Questions to answer without notes

1. Why snapshots *and* an op log? What if you had only one of them?
2. What makes the inserts safe to retry?
3. How much can be lost in a crash, and how would you make it zero?
4. Why must an idle room save before it leaves the hub?
5. The database is down for ten minutes. What do users notice?
