// Package metrics exposes counters and gauges in the Prometheus text format.
//
// Prometheus scrapes GET /metrics every few seconds and stores each number as
// a time series. A counter only goes up (messages sent so far); a gauge goes
// up and down (connections open right now).
//
// A histogram (histogram.go) records durations in buckets, so Prometheus can
// compute percentiles such as p99.
//
// This is a deliberately small hand-written version instead of the official
// client library, so there is nothing hidden: each metric is a set of atomic
// integers and the handler prints them.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sync/atomic"
)

// Counter is a value that only increases.
type Counter struct {
	name, help string
	v          atomic.Int64
}

func (c *Counter) Inc()         { c.v.Add(1) }
func (c *Counter) Add(n int64)  { c.v.Add(n) }
func (c *Counter) Value() int64 { return c.v.Load() }

// Gauge is a value that can go up and down.
type Gauge struct {
	name, help string
	v          atomic.Int64
}

func (g *Gauge) Inc()         { g.v.Add(1) }
func (g *Gauge) Dec()         { g.v.Add(-1) }
func (g *Gauge) Value() int64 { return g.v.Load() }

type metric interface{ write(w io.Writer) }

func (c *Counter) write(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", c.name, c.help, c.name, c.name, c.Value())
}

func (g *Gauge) write(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", g.name, g.help, g.name, g.name, g.Value())
}

// registry is filled once at package start-up and never changes afterwards,
// so reading it from many goroutines needs no lock.
var registry []metric

func newCounter(name, help string) *Counter {
	c := &Counter{name: name, help: help}
	registry = append(registry, c)
	return c
}

func newGauge(name, help string) *Gauge {
	g := &Gauge{name: name, help: help}
	registry = append(registry, g)
	return g
}

// Every metric the server reports.
var (
	ConnectionsActive = newGauge("syncstream_connections_active", "Open WebSocket connections.")
	RoomsActive       = newGauge("syncstream_rooms_active", "Rooms loaded in memory.")

	MessagesReceived = newCounter("syncstream_messages_received_total", "Messages received from clients.")
	MessagesQueued   = newCounter("syncstream_messages_queued_total", "Messages placed in client send queues.")
	OpsApplied       = newCounter("syncstream_ops_applied_total", "Board operations accepted and given a sequence number.")
	OpsRejected      = newCounter("syncstream_ops_rejected_total", "Board operations rejected as invalid for the current board.")

	PresenceCoalesced = newCounter("syncstream_presence_coalesced_total", "Presence updates replaced by a newer one before they were sent.")
	SlowClientKicks   = newCounter("syncstream_slow_client_disconnects_total", "Clients disconnected because their send queue was full.")
	RateLimitKicks    = newCounter("syncstream_rate_limit_disconnects_total", "Clients disconnected for sending too many messages.")

	OpsPersisted   = newCounter("syncstream_ops_persisted_total", "Operations written to storage.")
	SnapshotsSaved = newCounter("syncstream_snapshots_saved_total", "Board snapshots written to storage.")
	PersistErrors  = newCounter("syncstream_persist_errors_total", "Failed storage writes (each one is retried).")
	PendingDropped = newCounter("syncstream_pending_ops_dropped_total", "Unsaved operations replaced by a snapshot because storage was too slow.")

	LeasesAcquired = newCounter("syncstream_leases_acquired_total", "Rooms this instance took ownership of.")
	LeasesRefused  = newCounter("syncstream_leases_refused_total", "Room loads refused because another instance owns the room.")
	LeasesLost     = newCounter("syncstream_leases_lost_total", "Rooms closed because another instance took them over.")
	Handovers      = newCounter("syncstream_handovers_total", "Rooms handed over to another instance that asked for them.")
)

// Handler serves every metric in the Prometheus text format, plus three Go
// runtime numbers that are useful for measuring memory per connection.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		for _, m := range registry {
			m.write(w)
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		fmt.Fprintf(w, "# HELP go_goroutines Goroutines that currently exist.\n# TYPE go_goroutines gauge\ngo_goroutines %d\n", runtime.NumGoroutine())
		fmt.Fprintf(w, "# HELP go_memstats_heap_inuse_bytes Heap bytes in use.\n# TYPE go_memstats_heap_inuse_bytes gauge\ngo_memstats_heap_inuse_bytes %d\n", ms.HeapInuse)
		fmt.Fprintf(w, "# HELP go_memstats_stack_inuse_bytes Goroutine stack bytes in use.\n# TYPE go_memstats_stack_inuse_bytes gauge\ngo_memstats_stack_inuse_bytes %d\n", ms.StackInuse)
	})
}
