# 0003: Bounded queues, and slow clients are disconnected

**Status:** accepted

## Context

A room broadcasts every op to every member. If one member's network is slow,
messages for it pile up. Three bad outcomes are possible: the broadcast waits
for it (everyone slows down), its queue grows forever (memory runs out), or
some of its messages are silently dropped (its board becomes wrong).

## Decision

Each client has two outbound lanes:

1. **Reliable lane:** a channel of 256 messages for ops, joins and leaves. The
   room adds to it without waiting. If it is full, the client is disconnected
   with close code 4008. It reconnects and catches up with a replay.
2. **Ephemeral lane:** one slot for the latest presence message. A newer one
   replaces an older one, so it never grows and is never a reason to disconnect.

The kernel send buffer of each socket is set to 64 KB, so a slow client fills
our queue within seconds instead of hiding behind megabytes of kernel buffer.

On the way in, backpressure is simply blocking: if a room's inbox is full, the
connection's readPump waits, and TCP slows that sender down.

## Consequences

- Memory per client is bounded.
- One slow client cannot raise latency for others (measured with `cmd/loadgen -slow`).
- A slow client sees periodic reconnects instead of a wrong board.
- 256 is a tunable trade-off: larger survives longer network hiccups, smaller
  frees memory sooner.
