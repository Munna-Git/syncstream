# Performance: measuring and cutting memory

The rule this batch follows: **measure, find the biggest cost, fix it,
measure again.** Guessing would have picked the wrong fix.

## Memory per connection: 46 KB → 19 KB

A WebSocket server's capacity is mostly limited by memory per connection,
because most connections are idle most of the time.

**Step 1, measure.** Run 1,000 near-idle connections with the load generator
and read the heap (`go_memstats_heap_inuse_bytes` on `/metrics`): about 46 KB
each.

**Step 2, the obvious fix.** gorilla/websocket gave each connection a 4 KB read
buffer and a 4 KB write buffer for its whole life. Now
(`gateway.go: New`): a 1 KB read buffer (bigger messages still work, they are
read in more steps), and write buffers borrowed from a shared `sync.Pool` only
while a message is being written. Result: 41 KB. Only 11% better.

**Step 3, profile instead of guessing.** With `SYNCSTREAM_DEBUG_ADDR=localhost:6060`:

```bash
go tool pprof -top -sample_index=inuse_space "http://localhost:6060/debug/pprof/heap?gc=1"
```

The top line was still `bufio.NewReaderSize`, about 8 KB per connection, even
though our read buffer was now 1 KB. That buffer belonged to **net/http**: each
HTTP connection has its own read buffer and request state, kept alive while
the handler runs. Our handler called `client.Serve`, which blocks for the
whole life of the WebSocket, so that state was never freed.

**Step 4, the real fix.** `gateway.go: handleWebSocket` now starts
`go client.Serve(...)` and returns. After a hijack (the upgrade), net/http
does not need that state, so returning lets it be garbage collected. Result:
19 KB. Plus about 13 KB of goroutine stacks (two goroutines per connection).

**What is left** (from the same profile): the 256-slot reliable queue (a
channel allocates its whole buffer up front, about 6 KB), gorilla's connection
struct, and shared per-room state. Two room-level costs were also cut: the
inbox from 1,024 to 256 slots, and the replay history now grows as ops arrive
instead of reserving 1,000 slots for every room.

## Latency you can see in production

The load generator measures latency from outside. In production you need it
from inside. `internal/metrics/histogram.go` adds a **histogram**: a count per
bucket (≤50 µs, ≤100 µs, … ≤1 s). Prometheus turns bucket counts into
percentiles across many servers, which averages cannot do (the average of two
servers' p99s is meaningless).

- `syncstream_op_latency_seconds`: time from the room receiving an op to its
  broadcast being queued. It includes waiting in the inbox, so it is the
  first number to rise when a room is overloaded.
- `syncstream_persist_duration_seconds`: one storage write. Rising means the
  database is the bottleneck.

`Observe` is a few atomic adds, cheap enough to run on every op.

## Retention

Loading a room only ever needs the newest snapshot and the ops after it. So
when a snapshot is saved, the store keeps the newest 3 snapshots and deletes
ops at or below the oldest of them, in the same transaction
(`postgres.go: SaveSnapshot`). Storage per room stays bounded no matter how
long the room lives. The same rule is in the in-memory store, and the shared
contract test checks both.

## Profiling safely

`net/http/pprof` exposes stack traces and heap contents, and a CPU profile
costs real CPU. So it is served on a separate address, off by default, and
should be bound to `localhost` and reached through an SSH tunnel on a real
server, never on the public port.

## Considered and rejected

Sending only *changed* cursors would shrink presence messages, but it breaks
coalescing: if an unsent update is replaced by a newer one, any cursor that
was only in the older update is lost. A full presence list can always be
replaced safely. Simplicity of the slow-client guarantee won.

## Questions to answer without notes

1. How did you find the biggest memory cost, and why was it not the buffer you tuned first?
2. Why does returning from the HTTP handler free memory?
3. What is a histogram metric, and why not just report the average latency?
4. Why can ops older than the oldest snapshot be deleted safely?
5. Why not send cursor deltas?
6. Why is pprof on a separate, private address?
