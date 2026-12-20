package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestRootRoute_HTTPReload(t *testing.T) {
	resetTestState(t)

	// Echo the selected service and the exact request target seen upstream.
	backend := func(name string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = fmt.Fprintf(w, "%s %s", name, r.RequestURI)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	root, api, v1 := backend("root"), backend("api"), backend("v1")
	path := newTempConfig(t)
	writeRoutes := func(includeRoot bool) {
		t.Helper()
		cfg := fmt.Sprintf(`apiVersion: v2
server:
  addr: "127.0.0.1:0"
health:
  interval_ms: 5000
  timeout_ms: 2000
  path: /health
services:
  - name: root
    upstreams: [%q]
  - name: api
    upstreams: [%q]
  - name: v1
    upstreams: [%q]
routes:
  - path: /api
    service: api
  - path: /api/v1
    service: v1
`, root, api, v1)
		if includeRoot {
			cfg += "  - path: /\n    service: root\n"
		}
		if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
	}

	writeRoutes(true)
	manager, server, _, base := startProxy(t, path)
	t.Cleanup(func() {
		if err := server.Shutdown(5 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	client := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	check := func(target string, status int, body string) {
		t.Helper()
		resp, err := client.Get(base + target)
		if err != nil {
			t.Fatalf("GET %s: %v", target, err)
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", target, err)
		}
		if resp.StatusCode != status {
			t.Errorf("GET %s: status %d, want %d, body %q", target, resp.StatusCode, status, got)
		} else if status == http.StatusOK && string(got) != body {
			t.Errorf("GET %s: body %q, want %q", target, got, body)
		}
	}

	check("/", 200, "root /")
	check("/about", 200, "root /about")
	check("/docs/setup?lang=en", 200, "root /docs/setup?lang=en")
	check("/api-status", 200, "root /api-status")
	check("/api", 200, "api /api")
	check("/api/v10", 200, "api /api/v10")
	check("/api/v1/users", 200, "v1 /api/v1/users")
	check("/readyz", 200, "ready")

	// Remove only the route. The root service still exists.
	writeRoutes(false)
	if err := manager.Reload(); err != nil {
		t.Fatalf("remove root route: %v", err)
	}
	check("/", 404, "")
	check("/about", 404, "")
	check("/api-status", 404, "")
	check("/api/v10", 200, "api /api/v10")
	check("/api/v1/users", 200, "v1 /api/v1/users")

	writeRoutes(true)
	if err := manager.Reload(); err != nil {
		t.Fatalf("restore root route: %v", err)
	}
	check("/about", 200, "root /about")
	check("/api-status", 200, "root /api-status")
	check("/api/v1/users", 200, "v1 /api/v1/users")
}
