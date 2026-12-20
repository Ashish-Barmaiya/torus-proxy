package runtime

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"torus-proxy/internal/observability"
)

func TestRouteMetricRetirement(t *testing.T) {
	const backend = "http://route-retirement.invalid"
	const shared = "/shared"
	const removed = "/removed"
	for _, scenario := range []string{"drain", "handoff"} {
		t.Run(scenario, func(t *testing.T) {
			observability.ResetForTesting()
			t.Cleanup(observability.ResetForTesting)
			cancelled := make(chan struct{})
			old := NewRuntime(1, "", nil, nil, true, func() { close(cancelled) })
			old.routePaths = map[string]struct{}{shared: {}, removed: {}}
			old.backendURLs = map[string]struct{}{backend: {}}
			next := NewRuntime(2, "", nil, nil, true, nil)
			next.routePaths = map[string]struct{}{shared: {}}
			next.backendURLs = map[string]struct{}{backend: {}}
			claim := func(rt *Runtime) *Ownership {
				t.Helper()
				owner, err := rt.Claim()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(owner.Retire)
				return owner
			}
			write := func(path string) {
				observability.RecordHTTPRequest("GET", path, 200)
				observability.ObserveHTTPRequestDuration("GET", path, time.Millisecond)
				observability.RecordBackendRequest(backend)
				observability.ObserveBackendRequestDuration(backend, time.Millisecond)
			}
			scrape := func() string {
				t.Helper()
				w := httptest.NewRecorder()
				observability.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
				if w.Code != 200 {
					t.Fatalf("scrape status %d", w.Code)
				}
				return w.Body.String()
			}
			check := func(body string, names []string, counts ...int) {
				t.Helper()
				for _, count := range counts {
					ok := true
					for _, name := range names {
						if !strings.Contains(body, fmt.Sprintf("\n%s %d\n", name, count)) {
							ok = false
							break
						}
					}
					if ok {
						return
					}
				}
				t.Errorf("expected matching counts in %v for %v", counts, names)
			}
			routes := []string{
				`torus_http_requests_total{method="GET",route="/shared",status="200"}`,
				`torus_http_request_duration_seconds_count{method="GET",route="/shared"}`,
			}
			backends := []string{
				`torus_backend_requests_total{backend="` + backend + `"}`,
				`torus_backend_request_duration_seconds_count{backend="` + backend + `"}`,
			}

			first := claim(old)
			write(shared)
			write(removed)
			start, done := make(chan struct{}), make(chan struct{})
			if scenario == "drain" {
				old.AcquireRequest()
			}
			go func() {
				<-start
				first.Retire()
				close(done)
			}()
			var second *Ownership
			if scenario == "drain" {
				second = claim(next)
				close(start)
				<-cancelled
				write(shared)  // New generation while old retirement is blocked.
				write(removed) // Old request finishes after cancellation.
				old.ReleaseRequest()
			} else {
				close(start)
				second = claim(next)
				write(shared)
			}
			<-done
			body := scrape()
			if strings.Contains(body, `route="/removed"`) {
				t.Error("removed route survived retirement")
			}
			if scenario == "drain" {
				check(body, routes, 2)
				check(body, backends, 4)
			} else {
				// Each family can start fresh or retain history, depending on
				// which owner acquired its lock first.
				check(body, routes, 1, 2)
				check(body, backends, 1, 3)
			}
			second.Retire()
			body = scrape()
			if strings.Contains(body, `route="/shared"`) || strings.Contains(body, backend) {
				t.Error("shared metrics survived final retirement")
			}
		})
	}
}
