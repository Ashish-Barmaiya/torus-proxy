package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMetricsEndpointReload(t *testing.T) {
	for _, initial := range []bool{true, false} {
		t.Run(fmt.Sprintf("initial_%t", initial), func(t *testing.T) {
			resetTestState(t)
			var forwarded atomic.Int64
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/metrics" {
					forwarded.Add(1)
				}
				_, _ = io.WriteString(w, "upstream")
			}))
			t.Cleanup(backend.Close)

			path := newTempConfig(t)
			writeConfig(t, path, "127.0.0.1:0", backend.URL)
			baseConfig, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			write := func(enabled bool, route, extra string) {
				t.Helper()
				data := strings.Replace(string(baseConfig), "path: /api", "path: "+route, 1)
				data += fmt.Sprintf("\nobservability:\n  enabled: %t\n%s", enabled, extra)
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(initial, "/", "")
			manager, server, _, base := startProxy(t, path)
			t.Cleanup(func() {
				if err := server.Shutdown(5 * time.Second); err != nil {
					t.Errorf("shutdown: %v", err)
				}
			})

			client := &http.Client{Timeout: 3 * time.Second}
			check := func(enabled bool, route string) {
				t.Helper()
				before := forwarded.Load()
				resp, err := client.Get(base + "/metrics")
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				hits := forwarded.Load() - before
				status := resp.StatusCode
				switch {
				case enabled:
					if status != 200 || hits != 0 || !strings.Contains(string(body), "# HELP torus_runtime_generation ") {
						t.Fatalf("want Torus metrics, status=%d upstream hits=%d", status, hits)
					}
				case route == "/api":
					if status != 404 || hits != 0 {
						t.Fatalf("want unmatched 404, status=%d upstream hits=%d", status, hits)
					}
				default:
					if status != 200 || hits != 1 || string(body) != "upstream" {
						t.Fatalf("want upstream via %q, status=%d upstream hits=%d", route, status, hits)
					}
				}
				if got := httpGet(t, base+"/readyz"); got != "ready" {
					t.Fatalf("readiness = %q", got)
				}
			}
			reload := func(enabled bool, route string) {
				t.Helper()
				write(enabled, route, "")
				if err := manager.Reload(); err != nil {
					t.Fatal(err)
				}
				check(enabled, route)
			}

			check(initial, "/")
			reload(!initial, "/")
			// Reject a toggle without changing either exposure or routing.
			write(initial, "/api", "  enabeld: true\n")
			if err := manager.Reload(); err == nil || !strings.Contains(err.Error(), "enabeld") {
				t.Fatalf("expected unknown-field rejection, got %v", err)
			}
			check(!initial, "/")
			reload(initial, "/")
			reload(false, "/api")
			reload(true, "/api")
			reload(false, "/metrics")
			reload(true, "/metrics")
		})
	}
}
