# Benchmarks

Numbers from `cmd/loadgen`. Re-run them on your own machine and replace this
table: results depend heavily on hardware, and the load generator here shared
the same two CPU cores as the server, which makes these figures pessimistic.

**Machine:** cloud container, 2 vCPU, 8 GB RAM, Linux, Go 1.27, PostgreSQL 16
on the same machine. Server and load generator on the same host.
**Load per client:** 1 edit per second (fanned out to the room) and 10 cursor
moves per second.

| Run | Connections | Fan-out p50 | p95 | p99 | Heap per connection |
|---|---|---|---|---|---|
| 10 rooms × 20 | 200 | 0.30 ms | 1.26 ms | 3.4 ms | ~94 KB |
| 50 rooms × 20 | 1,000 | 3.3 ms | 22.7 ms | 42 ms | ~100 KB |
| 100 rooms × 20 | 2,000 | 820 ms | 4.5 s | 7.0 s | ~53 KB |

At 2,000 connections both cores were saturated (about 80,000 messages per
second in and out, plus the load generator decoding all of them), so latency
collapsed. That is the capacity limit of this setup, not a correctness problem;
splitting the load generator onto another machine is the next step.

## Slow-client isolation

`loadgen -rooms 1 -clients 50 -slow 5 -op-rate 5 -duration 20s`: 50 clients in
one room, 5 of which read one message every 200 ms through a 4 KB socket buffer.

| | Value |
|---|---|
| Slow clients disconnected (4008) | 5 of 5 |
| Healthy clients disconnected | 0 |
| Healthy fan-out latency p50 / p99 / max | 1.2 ms / 4.2 ms / 8.1 ms |

Before the server capped each socket's kernel send buffer at 64 KB, Linux
buffered several megabytes per slow client, so they were never detected within
a 20 s run. Capping it made slowness visible to the room's own queue quickly.

## How to reproduce

```bash
make db-up
make run-db                       # terminal 1
make loadgen ARGS="-rooms 10 -clients 20 -duration 30s"
make loadgen ARGS="-rooms 1 -clients 50 -slow 5 -op-rate 5 -duration 20s"
```

For more than about 1,000 connections, raise the open-file limit first
(`ulimit -n 65536`), and ideally run the load generator on a different machine.

## Next optimisations to measure

1. **Memory per connection** (~50–100 KB): gorilla's per-connection read and
   write buffers (4 KB each) plus the 256-slot channel. A shared
   `WriteBufferPool` and smaller read buffers should cut this substantially.
2. **Presence fan-out** dominates message volume. Sending only changed cursors
   instead of the full list would shrink it.
