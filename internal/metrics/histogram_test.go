package metrics

import (
	"bytes"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHistogram(t *testing.T) {
	h := &Histogram{name: "test_seconds", help: "test", bounds: []float64{0.001, 0.01}, counts: make([]atomic.Int64, 3)}
	h.Observe(500 * time.Microsecond) // bucket le=0.001
	h.Observe(time.Millisecond)       // exactly on a bound counts in that bucket
	h.Observe(5 * time.Millisecond)   // le=0.01
	h.Observe(time.Second)            // +Inf

	var buf bytes.Buffer
	h.write(&buf)
	out := buf.String()
	for _, want := range []string{
		`test_seconds_bucket{le="0.001"} 2`,
		`test_seconds_bucket{le="0.01"} 3`, // cumulative: includes the two above
		`test_seconds_bucket{le="+Inf"} 4`,
		`test_seconds_count 4`,
		`test_seconds_sum 1.0065`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}
