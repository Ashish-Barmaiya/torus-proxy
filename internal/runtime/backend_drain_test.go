package runtime

import (
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"torus-proxy/internal/observability"
)

func TestBackendMetricDrain(t *testing.T) {
	for _, last := range []string{"request", "worker"} {
		t.Run(last, func(t *testing.T) {
			url := "http://metric-drain-" + last + ".invalid"
			synctest.Test(t, func(t *testing.T) {
				cancelled := make(chan struct{})
				rt := NewRuntime(1, "", nil, nil, true, func() { close(cancelled) })
				rt.backendURLs = map[string]struct{}{url: {}}
				owner, err := rt.Claim()
				if err != nil {
					t.Fatal(err)
				}
				release := rt.releaseMetrics
				if release == nil {
					t.Fatal("claim did not retain metrics")
				}
				var releases atomic.Int32
				rt.releaseMetrics = func() {
					releases.Add(1)
					release()
				}
				rt.AcquireRequest()
				rt.AddWorker()
				done := make(chan struct{})
				go func() {
					owner.Retire()
					close(done)
				}()
				<-cancelled
				synctest.Wait()
				if releases.Load() != 0 {
					t.Error("released before drain")
				}
				finishRequest := func() {
					observability.RecordBackendRequest(url)
					observability.RecordBackendError(url)
					observability.ObserveBackendRequestDuration(url, time.Millisecond)
					rt.ReleaseRequest()
				}
				if last == "request" {
					rt.DoneWorker()
				} else {
					finishRequest()
				}
				synctest.Wait()
				if releases.Load() != 0 {
					t.Errorf("released with %s outstanding", last)
				}
				if last == "request" {
					finishRequest()
				} else {
					rt.DoneWorker()
				}
				<-done
				owner.Retire()
				if got := releases.Load(); got != 1 {
					t.Fatalf("metric releases = %d, want 1", got)
				}
			})
			w := httptest.NewRecorder()
			observability.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
			if w.Code != 200 || strings.Contains(w.Body.String(), url) {
				t.Fatalf("expected successful scrape without %s, status %d", url, w.Code)
			}
		})
	}
}
