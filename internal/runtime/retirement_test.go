package runtime

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"testing"
	"time"
	"torus-proxy/internal/config"
	"torus-proxy/internal/health"
	"torus-proxy/internal/upstream"
)

const retirementTestTimeout = 3 * time.Second

type retirementConnectionEvent struct {
	conn  net.Conn
	state http.ConnState
}

// newRetirementTestConfig constructs a configuration containing
// one service, one backend and one route.
func newRetirementTestConfig(targetURL string) *config.Config {
	cfg := newBuilderTestConfig()

	cfg.Services = []config.ServiceConfig{
		{
			Name:      "api",
			Upstreams: []string{targetURL},
		},
	}

	cfg.Routes = []config.RouteConfig{
		{
			Path:    "/api",
			Service: "api",
		},
	}

	return cfg
}

// retirementRequest executes a request, consumes its response
// completely and returns the underlying connection information.
func retirementRequest(
	t *testing.T,
	transport http.RoundTripper,
	targetURL string,
) httptrace.GotConnInfo {
	t.Helper()

	ctx, cancel := context.WithTimeout(
		context.Background(),
		retirementTestTimeout,
	)
	defer cancel()

	var mu sync.Mutex
	var connInfo httptrace.GotConnInfo
	var gotConnection bool

	ctx = httptrace.WithClientTrace(
		ctx,
		&httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				mu.Lock()
				defer mu.Unlock()

				connInfo = info
				gotConnection = true
			},
		},
	)

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		targetURL,
		nil,
	)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}

	client := &http.Client{
		Transport: transport,
	}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("execute request: %v", err)
	}

	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()

	if readErr != nil {
		t.Fatalf("read response: %v", readErr)
	}

	if closeErr != nil {
		t.Fatalf("close response: %v", closeErr)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"expected status 200, got %d",
			resp.StatusCode,
		)
	}

	if string(body) != "ok" {
		t.Fatalf("unexpected response body: %q", body)
	}

	mu.Lock()
	defer mu.Unlock()

	if !gotConnection {
		t.Fatal("GotConn callback was not invoked")
	}

	return connInfo
}

func waitForRetirementConnectionEvent(
	t *testing.T,
	events <-chan retirementConnectionEvent,
	expectedState http.ConnState,
) net.Conn {
	t.Helper()

	timer := time.NewTimer(retirementTestTimeout)
	defer timer.Stop()

	for {
		select {
		case event := <-events:
			if event.state != expectedState {
				t.Fatalf(
					"expected connection state %v, got %v",
					expectedState,
					event.state,
				)
			}

			return event.conn

		case <-timer.C:
			t.Fatalf(
				"timed out waiting for connection state %v",
				expectedState,
			)
			return nil
		}
	}
}

type retirementRuntimeResources struct {
	runtime          *Runtime
	ownership        *Ownership
	backendTransport http.RoundTripper
	healthTransport  http.RoundTripper
}

// buildRetirementTestRuntime uses the real backend constructor
// and runtime builder, but suppresses periodic worker activation
// so connection-pool behavior can be controlled explicitly.
//
// The returned runtime is claimed, and its ownership capability
// is retained for authorized retirement.
func buildRetirementTestRuntime(
	t *testing.T,
	targetURL string,
) retirementRuntimeResources {
	t.Helper()

	cfg := newRetirementTestConfig(targetURL)

	var healthTransport http.RoundTripper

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
				httpChecker, ok := checker.(*health.HTTPChecker)
				if !ok {
					t.Error("expected HTTP health checker")
					return
				}

				if httpChecker.Client == nil {
					t.Error("health checker has no client")
					return
				}

				healthTransport = httpChecker.Client.Transport
			},
		},
	)
	if err != nil {
		t.Fatalf("build runtime: %v", err)
	}

	if rt == nil {
		t.Fatal("builder returned nil runtime")
	}

	ownership, err := rt.Claim()
	if err != nil {
		if discardErr := rt.Discard(); discardErr != nil {
			t.Errorf(
				"discard unclaimed runtime: %v",
				discardErr,
			)
		}

		t.Fatalf("claim runtime: %v", err)
	}

	t.Cleanup(ownership.Retire)

	if healthTransport == nil {
		t.Fatal("runtime has no dedicated health transport")
	}

	route, svc := rt.Router.Route("/api")

	if route != "/api" || svc == nil {
		t.Fatal("runtime is missing its API route")
	}

	backend := svc.NextBackend()
	if backend == nil {
		t.Fatal("runtime has no available backend")
	}

	if backend.Proxy == nil || backend.Proxy.Transport == nil {
		t.Fatal("backend has no proxy transport")
	}

	return retirementRuntimeResources{
		runtime:          rt,
		ownership:        ownership,
		backendTransport: backend.Proxy.Transport,
		healthTransport:  healthTransport,
	}
}

func TestRuntimeRetire_ClosesOwnedConnectionsAndPreservesOtherRuntime(
	t *testing.T,
) {
	events := make(chan retirementConnectionEvent, 64)

	server := httptest.NewUnstartedServer(
		http.HandlerFunc(func(
			w http.ResponseWriter,
			_ *http.Request,
		) {
			_, _ = io.WriteString(w, "ok")
		}),
	)

	server.Config.ConnState = func(
		conn net.Conn,
		state http.ConnState,
	) {
		switch state {
		case http.StateIdle, http.StateClosed:
			events <- retirementConnectionEvent{
				conn:  conn,
				state: state,
			}
		}
	}

	server.Start()
	t.Cleanup(server.Close)

	first := buildRetirementTestRuntime(t, server.URL)
	second := buildRetirementTestRuntime(t, server.URL)

	if first.runtime.Generation == second.runtime.Generation {
		t.Fatal("runtime generations must be distinct")
	}

	type connectionPool struct {
		name       string
		transport  http.RoundTripper
		clientConn net.Conn
		serverConn net.Conn
	}

	pools := []connectionPool{
		{
			name:      "first backend",
			transport: first.backendTransport,
		},
		{
			name:      "first health",
			transport: first.healthTransport,
		},
		{
			name:      "second backend",
			transport: second.backendTransport,
		},
		{
			name:      "second health",
			transport: second.healthTransport,
		},
	}

	seenClientConnections := make(map[net.Conn]bool)
	seenServerConnections := make(map[net.Conn]bool)

	// Establish one idle connection in each of the four pools.
	for i := range pools {
		pool := &pools[i]

		info := retirementRequest(
			t,
			pool.transport,
			server.URL,
		)

		if info.Reused {
			t.Fatalf(
				"%s: initial request reused a connection",
				pool.name,
			)
		}

		pool.clientConn = info.Conn

		pool.serverConn = waitForRetirementConnectionEvent(
			t,
			events,
			http.StateIdle,
		)

		if seenClientConnections[pool.clientConn] {
			t.Fatalf(
				"%s: client connection is shared",
				pool.name,
			)
		}

		if seenServerConnections[pool.serverConn] {
			t.Fatalf(
				"%s: server connection is shared",
				pool.name,
			)
		}

		seenClientConnections[pool.clientConn] = true
		seenServerConnections[pool.serverConn] = true
	}

	assertClosedConnections := func(
		expected ...net.Conn,
	) {
		t.Helper()

		remaining := make(map[net.Conn]bool)

		for _, conn := range expected {
			remaining[conn] = true
		}

		for range expected {
			conn := waitForRetirementConnectionEvent(
				t,
				events,
				http.StateClosed,
			)

			if !remaining[conn] {
				t.Fatal(
					"runtime closed an unexpected connection",
				)
			}

			delete(remaining, conn)
		}

		if len(remaining) != 0 {
			t.Fatal("some owned connections remain open")
		}
	}

	// Retire the first runtime. Both of its connection
	// pools must release their idle connections.
	first.ownership.Retire()

	assertClosedConnections(
		pools[0].serverConn,
		pools[1].serverConn,
	)

	// Retirement of the first runtime must not invalidate
	// either connection pool belonging to the second.
	for i := 2; i < len(pools); i++ {
		pool := &pools[i]

		info := retirementRequest(
			t,
			pool.transport,
			server.URL,
		)

		serverConn := waitForRetirementConnectionEvent(
			t,
			events,
			http.StateIdle,
		)

		if !info.Reused {
			t.Fatalf(
				"%s: connection was not reused after retirement",
				pool.name,
			)
		}

		if info.Conn != pool.clientConn {
			t.Fatalf(
				"%s: original client connection was replaced",
				pool.name,
			)
		}

		if serverConn != pool.serverConn {
			t.Fatalf(
				"%s: original server connection was replaced",
				pool.name,
			)
		}
	}

	// Repeated retirement must remain safe.
	first.ownership.Retire()

	// The second runtime must independently release
	// both of its own connections.
	second.ownership.Retire()

	assertClosedConnections(
		pools[2].serverConn,
		pools[3].serverConn,
	)
}

func TestRuntimeRetire_CancelsActiveHealthProbe(
	t *testing.T,
) {
	probeStarted := make(chan struct{})
	probeCancelled := make(chan struct{})
	releaseHandler := make(chan struct{})

	var startedOnce sync.Once
	var cancelledOnce sync.Once
	var releaseOnce sync.Once

	release := func() {
		releaseOnce.Do(func() {
			close(releaseHandler)
		})
	}

	server := httptest.NewServer(
		http.HandlerFunc(func(
			w http.ResponseWriter,
			r *http.Request,
		) {
			if r.URL.Path != "/health" {
				http.NotFound(w, r)
				return
			}

			startedOnce.Do(func() {
				close(probeStarted)
			})

			select {
			case <-r.Context().Done():
				cancelledOnce.Do(func() {
					close(probeCancelled)
				})

			case <-releaseHandler:
			}
		}),
	)

	t.Cleanup(server.Close)

	// Ensure the handler is released even if construction,
	// ownership acquisition or a later assertion fails.
	defer release()

	cfg := newRetirementTestConfig(server.URL)

	// The probe timeout is deliberately much longer than
	// the test's observation window. Cancellation should
	// result from retirement, not the ordinary probe timeout.
	cfg.HealthCheck.IntervalMs = 30000
	cfg.HealthCheck.TimeoutMs = 30000

	// Capture the real worker completion without modifying
	// the production Runtime or health worker implementation.
	workerDone := make(chan struct{})

	rt, err := buildRuntime(
		cfg,
		newBuilderTestLogger(),
		runtimeBuildDeps{
			newBackend: upstream.NewBackend,

			startProber: func(
				ctx context.Context,
				workers health.WorkerGroup,
				checker health.Checker,
				_ time.Duration,
				timeout time.Duration,
				onHealthy func(),
				onUnhealthy func(),
				logger *slog.Logger,
			) {
				// Use the actual prober with a short ticker
				// interval to avoid waiting 30 seconds.
				health.StartProber(
					ctx,
					&retirementWorkerGroup{
						WorkerGroup: workers,
						done:        workerDone,
					},
					checker,
					10*time.Millisecond,
					timeout,
					onHealthy,
					onUnhealthy,
					logger,
				)
			},
		},
	)
	if err != nil {
		t.Fatalf("build runtime: %v", err)
	}

	if rt == nil {
		t.Fatal("builder returned nil runtime")
	}

	ownership, err := rt.Claim()
	if err != nil {
		release()

		if discardErr := rt.Discard(); discardErr != nil {
			t.Errorf(
				"discard unclaimed runtime: %v",
				discardErr,
			)
		}

		t.Fatalf("claim runtime: %v", err)
	}

	t.Cleanup(ownership.Retire)

	select {
	case <-probeStarted:
	case <-time.After(retirementTestTimeout):
		t.Fatal("health probe did not start")
	}

	retireDone := make(chan struct{})

	go func() {
		ownership.Retire()
		close(retireDone)
	}()

	select {
	case <-retireDone:
	case <-time.After(retirementTestTimeout):
		t.Fatal("runtime retirement did not complete")
	}

	// Retirement must have joined the registered worker.
	select {
	case <-workerDone:
	default:
		t.Fatal("runtime retired before health worker completion")
	}

	// The remote handler should observe cancellation of
	// the active health-check HTTP request.
	select {
	case <-probeCancelled:
	case <-time.After(retirementTestTimeout):
		t.Fatal("active health probe was not cancelled")
	}
}

// retirementWorkerGroup forwards real worker accounting while
// exposing completion of the single non-panicking test worker.
type retirementWorkerGroup struct {
	health.WorkerGroup

	done chan struct{}
	once sync.Once
}

func (g *retirementWorkerGroup) DoneWorker() {
	g.once.Do(func() {
		close(g.done)
	})

	g.WorkerGroup.DoneWorker()
}
