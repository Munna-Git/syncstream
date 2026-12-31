# Backpressure and slow clients

**Backpressure** is what a system does when data arrives faster than some part
of it can handle. Ignore it and you get either unbounded memory growth or one
slow part slowing everything down.

## The scenario

A room has 50 people. One is on a train with bad 3G. Every op must go to all
50. The slow person can only receive a few messages per second.

Three naive designs, and why each fails:

| Design | What happens |
|---|---|
| Broadcast waits for each send | Everyone in the room moves at the slow person's speed |
| Unbounded queue per client | The slow person's queue grows until the server runs out of memory |
| Drop messages that do not fit | The slow person's board silently becomes wrong forever |

## What SyncStream does (`realtime/queue.go`)

Each client has two outbound lanes, because messages come in two kinds:

**Reliable lane** (ops, joins, leaves): a channel with room for 256 messages.
The room adds with a non-blocking send:

```go
select {
case q.reliable <- msg: return true
default:               return false // full
}
```

If it is full, the room disconnects that client with close code 4008 and moves
on (`room.go: broadcastExcept`). The client reconnects, sends its `last_seq`,
and receives only what it missed. So: bounded memory, nobody waits, and the
slow client's board is still correct.

**Ephemeral lane** (presence): a single slot. A new presence message replaces
the unsent old one (`setEphemeral` uses an atomic swap). Only the latest cursor
position matters, so a slow client just skips stale frames. This lane can
never overflow, so it is never a reason to disconnect anyone. The room also
batches cursor moves: ten moves within 50 ms become one message.

## The hidden buffer: the kernel

Between writePump and the network sits the operating system's socket send
buffer. Linux grows it automatically up to several megabytes. During testing,
slow clients were never detected in a 20-second run because the kernel was
quietly buffering for them. The fix (`client.go: NewClient`) caps it at 64 KB
per socket. Now slowness reaches our own queue within seconds, where the room
can act, and kernel memory per connection is bounded too. This is a good story
to tell: a test exposed it, a measurement confirmed it.

## Backpressure on the way in

If a room's inbox (256 messages) fills up, readPump simply waits. While it waits it
does not read from the socket, the kernel's receive buffer fills, and TCP
tells the sender to slow down. Blocking is the right tool here because it
slows only the sender, which is the one causing the load.

Plus two hard limits: a token bucket (50 messages per second, bursts of 100,
`ratelimit.go`) closes floods with 4029, and a 16 KB message size limit.

## Proof

`room_test.go: TestSlowClientIsDisconnectedOthersUnaffected` and the load
generator: `loadgen -rooms 1 -clients 50 -slow 5 -op-rate 5` disconnects all 5
slow clients while healthy clients keep a p99 of a few milliseconds
(`docs/benchmarks.md`).

## Questions to answer without notes

1. One client in a room of 500 is on 3G. What happens, step by step?
2. Why is it fine to drop presence updates but not ops?
3. Why disconnect the slow client instead of dropping some of its messages?
4. What is the kernel send buffer, and why did we shrink it?
5. How is backpressure handled on the way *in*?
