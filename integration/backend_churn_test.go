package integration

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Each completed reload must release series for the removed URL.
func TestBackendMetricChurn(t *testing.T) {
	resetTestState(t)
	path := newTempConfig(t)
	urls := make([]string, 16)
	for i := range urls {
		// Keep listeners open to prevent address reuse.
		b := newBackend(t, fmt.Sprint(i))
		t.Cleanup(b.Close)
		urls[i] = b.URL
	}
	write := func(i int) {
		t.Helper()
		writeHealthConfig(t, path, "127.0.0.1:0", 60000, 1000, urls[i])
	}
	write(0)
	manager, server, _, base := startProxy(t, path)
	t.Cleanup(func() {
		if err := server.Shutdown(5 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	for i, url := range urls {
		if i > 0 {
			write(i)
			if err := manager.Reload(); err != nil {
				t.Fatal(err)
			}
		}
		if got := httpGet(t, base+"/api"); got != fmt.Sprint(i) {
			t.Fatalf("backend %d returned %q", i, got)
		}
		n := i + 1
		if n&(n-1) != 0 {
			continue
		}
		body := httpGet(t, base+"/metrics")
		active := fmt.Sprintf(`backend="%s"`, url)
		var health, requests, hist, failures, retired int
		for _, line := range strings.Split(body, "\n") {
			switch {
			case strings.HasPrefix(line, "torus_backend_up{"):
				health++
				if !strings.Contains(line, active) {
					t.Fatalf("unexpected health sample: %s", line)
				}
				continue
			case strings.HasPrefix(line, "torus_backend_requests_total{"):
				requests++
			case strings.HasPrefix(line, "torus_backend_request_duration_seconds_"):
				hist++
			case strings.HasPrefix(line, "torus_backend_errors_total{"):
				failures++
			default:
				continue
			}
			if !strings.Contains(line, active) {
				retired++
			}
		}
		t.Logf("URLs=%d health=%d requests=%d histogram=%d errors=%d retired_series=%d scrape_bytes=%d",
			n, health, requests, hist, failures, retired, len(body))
		if retired != 0 {
			t.Errorf("after %d URLs: %d retired series still exposed", n, retired)
		}
		if health != 1 || !strings.Contains(body, "torus_backend_requests_total{"+active+"} 1\n") ||
			!strings.Contains(body, "torus_backend_request_duration_seconds_count{"+active+"} 1\n") {
			t.Fatalf("missing or incorrect active metrics for %s", url)
		}
	}
}
