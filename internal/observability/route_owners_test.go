package observability

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRouteMetricOwnership(t *testing.T) {
	ResetForTesting()
	t.Cleanup(ResetForTesting)
	const path = "/shared"
	paths := map[string]struct{}{path: {}}
	old := RetainRouteMetrics(paths)
	defer old()
	record := func(method, route string, status int) {
		RecordHTTPRequest(method, route, status)
		ObserveHTTPRequestDuration(method, route, time.Millisecond)
	}
	scrape := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if w.Code != 200 {
			t.Fatalf("scrape failed: %d", w.Code)
		}
		return w.Body.String()
	}
	record("GET", path, 200)
	record("POST", path, 503)
	record("CUSTOM", path, 404)
	record("GET", "", 404)
	next := RetainRouteMetrics(paths)
	defer next()
	old()
	record("GET", path, 200)
	body := scrape()
	for _, sample := range []string{
		`torus_http_requests_total{method="GET",route="/shared",status="200"} 2`,
		`torus_http_request_duration_seconds_count{method="GET",route="/shared"} 2`,
	} {
		if !strings.Contains(body, sample+"\n") {
			t.Errorf("lost shared history: %s", sample)
		}
	}
	next()
	body = scrape()
	if strings.Contains(body, `route="/shared"`) {
		t.Error("retired route still present")
	}
	if !strings.Contains(body, `torus_http_requests_total{method="GET",route="unmatched",status="404"} 1`) {
		t.Error("unmatched history lost")
	}
}
