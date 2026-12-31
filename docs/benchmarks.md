# Benchmarks

Numbers from `cmd/loadgen`. Re-run them on your own machine and replace these
tables: results depend heavily on hardware, and here the load generator shared
the same two CPU cores as the server, which makes the figures pessimistic.

**Machine:** cloud container, 2 vCPU, 8 GB RAM, Linux, Go 1.27, PostgreSQL 16
on the same machine. Server and load generator on the same host.

## Latency under load

**Load per client:** 1 edit per second (fanned out to the room) and 10 cursor
moves per second. Fan-out latency = time from one client sending an edit to
another client receiving it.

| Run | Connections | p50 | p95 | p99 | max |
|---|---|---|---|---|---|
| 10 rooms × 20 | 200 | 0.40 ms | 1.45 ms | 3.3 ms | 7.8 ms |
| 50 rooms × 20 | 1,000 | 4.7 ms | 29.7 ms | 47 ms | 124 ms |
| 100 rooms × 20 (MVP run) | 2,000 | 820 ms | 4.5 s | 7.0 s | n/a |

At 2,000 connections both cores were saturated (about 80,000 messages per
second in and out, plus the load generator decoding all of them), so latency
collapsed. That is the CPU limit of this setup, not a correctness problem.

## Memory per connection

Measured with 1,000 connections that send almost nothing (0.05 messages per
second each), so the heap holds connection state rather than garbage. The
breakdown comes from a heap profile: `go tool pprof -top
http://localhost:6060/debug/pprof/heap?gc=1` with `SYNCSTREAM_DEBUG_ADDR=localhost:6060`.

| | Heap per connection | Change |
|---|---|---|
| MVP | ~46 KB | |
| WebSocket read buffer 4 KB → 1 KB, write buffers from a shared pool | ~41 KB | −11% |
| HTTP handler returns after the upgrade (frees net/http's per-request state) | ~19 KB | −54% |

Goroutine stacks are separate from the heap: about 13 KB per connection (two
goroutines that start at 8 KB and rarely grow).

What remains, per the profile: the 256-slot reliable queue (~6 KB, allocated
up front), gorilla's connection struct and 1 KB read buffer, and per-room
state shared by the room's members. The room inbox was cut from 1,024 to 256
slots and the replay history now grows on demand instead of reserving 1,000
slots per room.

**The surprise:** the biggest win was not a buffer setting. The profile showed
`bufio.NewReaderSize` still holding about 8 KB per connection after the buffers
were shrunk. That was net/http's own read buffer, kept alive because the
HTTP handler was still running (it called `Serve` and blocked for the whole
connection). Starting `Serve` on its own goroutine and returning lets net/http
drop that state.

## Slow-client isolation

`loadgen -rooms 1 -clients 50 -slow 5 -op-rate 5 -duration 20s`: 50 clients in
one room, 5 of which read one message every 200 ms through a 4 KB socket buffer.

| | Value |
|---|---|
| Slow clients disconnected (4008) | 5 of 5 |
| Healthy clients disconnected | 0 |
| Healthy fan-out latency p50 / p99 / max | 1.3 ms / 4.2 ms / 8.0 ms |

Before the server capped each socket's kernel send buffer at 64 KB, Linux
buffered several megabytes per slow client, so they were never detected within
a 20 s run. Capping it made slowness visible to the room's own queue quickly.

## Server-side latency metrics

`/metrics` has two histograms. Prometheus computes percentiles from them, for
example `histogram_quantile(0.99, rate(syncstream_op_latency_seconds_bucket[1m]))`.

| Metric | What it times |
|---|---|
| `syncstream_op_latency_seconds` | A room receiving an op until its broadcast is queued, including waiting in the inbox. If this grows, a room is overloaded. |
| `syncstream_persist_duration_seconds` | One successful storage write. If this grows, the database is the bottleneck. |

Across these runs, 79% of ops were broadcast within 50 µs of
reaching the room and 99.9% within 10 ms.

## How to reproduce

```bash
make db-up
make run-db                       # terminal 1
make loadgen ARGS="-rooms 10 -clients 20 -duration 30s"
make loadgen ARGS="-rooms 1 -clients 50 -slow 5 -op-rate 5 -duration 20s"
make loadgen ARGS="-rooms 50 -clients 20 -duration 20s -op-rate 0.05 -cursor-rate 0.05"   # memory
```

For more than about 1,000 connections, raise the open-file limit first
(`ulimit -n 65536`), and ideally run the load generator on a different machine.

## Considered and rejected

**Sending only changed cursors** instead of the full presence list would shrink
messages, but it breaks coalescing: if an unsent update is replaced by a newer
one, any cursor that was only in the older update is lost. Full snapshots of
presence can be safely replaced; deltas cannot. Keeping the full list keeps
the slow-client guarantee simple.
