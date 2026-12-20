package observability

import (
	"strconv"
	"sync"
)

type routeOwners struct {
	mu      sync.Mutex
	refs    map[string]int
	byRoute sync.Map // path -> *routeSeries, shared until the last owner drains
}

// Only admitted requests populate this cache. The runtime drains all writers
// before final release. Unmatched requests use the process-wide vectors directly.
type routeSeries struct {
	counters  sync.Map // counterKey -> prometheus.Counter
	durations sync.Map // normalized method -> prometheus.Observer
}

type counterKey struct {
	method string
	status int
}

func (o *routeOwners) series(path string) *routeSeries {
	v, _ := o.byRoute.Load(path)
	if v == nil {
		return nil
	}
	return v.(*routeSeries)
}

// RetainRouteMetrics preserves configured paths across overlapping runtimes,
// including generations with metrics disabled. The unmatched label is process-wide.
// Paths must remain immutable. Release after the last request has recorded metrics.
func RetainRouteMetrics(paths map[string]struct{}) func() {
	m := httpMetrics
	o := m.owners
	o.mu.Lock()
	for path := range paths {
		if o.refs[path] == 0 {
			o.byRoute.Store(path, new(routeSeries))
		}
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
				series := o.series(path)
				o.byRoute.Delete(path)
				series.counters.Range(func(k, _ any) bool {
					key := k.(counterKey)
					m.requestsTotal.DeleteLabelValues(key.method, path, strconv.Itoa(key.status))
					return true
				})
				series.durations.Range(func(k, _ any) bool {
					m.requestDuration.DeleteLabelValues(k.(string), path)
					return true
				})
			}
			o.mu.Unlock()
		}
	})
}
