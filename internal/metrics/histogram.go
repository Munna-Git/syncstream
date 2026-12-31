package metrics

import (
	"fmt"
	"io"
	"strconv"
	"sync/atomic"
	"time"
)

// Histogram counts how many observations fall into each of a fixed set of
// buckets ("at most 1ms", "at most 5ms", ...). Prometheus can then compute
// percentiles such as p99 from the bucket counts, across many servers, which
// averages cannot do.
//
// Observe is lock-free: one atomic add per bucket hit, so it is cheap enough
// to call on every op.
type Histogram struct {
	name, help string
	bounds     []float64      // upper bound of each bucket, in seconds, ascending
	counts     []atomic.Int64 // one per bound, plus a last one for "larger than all bounds"
	sumNanos   atomic.Int64
	count      atomic.Int64
}

func newHistogram(name, help string, bounds ...time.Duration) *Histogram {
	h := &Histogram{name: name, help: help, counts: make([]atomic.Int64, len(bounds)+1)}
	for _, b := range bounds {
		h.bounds = append(h.bounds, b.Seconds())
	}
	registry = append(registry, h)
	return h
}

// Observe records one duration.
func (h *Histogram) Observe(d time.Duration) {
	s := d.Seconds()
	i := 0
	for i < len(h.bounds) && s > h.bounds[i] {
		i++
	}
	h.counts[i].Add(1)
	h.sumNanos.Add(int64(d))
	h.count.Add(1)
}

// Count returns how many durations have been observed.
func (h *Histogram) Count() int64 { return h.count.Load() }

// write prints the histogram in the Prometheus format, where every bucket
// counts all observations at or below its bound (so the numbers only grow).
func (h *Histogram) write(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", h.name, h.help, h.name)
	var cumulative int64
	for i, b := range h.bounds {
		cumulative += h.counts[i].Load()
		fmt.Fprintf(w, "%s_bucket{le=%q} %d\n", h.name, strconv.FormatFloat(b, 'g', -1, 64), cumulative)
	}
	cumulative += h.counts[len(h.bounds)].Load()
	fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n", h.name, cumulative)
	fmt.Fprintf(w, "%s_sum %g\n%s_count %d\n", h.name, time.Duration(h.sumNanos.Load()).Seconds(), h.name, h.count.Load())
}

// Latency histograms.
var (
	OpLatency = newHistogram("syncstream_op_latency_seconds",
		"Time from a room receiving an op to queueing its broadcast, including time waiting in the room's inbox.",
		50*time.Microsecond, 100*time.Microsecond, 250*time.Microsecond, 500*time.Microsecond,
		time.Millisecond, 2500*time.Microsecond, 5*time.Millisecond, 10*time.Millisecond,
		25*time.Millisecond, 50*time.Millisecond, 100*time.Millisecond, 250*time.Millisecond, time.Second)

	PersistDuration = newHistogram("syncstream_persist_duration_seconds",
		"Time taken by one successful storage write (a batch of ops or a snapshot).",
		time.Millisecond, 2500*time.Microsecond, 5*time.Millisecond, 10*time.Millisecond,
		25*time.Millisecond, 50*time.Millisecond, 100*time.Millisecond, 250*time.Millisecond,
		500*time.Millisecond, time.Second, 2500*time.Millisecond, 5*time.Second)
)
