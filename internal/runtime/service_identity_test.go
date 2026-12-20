package runtime

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"torus-proxy/internal/config"
	"torus-proxy/internal/health"
	"torus-proxy/internal/upstream"
)

func TestBuildRuntime_RejectsUnresolvedService(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, ref := range []string{"missing", "api ", "API"} {
		t.Run(ref, func(t *testing.T) {
			// Deliberately bypass Validate. A valid first route must not
			// allow a later unresolved reference into a published graph.
			cfg := &config.Config{
				APIVersion: config.CurrentAPIVersion,
				Server:     config.ServerConfig{Addr: "127.0.0.1:0"},
				HealthCheck: config.HealthCheckConfig{
					IntervalMs: 60000, TimeoutMs: 1000, Path: "/health",
				},
				Services: []config.ServiceConfig{
					{Name: "api", Upstreams: []string{"http://127.0.0.1:8081"}},
				},
				Routes: []config.RouteConfig{
					{Path: "/", Service: "api"},
					{Path: "/v1", Service: ref},
				},
			}
			rt, err := BuildRuntime(cfg, logger)
			if rt != nil {
				if discardErr := rt.Discard(); discardErr != nil {
					t.Errorf("discard unexpected runtime: %v", discardErr)
				}
				t.Fatal("builder returned a runtime with an unresolved route")
			}
			if err == nil || !strings.Contains(err.Error(), "routes[1].service") ||
				!strings.Contains(err.Error(), ref) {
				t.Fatalf("want indexed error for reference %q, got %v", ref, err)
			}
		})
	}
}

func TestBuildRuntime_UnresolvedServiceRollsBackResources(t *testing.T) {
	cfg := newBuilderTestConfig()
	// The first route resolves. The second fails after both services
	// and all three backend transports have been constructed.
	cfg.Routes[1].Service = "missing"

	var transports []*builderTrackingTransport
	proberCalls := 0
	rt, err := buildRuntime(cfg, newBuilderTestLogger(), runtimeBuildDeps{
		newBackend: func(target string, _ bool) (*upstream.Backend, error) {
			backend, transport := newBuilderTrackingBackend(target)
			transports = append(transports, transport)
			return backend, nil
		},
		startProber: func(
			context.Context, health.WorkerGroup, health.Checker,
			time.Duration, time.Duration, func(), func(), *slog.Logger,
		) {
			proberCalls++
		},
	})

	if rt != nil {
		if discardErr := rt.Discard(); discardErr != nil {
			t.Errorf("discard unexpected runtime: %v", discardErr)
		}
		t.Fatal("unresolved service returned a runtime")
	}
	if err == nil || !strings.Contains(err.Error(), "routes[1].service") ||
		!strings.Contains(err.Error(), "missing") {
		t.Errorf("expected error identifying the unresolved second route, got %v", err)
	}
	if proberCalls != 0 {
		t.Errorf("started %d health probers before route resolution completed", proberCalls)
	}
	if len(transports) != 3 {
		t.Errorf("allocated %d backend transports, want 3", len(transports))
	}
	for i, transport := range transports {
		if got := transport.closeCalls.Load(); got != 1 {
			t.Errorf("backend %d: CloseIdleConnections called %d times, want 1", i, got)
		}
	}
}
