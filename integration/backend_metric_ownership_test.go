package integration

import (
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"torus-proxy/internal/config"
	"torus-proxy/internal/observability"
	runtimepkg "torus-proxy/internal/runtime"
)

func TestBackendMetricOwnership(t *testing.T) {
	resetTestState(t)
	b := newBackend(t, "A")
	t.Cleanup(b.Close)
	path := newTempConfig(t)
	writeHealthConfig(t, path, "127.0.0.1:0", 60000, 1000, b.URL)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	build := func(enabled bool) *runtimepkg.Runtime {
		t.Helper()
		cfg, err := config.LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Observability.Enabled = &enabled
		rt, err := runtimepkg.BuildRuntime(cfg, logger)
		if err != nil {
			t.Fatal(err)
		}
		return rt
	}
	claim := func(rt *runtimepkg.Runtime) *runtimepkg.Ownership {
		t.Helper()
		owner, err := rt.Claim()
		if err != nil {
			_ = rt.Discard()
			t.Fatal(err)
		}
		t.Cleanup(owner.Retire)
		return owner
	}
	record := func() {
		observability.RecordBackendRequest(b.URL)
		observability.ObserveBackendRequestDuration(b.URL, time.Millisecond)
		observability.RecordBackendError(b.URL)
	}
	check := func(stage string, count int) {
		t.Helper()
		w := httptest.NewRecorder()
		observability.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if w.Code != 200 {
			t.Fatalf("scrape: %d", w.Code)
		}
		label := fmt.Sprintf(`backend="%s"`, b.URL)
		body := w.Body.String()
		if count == 0 {
			for _, line := range strings.Split(body, "\n") {
				if strings.HasPrefix(line, "torus_backend_") && strings.Contains(line, label) {
					t.Errorf("%s: stale series %s", stage, line)
					return
				}
			}
			return
		}
		for _, name := range []string{"requests_total", "errors_total", "request_duration_seconds_count"} {
			want := fmt.Sprintf("torus_backend_%s{%s} %d\n", name, label, count)
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", stage, want)
			}
		}
	}

	first := claim(build(true))
	record()
	candidate := build(true)
	if err := candidate.Discard(); err != nil {
		t.Fatal(err)
	}
	check("discard", 1)
	disabled := claim(build(false))
	first.Retire()
	check("disabled overlap", 1)
	next := claim(build(true))
	disabled.Retire()
	record()
	check("re-enabled", 2)
	next.Retire()
	check("last retirement", 0)
	reintroduced := claim(build(true))
	record()
	check("reintroduced", 1)
	reintroduced.Retire()
	check("final retirement", 0)
}
