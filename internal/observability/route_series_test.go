package observability

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRouteSeriesConcurrentFirstUse(t *testing.T) {
	ResetForTesting()
	t.Cleanup(ResetForTesting)
	const path = "/first-use"
	paths := map[string]struct{}{path: {}}
	release := RetainRouteMetrics(paths)
	defer release()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			RecordHTTPRequest("GET", path, 200+i%2)
			ObserveHTTPRequestDuration("GET", path, time.Millisecond)
		}(i)
	}
	close(start)
	wg.Wait()
	// Exercise independent counter-only and histogram-only keys too.
	RecordHTTPRequest("POST", path, 403)
	ObserveHTTPRequestDuration("EXT", path, time.Millisecond)
	scrape := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if w.Code != 200 {
			t.Fatalf("scrape status %d", w.Code)
		}
		return w.Body.String()
	}
	body := scrape()
	for _, sample := range []string{
		`torus_http_requests_total{method="GET",route="/first-use",status="200"} 16`,
		`torus_http_requests_total{method="GET",route="/first-use",status="201"} 16`,
		`torus_http_request_duration_seconds_count{method="GET",route="/first-use"} 32`,
		`torus_http_requests_total{method="POST",route="/first-use",status="403"} 1`,
		`torus_http_request_duration_seconds_count{method="_OTHER",route="/first-use"} 1`,
	} {
		if !strings.Contains(body, sample+"\n") {
			t.Errorf("missing %s", sample)
		}
	}
	release()
	if strings.Contains(scrape(), `route="/first-use"`) {
		t.Fatal("series survived final release")
	}
	again := RetainRouteMetrics(paths)
	defer again()
	RecordHTTPRequest("GET", path, 200)
	if !strings.Contains(scrape(), `torus_http_requests_total{method="GET",route="/first-use",status="200"} 1`+"\n") {
		t.Fatal("reintroduced route did not start fresh")
	}
}
