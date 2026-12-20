package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestHTTPMetricLabels(t *testing.T) {
	for _, scenario := range []string{"methods", "routes"} {
		t.Run(scenario, func(t *testing.T) {
			resetTestState(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, r.Method)
			}))
			t.Cleanup(up.Close)
			path := newTempConfig(t)
			writeConfig(t, path, "127.0.0.1:0", up.URL)
			template, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			manager, server, _, base := startProxy(t, path)
			t.Cleanup(func() {
				if err := server.Shutdown(5 * time.Second); err != nil {
					t.Errorf("shutdown: %v", err)
				}
			})
			send := func(method, route string) {
				t.Helper()
				req, err := http.NewRequest(method, base+route, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != 200 || string(data) != method {
					t.Fatalf("%s %s: status=%d echo=%q err=%v", method, route, resp.StatusCode, data, err)
				}
			}
			send("GET", "/api")
			active := "/api"
			for i := 1; i <= 4; i++ {
				if scenario == "methods" {
					send(fmt.Sprintf("CUSTOM%d", i), active)
					continue
				}
				active = fmt.Sprintf("/route%d", i)
				cfg := strings.Replace(string(template), "path: /api", "path: "+active, 1)
				if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
					t.Fatal(err)
				}
				if err := manager.Reload(); err != nil {
					t.Fatal(err)
				}
				send("GET", active)
			}
			body := httpGet(t, base+"/metrics")
			for _, name := range []string{"torus_http_requests_total", "torus_http_request_duration_seconds_count"} {
				var got []string
				for _, line := range strings.Split(body, "\n") {
					if strings.HasPrefix(line, name+"{") && strings.Contains(line, `route="/`) {
						got = append(got, line)
					}
				}
				t.Logf("%s: %q", name, got)
				want := 1
				if scenario == "methods" {
					want = 2 // GET plus one shared extension-method label.
				}
				if len(got) != want {
					t.Errorf("%s: got %d series, want %d", name, len(got), want)
				}
				standard := false
				for _, line := range got {
					if !strings.Contains(line, `route="`+active+`"`) {
						t.Errorf("retired route: %s", line)
					}
					if strings.Contains(line, `method="GET"`) && strings.HasSuffix(line, " 1") {
						standard = true
					} else if scenario == "methods" && (!strings.Contains(line, `method="_OTHER"`) || !strings.HasSuffix(line, " 4")) {
						t.Errorf("expected four grouped requests: %s", line)
					}
				}
				if !standard {
					t.Errorf("%s: missing GET sample", name)
				}
			}
		})
	}
}
