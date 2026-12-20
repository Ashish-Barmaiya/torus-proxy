package observability

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func TestBackendMetricHandoff(t *testing.T) {
	const url = "http://metric-handoff.invalid"
	urls := map[string]struct{}{url: {}}
	m := backendMetrics
	reg := prometheus.NewRegistry()
	reg.MustRegister(m.requestsTotal, m.errorsTotal, m.requestDuration)
	record := func() {
		RecordBackendRequest(url)
		RecordBackendError(url)
		ObserveBackendRequestDuration(url, time.Millisecond)
	}
	read := func() map[string]float64 {
		t.Helper()
		families, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		values := make(map[string]float64)
		for _, family := range families {
			for _, sample := range family.Metric {
				for _, label := range sample.Label {
					if label.GetName() != "backend" || label.GetValue() != url {
						continue
					}
					if sample.Histogram != nil {
						values[family.GetName()] = float64(sample.Histogram.GetSampleCount())
					} else {
						values[family.GetName()] = sample.GetCounter().GetValue()
					}
				}
			}
		}
		return values
	}

	for i := 0; i < 32; i++ {
		old := RetainBackendMetrics(urls)
		record()
		start := make(chan struct{})
		done := make(chan struct{})
		go func() {
			<-start
			old()
			close(done)
		}()
		close(start)
		next := RetainBackendMetrics(urls)
		record()
		<-done
		old() // Repeated release must never consume the new owner's reference.
		got := read()
		next()
		// Claim first preserves the old sample. Release first starts fresh.
		// All three families must agree and include the new owner's sample.
		n := got["torus_backend_requests_total"]
		if len(got) != 3 || (n != 1 && n != 2) ||
			got["torus_backend_errors_total"] != n ||
			got["torus_backend_request_duration_seconds"] != n {
			t.Fatalf("iteration %d: inconsistent handoff: %v", i, got)
		}
		if remaining := read(); len(remaining) != 0 {
			t.Fatalf("iteration %d: retained after last release: %v", i, remaining)
		}
	}
}
