package runtime

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"sync/atomic"
	"testing"
	"time"
	"torus-proxy/internal/config"
	"torus-proxy/internal/health"
	"torus-proxy/internal/upstream"
)

type builderTrackingTransport struct {
	closeCalls atomic.Int64
}

func (t *builderTrackingTransport) RoundTrip(
	_ *http.Request,
) (*http.Response, error) {
	return nil, errors.New(
		"unexpected RoundTrip in builder test",
	)
}

func (t *builderTrackingTransport) CloseIdleConnections() {
	t.closeCalls.Add(1)
}

func newBuilderTestLogger() *slog.Logger {
	return slog.New(
		slog.NewTextHandler(io.Discard, nil),
	)
}

func newBuilderTestConfig() *config.Config {
	enabled := false

	return &config.Config{
		APIVersion: config.CurrentAPIVersion,

		Server: config.ServerConfig{
			Addr: ":0",
		},

		HealthCheck: config.HealthCheckConfig{
			IntervalMs: 1000,
			TimeoutMs:  500,
			Path:       "/health",
		},

		Services: []config.ServiceConfig{
			{
				Name: "api",
				Upstreams: []string{
					"http://127.0.0.1:9001",
					"http://127.0.0.1:9002",
				},
			},
			{
				Name: "admin",
				Upstreams: []string{
					"http://127.0.0.1:9003",
				},
			},
		},

		Routes: []config.RouteConfig{
			{
				Path:    "/api",
				Service: "api",
			},
			{
				Path:    "/admin",
				Service: "admin",
			},
		},

		Observability: config.ObservabilityConfig{
			Enabled: &enabled,
		},
	}
}

func newBuilderTrackingBackend(
	targetURL string,
) (*upstream.Backend, *builderTrackingTransport) {
	transport := &builderTrackingTransport{}

	backend := &upstream.Backend{
		URL: targetURL,
		Proxy: &httputil.ReverseProxy{
			Transport: transport,
		},
	}

	backend.SetHealthy(true)

	return backend, transport
}

func TestBuildRuntime_BackendFailureRollsBackResources(
	t *testing.T,
) {
	cfg := newBuilderTestConfig()

	expectedErr := errors.New(
		"backend construction failed",
	)

	var constructorCalls int
	var proberCalls int

	var transports []*builderTrackingTransport

	rt, err := buildRuntime(
		cfg,
		newBuilderTestLogger(),
		runtimeBuildDeps{
			newBackend: func(
				targetURL string,
				_ bool,
			) (*upstream.Backend, error) {
				constructorCalls++

				// Fail after two successful allocations,
				// including a complete service.
				if constructorCalls == 3 {
					return nil, expectedErr
				}

				backend, transport := newBuilderTrackingBackend(targetURL)

				transports = append(
					transports,
					transport,
				)

				return backend, nil
			},

			startProber: func(
				_ context.Context,
				_ health.WorkerGroup,
				_ health.Checker,
				_ time.Duration,
				_ time.Duration,
				_ func(),
				_ func(),
				_ *slog.Logger,
			) {
				proberCalls++
			},
		},
	)

	if rt != nil {
		if discardErr := rt.Discard(); discardErr != nil {
			t.Errorf(
				"discard unexpected runtime: %v",
				discardErr,
			)
		}

		t.Fatal("failed construction returned a runtime")
	}

	if !errors.Is(err, expectedErr) {
		t.Fatalf(
			"expected backend construction error, got %v",
			err,
		)
	}

	if constructorCalls != 3 {
		t.Fatalf(
			"expected 3 constructor calls, got %d",
			constructorCalls,
		)
	}

	if proberCalls != 0 {
		t.Fatalf(
			"started %d health workers during failed construction",
			proberCalls,
		)
	}

	if len(transports) != 2 {
		t.Fatalf(
			"expected 2 constructed transports, got %d",
			len(transports),
		)
	}

	for i, transport := range transports {
		if got := transport.closeCalls.Load(); got != 1 {
			t.Errorf(
				"transport %d: expected one cleanup, got %d",
				i,
				got,
			)
		}
	}
}

func TestBuildRuntime_FirstBackendFailureDoesNotActivateWorkers(
	t *testing.T,
) {
	cfg := newBuilderTestConfig()

	expectedErr := errors.New(
		"first backend construction failed",
	)

	var constructorCalls int
	var proberCalls int

	rt, err := buildRuntime(
		cfg,
		newBuilderTestLogger(),
		runtimeBuildDeps{
			newBackend: func(
				_ string,
				_ bool,
			) (*upstream.Backend, error) {
				constructorCalls++
				return nil, expectedErr
			},

			startProber: func(
				_ context.Context,
				_ health.WorkerGroup,
				_ health.Checker,
				_ time.Duration,
				_ time.Duration,
				_ func(),
				_ func(),
				_ *slog.Logger,
			) {
				proberCalls++
			},
		},
	)

	if rt != nil {
		if discardErr := rt.Discard(); discardErr != nil {
			t.Errorf(
				"discard unexpected runtime: %v",
				discardErr,
			)
		}

		t.Fatal("failed construction returned a runtime")
	}

	if !errors.Is(err, expectedErr) {
		t.Fatalf(
			"expected construction error, got %v",
			err,
		)
	}

	if constructorCalls != 1 {
		t.Fatalf(
			"expected one constructor call, got %d",
			constructorCalls,
		)
	}

	if proberCalls != 0 {
		t.Fatalf(
			"expected no health workers, got %d",
			proberCalls,
		)
	}
}

func TestBuildRuntime_ActivatesWorkersAfterGraphConstruction(
	t *testing.T,
) {
	cfg := newBuilderTestConfig()

	const expectedBackends = 3

	var constructorCalls int
	var proberCalls int

	var transports []*builderTrackingTransport

	rt, err := buildRuntime(
		cfg,
		newBuilderTestLogger(),
		runtimeBuildDeps{
			newBackend: func(
				targetURL string,
				_ bool,
			) (*upstream.Backend, error) {
				constructorCalls++

				backend, transport := newBuilderTrackingBackend(targetURL)

				transports = append(
					transports,
					transport,
				)

				return backend, nil
			},

			startProber: func(
				ctx context.Context,
				workers health.WorkerGroup,
				checker health.Checker,
				interval time.Duration,
				timeout time.Duration,
				_ func(),
				_ func(),
				_ *slog.Logger,
			) {
				proberCalls++

				if constructorCalls != expectedBackends {
					t.Errorf(
						"worker activated after only %d backend constructions",
						constructorCalls,
					)
				}

				runtimeRef, ok := workers.(*Runtime)
				if !ok {
					t.Error("worker group is not the runtime")
					return
				}

				for _, path := range []string{
					"/api",
					"/admin",
				} {
					route, svc := runtimeRef.Router.Route(path)

					if route != path || svc == nil {
						t.Errorf(
							"route %q missing during worker activation",
							path,
						)
					}
				}

				if ctx.Err() != nil {
					t.Errorf(
						"worker received cancelled context: %v",
						ctx.Err(),
					)
				}

				if checker.Target() == "" {
					t.Error("checker has no target")
				}

				if interval != time.Second {
					t.Errorf(
						"unexpected health interval: %v",
						interval,
					)
				}

				if timeout != 500*time.Millisecond {
					t.Errorf(
						"unexpected health timeout: %v",
						timeout,
					)
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("build runtime: %v", err)
	}

	if rt == nil {
		t.Fatal("successful construction returned nil runtime")
	}

	t.Cleanup(func() {
		if err := rt.Discard(); err != nil {
			t.Errorf("discard runtime: %v", err)
		}
	})

	if constructorCalls != expectedBackends {
		t.Fatalf(
			"expected %d backend constructions, got %d",
			expectedBackends,
			constructorCalls,
		)
	}

	if proberCalls != expectedBackends {
		t.Fatalf(
			"expected %d health workers, got %d",
			expectedBackends,
			proberCalls,
		)
	}

	// Successful construction must not execute rollback.
	for i, transport := range transports {
		if got := transport.closeCalls.Load(); got != 0 {
			t.Errorf(
				"transport %d closed during successful construction",
				i,
			)
		}
	}
}

func TestBuildRuntime_TransfersBackendOwnership(
	t *testing.T,
) {
	cfg := newBuilderTestConfig()

	var transports []*builderTrackingTransport

	rt, err := buildRuntime(
		cfg,
		newBuilderTestLogger(),
		runtimeBuildDeps{
			newBackend: func(
				targetURL string,
				_ bool,
			) (*upstream.Backend, error) {
				backend, transport := newBuilderTrackingBackend(targetURL)

				transports = append(
					transports,
					transport,
				)

				return backend, nil
			},

			startProber: func(
				_ context.Context,
				_ health.WorkerGroup,
				_ health.Checker,
				_ time.Duration,
				_ time.Duration,
				_ func(),
				_ func(),
				_ *slog.Logger,
			) {
				// Worker activation is intentionally suppressed.
				// This test isolates resource ownership.
			},
		},
	)
	if err != nil {
		t.Fatalf("build runtime: %v", err)
	}

	if rt == nil {
		t.Fatal("successful construction returned nil runtime")
	}

	t.Cleanup(func() {
		if err := rt.Discard(); err != nil {
			t.Errorf("discard runtime: %v", err)
		}
	})

	if len(transports) != 3 {
		t.Fatalf(
			"expected 3 constructed transports, got %d",
			len(transports),
		)
	}

	for i, transport := range transports {
		if got := transport.closeCalls.Load(); got != 0 {
			t.Fatalf(
				"transport %d finalized before disposal",
				i,
			)
		}
	}

	for i := 0; i < 2; i++ {
		if err := rt.Discard(); err != nil {
			t.Fatalf("Discard call %d: %v", i+1, err)
		}
	}

	for i, transport := range transports {
		if got := transport.closeCalls.Load(); got != 1 {
			t.Errorf(
				"transport %d: expected one finalization, got %d",
				i,
				got,
			)
		}
	}
}

func TestBuildRuntime_OwnsDedicatedHealthTransport(
	t *testing.T,
) {
	cfg := newBuilderTestConfig()

	var healthClient *http.Client
	var proberCalls int

	rt, err := buildRuntime(
		cfg,
		newBuilderTestLogger(),
		runtimeBuildDeps{
			newBackend: upstream.NewBackend,

			startProber: func(
				_ context.Context,
				_ health.WorkerGroup,
				checker health.Checker,
				_ time.Duration,
				_ time.Duration,
				_ func(),
				_ func(),
				_ *slog.Logger,
			) {
				proberCalls++

				httpChecker, ok := checker.(*health.HTTPChecker)
				if !ok {
					t.Error("expected HTTP health checker")
					return
				}

				if httpChecker.Client == nil {
					t.Error("health checker has no HTTP client")
					return
				}

				if healthClient == nil {
					healthClient = httpChecker.Client
					return
				}

				if httpChecker.Client != healthClient {
					t.Error(
						"health workers do not share the runtime health client",
					)
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("build runtime: %v", err)
	}

	if rt == nil {
		t.Fatal("successful construction returned nil runtime")
	}

	t.Cleanup(func() {
		if err := rt.Discard(); err != nil {
			t.Errorf("discard runtime: %v", err)
		}
	})

	if proberCalls != 3 {
		t.Fatalf(
			"expected 3 health workers, got %d",
			proberCalls,
		)
	}

	if healthClient == nil {
		t.Fatal("no health client was captured")
	}

	if healthClient.Transport == nil {
		t.Fatal("health client uses implicit default transport")
	}

	transport, ok := healthClient.Transport.(*http.Transport)
	if !ok {
		t.Fatal("health client does not use an HTTP transport")
	}

	if healthClient.Transport == http.DefaultTransport {
		t.Fatal("health client uses the global default transport")
	}

	var healthTransportRegistrations int
	var backendRegistrations int

	for _, resource := range rt.ownedResources {
		switch owned := resource.(type) {
		case *http.Transport:
			if owned == transport {
				healthTransportRegistrations++
			}

		case *upstream.Backend:
			backendRegistrations++
		}
	}

	if healthTransportRegistrations != 1 {
		t.Fatalf(
			"expected one health transport registration, got %d",
			healthTransportRegistrations,
		)
	}

	if backendRegistrations != 3 {
		t.Fatalf(
			"expected 3 backend registrations, got %d",
			backendRegistrations,
		)
	}

	if len(rt.ownedResources) != 4 {
		t.Fatalf(
			"expected 4 owned resources, got %d",
			len(rt.ownedResources),
		)
	}
}
