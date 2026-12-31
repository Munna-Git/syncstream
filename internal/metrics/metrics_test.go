package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerPrintsMetrics(t *testing.T) {
	before := OpsApplied.Value()
	OpsApplied.Inc()
	ConnectionsActive.Inc()
	defer ConnectionsActive.Dec()

	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()

	for _, want := range []string{
		"# TYPE syncstream_ops_applied_total counter",
		"# TYPE syncstream_connections_active gauge",
		"go_goroutines ",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("output missing %q", want)
		}
	}
	if OpsApplied.Value() != before+1 {
		t.Errorf("counter did not increase")
	}
}
