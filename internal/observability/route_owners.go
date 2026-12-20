package observability

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

type routeOwners struct {
	mu   sync.Mutex
	refs map[string]int
}

// RetainRouteMetrics preserves configured paths across overlapping runtimes,
// including generations with metrics disabled. The unmatched label is process-wide.
// Paths must remain immutable. Release after the last request has recorded metrics.
func RetainRouteMetrics(paths map[string]struct{}) func() {
	m := httpMetrics
	o := m.owners
	o.mu.Lock()
	for path := range paths {
		o.refs[path]++
	}
	o.mu.Unlock()

	return sync.OnceFunc(func() {
		for path := range paths {
			// Serialize both deletions with claims, but allow new claims
			// between paths when retiring a large routing table.
			o.mu.Lock()
			o.refs[path]--
			if o.refs[path] == 0 {
				delete(o.refs, path)
				match := prometheus.Labels{"route": path}
				m.requestsTotal.DeletePartialMatch(match)
				m.requestDuration.DeletePartialMatch(match)
			}
			o.mu.Unlock()
		}
	})
}
