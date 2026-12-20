package observability

import "sync"

type backendOwners struct {
	mu   sync.Mutex
	refs map[string]int
}

// RetainBackendMetrics pins cumulative series for one published runtime.
// urls must remain immutable. Release only after all writers have drained.
func RetainBackendMetrics(urls map[string]struct{}) func() {
	m := backendMetrics
	owners := m.owners
	owners.mu.Lock()
	for url := range urls {
		owners.refs[url]++
	}
	owners.mu.Unlock()

	return sync.OnceFunc(func() {
		// Serialize final deletion with claims for the same URL.
		owners.mu.Lock()
		defer owners.mu.Unlock()
		for url := range urls {
			owners.refs[url]--
			if owners.refs[url] != 0 {
				continue
			}
			delete(owners.refs, url)
			m.requestsTotal.DeleteLabelValues(url)
			m.requestDuration.DeleteLabelValues(url)
			m.errorsTotal.DeleteLabelValues(url)
		}
	})
}
