package proxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"torus-proxy/internal/routing"
	"torus-proxy/internal/runtime"
)

// Exercise the dispatch handler directly so the HTTP server's own drain
// cannot mask a missing runtime request registration.
func TestMetricsScrapeRetirement(t *testing.T) {
	for _, scenario := range []string{"active", "previous"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				retiring := make(chan struct{})
				rt := runtime.NewRuntime(1, "", routing.NewRouter(), nil, true, func() {
					close(retiring)
				})
				s, err := NewServer(rt, nil)
				if err != nil {
					t.Fatal(errors.Join(err, rt.Discard()))
				}
				// No listener is needed. Allow Reload to exercise real publication.
				s.state.Store(uint32(serverRunning))
				s.ready.Store(true)

				entered := make(chan struct{}, 1)
				release := make(chan struct{})
				handler := s.metricsHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					select {
					case entered <- struct{}{}:
						<-release
						_, _ = io.WriteString(w, "scraped")
					default:
						http.Error(w, "unexpected second scrape", 500)
					}
				}))
				scrape := func() *httptest.ResponseRecorder {
					w := httptest.NewRecorder()
					handler.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
					return w
				}
				first := make(chan *httptest.ResponseRecorder, 1)
				go func() { first <- scrape() }()
				synctest.Wait()
				if len(entered) != 1 {
					t.Fatal("enabled scrape never entered the metrics handler")
				}

				var reload chan error
				if scenario == "previous" {
					next := runtime.NewRuntime(2, "", routing.NewRouter(), nil, false, nil)
					reload = make(chan error, 1)
					go func() { reload <- s.Reload(next) }()
					synctest.Wait()
					if s.runtime.Load().runtime != next {
						t.Fatal("blocked scrape prevented publication")
					}
					if got := scrape().Code; got != http.StatusNotFound {
						t.Errorf("disabled metrics with no route: got %d, want 404", got)
					}
				}

				stopped := make(chan error, 1)
				go func() { stopped <- s.Shutdown(time.Second) }()
				synctest.Wait()
				select {
				case <-retiring:
				default:
					t.Error("retirement did not start while the scrape was blocked")
				}
				if len(reload) != 0 || len(stopped) != 0 {
					t.Error("retirement returned before the admitted scrape finished")
				}
				if got := scrape().Code; got != http.StatusServiceUnavailable {
					t.Errorf("closed admission: got %d, want 503", got)
				}

				close(release)
				if w := <-first; w.Code != http.StatusOK || w.Body.String() != "scraped" {
					t.Errorf("original scrape: status=%d body=%q", w.Code, w.Body.String())
				}
				if reload != nil {
					if err := <-reload; err != nil {
						t.Errorf("reload: %v", err)
					}
				}
				if err := <-stopped; err != nil {
					t.Errorf("shutdown: %v", err)
				}
			})
		})
	}
}
