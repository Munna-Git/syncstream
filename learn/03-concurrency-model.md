# The concurrency model

Three kinds of goroutine do all the work. Knowing who owns what is the key to
the whole project.

| Goroutine | How many | Owns | Code |
|---|---|---|---|
| readPump | 1 per connection | reading from its socket | `realtime/client.go` |
| writePump | 1 per connection | writing to its socket | `realtime/client.go` |
| room | 1 per active room | the board, members, cursors, history | `realtime/room.go: run` |
| persister | 1 per active room | writing that room to storage | `realtime/persister.go` |

## Why two goroutines per connection

gorilla/websocket allows one reader and one writer at a time. Splitting them
means a write stuck on a slow network never stops us from reading (and
noticing a disconnect), and reading never delays writes. readPump also does
the CPU work of decoding and validating JSON, so that work runs in parallel
across all connections instead of inside the room.

## Why one goroutine per room (the actor pattern)

The room's data is touched by one goroutine only. Everyone else sends it
messages on channels:

```go
select {
case req := <-r.joinCh:  ...
case c   := <-r.leaveCh: ...
case in  := <-r.inbox:   ...   // ops and cursors from readPumps
case <-presenceTick.C:   ...
case <-flushTick.C:      ...
case <-r.stopCh:         ...
}
```

Consequences:

- **No locks on room data.** No lock contention, no forgotten unlocks, no deadlocks.
- **Ordering for free.** The order the room reads its inbox is the order of ops.
- **The room must never block.** Every send it makes is non-blocking
  (`queue.go: push`, `persister.trySubmit`). If the room ever waited on one
  client or the database, everyone in the room would wait.
- **Limit:** one room uses at most one CPU core. Fine for rooms of 50 people;
  different rooms run on different cores.

## The only mutex

`Hub` keeps a map from room ID to room, protected by a mutex held for a few
lines. Never held while waiting on a room.

## The tricky part: a room closing while someone joins

An empty room closes after 30 s idle. A join might grab the room pointer just
as it closes. The solution (`hub.go: Join`, `room.go: join`):

1. The room saves everything **before** removing itself from the hub. So any
   new room for the same ID loads complete data.
2. `room.join` sends on `joinCh` *or* notices `done` closed, using `select`.
   A closed room returns `errRoomGone`, and the hub retries with a fresh room.
3. Join requests carry a buffered reply channel, so the room never blocks replying.

## Channels you should be able to explain

| Channel | Buffer | Why that size |
|---|---|---|
| `joinCh`, `leaveCh`, `stopCh` | 0 | The sender should wait until the room takes it |
| `inbox` | 1024 | Absorbs bursts; when full, readPump waits (backpressure on the way in) |
| `sendQueue.reliable` | 256 | Bounded outbound queue; full means "too slow" |
| `sendQueue.wake` | 1 | A doorbell: "the presence slot has something" |
| `persister.jobs` | 64 | Room hands over work without waiting |
| `done` channels | 0, closed once | Closing a channel wakes every waiter at once |

## Happens-before, briefly

`sendQueue.close` writes `closeCode` and then closes `done`. writePump reads
`closeCode` after `<-done`. Go guarantees that closing a channel happens before
a receive that observes the close, so writePump sees the right value without
a lock. The race detector (`go test -race`) checks claims like this.

## Questions to answer without notes

1. Why two goroutines per connection and not one?
2. What would go wrong if the room did a blocking send to a client?
3. Actor goroutine versus a mutex around the room: trade-offs?
4. How does a join avoid landing in a room that is closing?
5. Which goroutine closes the connection, and how do the others find out?
