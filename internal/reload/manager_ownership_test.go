package reload

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
	"torus-proxy/internal/proxy"
	"torus-proxy/internal/routing"
	"torus-proxy/internal/runtime"
	"torus-proxy/internal/service"
	"torus-proxy/internal/upstream"
)

type managerTrackingResource struct {
	closeCalls atomic.Int64
}

func (r *managerTrackingResource) CloseIdleConnections() {
	r.closeCalls.Add(1)
}

type managerRuntimeResources struct {
	runtime     *runtime.Runtime
	cancelCalls atomic.Int64
	resource    *managerTrackingResource
}

func newManagerTestRuntime(
	generation uint64,
) *managerRuntimeResources {
	tracked := &managerRuntimeResources{
		resource: &managerTrackingResource{},
	}

	tracked.runtime = runtime.NewRuntime(
		generation,
		"",
		nil,
		nil,
		false,
		func() {
			tracked.cancelCalls.Add(1)
		},
		tracked.resource,
	)

	return tracked
}

func newManagerRoutableRuntime(
	t *testing.T,
	generation uint64,
	targetURL string,
) *managerRuntimeResources {
	t.Helper()

	backend, err := upstream.NewBackend(targetURL, false)
	if err != nil {
		t.Fatalf("create upstream backend: %v", err)
	}

	router := routing.NewRouter()

	router.AddRoute(
		"/api",
		service.NewService([]*upstream.Backend{backend}),
	)

	tracked := &managerRuntimeResources{
		resource: &managerTrackingResource{},
	}

	tracked.runtime = runtime.NewRuntime(
		generation,
		"127.0.0.1:0",
		router,
		nil,
		false,
		func() {
			tracked.cancelCalls.Add(1)
		},
		tracked.resource,
		backend,
	)

	return tracked
}

func newManagerTestBackend(
	t *testing.T,
	response string,
) *httptest.Server {
	t.Helper()

	backend := httptest.NewServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, response)
			},
		),
	)

	t.Cleanup(backend.Close)

	return backend
}

const managerTestTimeout = 3 * time.Second

func startManagerTestServer(
	t *testing.T,
	tracked *managerRuntimeResources,
	logger *slog.Logger,
) (*proxy.Server, string) {
	t.Helper()

	server := newManagerTestServer(t, tracked, logger)

	serveDone := make(chan error, 1)

	go func() {
		serveDone <- server.Start("127.0.0.1:0")
	}()

	// This cleanup runs before the shutdown cleanup registered
	// by newManagerTestServer because cleanup is LIFO.
	t.Cleanup(func() {
		if err := server.Shutdown(managerTestTimeout); err != nil {
			t.Errorf("shutdown running proxy server: %v", err)
		}

		select {
		case err := <-serveDone:
			if err != nil {
				t.Errorf("proxy Start returned error: %v", err)
			}

		case <-time.After(managerTestTimeout):
			t.Error("proxy Start did not return after shutdown")
		}
	})

	type startupResult struct {
		addr string
		err  error
	}

	started := make(chan startupResult, 1)

	go func() {
		addr, err := server.WaitStarted()

		started <- startupResult{
			addr: addr,
			err:  err,
		}
	}()

	select {
	case result := <-started:
		if result.err != nil {
			t.Fatalf("wait for proxy startup: %v", result.err)
		}

		if result.addr == "" {
			t.Fatal("proxy returned empty listener address")
		}

		return server, "http://" + result.addr

	case <-time.After(managerTestTimeout):
		t.Fatal("timed out waiting for proxy startup")
	}

	return nil, ""
}

func assertManagerProxyResponse(
	t *testing.T,
	baseURL string,
	expectedBody string,
) {
	t.Helper()

	transport := &http.Transport{
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   managerTestTimeout,
	}

	resp, err := client.Get(baseURL + "/api")
	if err != nil {
		t.Fatalf("request through proxy: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read proxy response: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"proxy response status = %d, want %d; body = %q",
			resp.StatusCode,
			http.StatusOK,
			string(body),
		)
	}

	if string(body) != expectedBody {
		t.Fatalf(
			"proxy response body = %q, want %q",
			string(body),
			expectedBody,
		)
	}
}

func newManagerTestLogger() *slog.Logger {
	return slog.New(
		slog.NewTextHandler(io.Discard, nil),
	)
}

func assertManagerRuntimeCleanup(
	t *testing.T,
	tracked *managerRuntimeResources,
	expected int64,
) {
	t.Helper()

	if got := tracked.cancelCalls.Load(); got != expected {
		t.Errorf(
			"runtime generation %d: cancellation calls = %d, want %d",
			tracked.runtime.Generation,
			got,
			expected,
		)
	}

	if got := tracked.resource.closeCalls.Load(); got != expected {
		t.Errorf(
			"runtime generation %d: resource finalization calls = %d, want %d",
			tracked.runtime.Generation,
			got,
			expected,
		)
	}
}

func newManagerTestServer(
	t *testing.T,
	tracked *managerRuntimeResources,
	logger *slog.Logger,
) *proxy.Server {
	t.Helper()

	server, err := proxy.NewServer(
		tracked.runtime,
		logger,
	)
	if err != nil {
		if discardErr := tracked.runtime.Discard(); discardErr != nil {
			t.Errorf(
				"discard runtime after constructor failure: %v",
				discardErr,
			)
		}

		t.Fatalf("create proxy server: %v", err)
	}

	t.Cleanup(func() {
		if err := server.Shutdown(time.Second); err != nil {
			t.Errorf("shutdown proxy server: %v", err)
		}
	})

	return server
}

func TestManagerReload_DiscardsCandidateBeforeServerStart(
	t *testing.T,
) {
	logger := newManagerTestLogger()

	initial := newManagerTestRuntime(1)
	server := newManagerTestServer(t, initial, logger)

	manager := NewManager("", logger)
	manager.SetServer(server)

	candidate := newManagerTestRuntime(2)

	t.Cleanup(func() {
		if err := candidate.runtime.Discard(); err != nil {
			t.Errorf("discard candidate during cleanup: %v", err)
		}
	})

	buildCalls := 0

	err := manager.reload(
		func() (*runtime.Runtime, error) {
			buildCalls++
			return candidate.runtime, nil
		},
	)

	if !errors.Is(err, proxy.ErrServerNotRunning) {
		t.Fatalf(
			"expected ErrServerNotRunning, got %v",
			err,
		)
	}

	if buildCalls != 1 {
		t.Fatalf(
			"runtime builder calls = %d, want 1",
			buildCalls,
		)
	}

	// The manager must have discarded the rejected candidate
	// before returning the reload error.
	assertManagerRuntimeCleanup(t, candidate, 1)

	// Rejection must not affect the server-owned initial runtime.
	assertManagerRuntimeCleanup(t, initial, 0)

	// The discarded candidate must never become reusable.
	owner, err := candidate.runtime.Claim()
	if owner != nil {
		owner.Retire()
		t.Fatal("discarded candidate unexpectedly returned ownership")
	}

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable, got %v",
			err,
		)
	}

	// Repeated disposal must not finalize resources again.
	if err := candidate.runtime.Discard(); err != nil {
		t.Fatalf("discard candidate again: %v", err)
	}

	assertManagerRuntimeCleanup(t, candidate, 1)

	// The initial runtime remains exclusively server-owned.
	if err := initial.runtime.Discard(); !errors.Is(
		err,
		runtime.ErrRuntimeOwned,
	) {
		t.Fatalf(
			"expected ErrRuntimeOwned for initial runtime, got %v",
			err,
		)
	}

	assertManagerRuntimeCleanup(t, initial, 0)

	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("shutdown server: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)
	assertManagerRuntimeCleanup(t, candidate, 1)
}

func TestManagerReload_DiscardsCandidateAfterServerShutdown(
	t *testing.T,
) {
	logger := newManagerTestLogger()

	initial := newManagerTestRuntime(1)
	server := newManagerTestServer(t, initial, logger)

	manager := NewManager("", logger)
	manager.SetServer(server)

	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("shutdown server: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)

	candidate := newManagerTestRuntime(2)

	t.Cleanup(func() {
		if err := candidate.runtime.Discard(); err != nil {
			t.Errorf("discard candidate during cleanup: %v", err)
		}
	})

	buildCalls := 0

	err := manager.reload(
		func() (*runtime.Runtime, error) {
			buildCalls++
			return candidate.runtime, nil
		},
	)

	if !errors.Is(err, proxy.ErrServerNotRunning) {
		t.Fatalf(
			"expected ErrServerNotRunning, got %v",
			err,
		)
	}

	if buildCalls != 1 {
		t.Fatalf(
			"runtime builder calls = %d, want 1",
			buildCalls,
		)
	}

	assertManagerRuntimeCleanup(t, candidate, 1)
	assertManagerRuntimeCleanup(t, initial, 1)

	owner, err := candidate.runtime.Claim()
	if owner != nil {
		owner.Retire()
		t.Fatal("discarded candidate unexpectedly returned ownership")
	}

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable, got %v",
			err,
		)
	}

	// Repeated server shutdown must not affect either runtime.
	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("repeat server shutdown: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)
	assertManagerRuntimeCleanup(t, candidate, 1)
}

func TestManagerReload_PreservesForeignOwnedCandidate(
	t *testing.T,
) {
	logger := newManagerTestLogger()

	initial := newManagerTestRuntime(1)
	server := newManagerTestServer(t, initial, logger)

	foreign := newManagerTestRuntime(2)
	foreignServer := newManagerTestServer(
		t,
		foreign,
		logger,
	)

	manager := NewManager("", logger)
	manager.SetServer(server)

	buildCalls := 0

	err := manager.reload(
		func() (*runtime.Runtime, error) {
			buildCalls++
			return foreign.runtime, nil
		},
	)

	// The target server has not started, so lifecycle validation
	// rejects the reload before attempting to claim the candidate.
	if !errors.Is(err, proxy.ErrServerNotRunning) {
		t.Fatalf(
			"expected ErrServerNotRunning, got %v",
			err,
		)
	}

	if buildCalls != 1 {
		t.Fatalf(
			"runtime builder calls = %d, want 1",
			buildCalls,
		)
	}

	// The manager's failed disposal attempt must not finalize
	// resources belonging to either server.
	assertManagerRuntimeCleanup(t, initial, 0)
	assertManagerRuntimeCleanup(t, foreign, 0)

	// The original reload error must not be replaced by the
	// candidate disposal error.
	if errors.Is(err, runtime.ErrRuntimeOwned) {
		t.Fatalf(
			"reload returned candidate disposal error: %v",
			err,
		)
	}

	owner, err := foreign.runtime.Claim()
	if owner != nil {
		owner.Retire()
		t.Fatal("foreign runtime unexpectedly returned ownership")
	}

	if !errors.Is(err, runtime.ErrRuntimeAlreadyClaimed) {
		t.Fatalf(
			"expected ErrRuntimeAlreadyClaimed, got %v",
			err,
		)
	}

	if err := foreign.runtime.Discard(); !errors.Is(
		err,
		runtime.ErrRuntimeOwned,
	) {
		t.Fatalf(
			"expected ErrRuntimeOwned, got %v",
			err,
		)
	}

	// Shutting down the rejecting server must not retire the
	// runtime owned by the foreign server.
	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("shutdown target server: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)
	assertManagerRuntimeCleanup(t, foreign, 0)

	// Only the actual publisher can retire the foreign runtime.
	if err := foreignServer.Shutdown(time.Second); err != nil {
		t.Fatalf("shutdown foreign server: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)
	assertManagerRuntimeCleanup(t, foreign, 1)
}

func TestManagerReload_TransfersOwnershipToRunningServer(
	t *testing.T,
) {
	logger := newManagerTestLogger()

	initialBackend := newManagerTestBackend(
		t,
		"initial-generation",
	)

	candidateBackend := newManagerTestBackend(
		t,
		"candidate-generation",
	)

	initial := newManagerRoutableRuntime(
		t,
		1,
		initialBackend.URL,
	)

	server, baseURL := startManagerTestServer(
		t,
		initial,
		logger,
	)

	manager := NewManager("", logger)
	manager.SetServer(server)

	// Establish that the initial runtime is operational.
	assertManagerProxyResponse(
		t,
		baseURL,
		"initial-generation",
	)

	assertManagerRuntimeCleanup(t, initial, 0)

	candidate := newManagerRoutableRuntime(
		t,
		2,
		candidateBackend.URL,
	)

	// If publication fails unexpectedly, the test remains
	// responsible for disposing of the fresh candidate.
	//
	// If publication succeeds, only the server may retire it.
	t.Cleanup(func() {
		err := candidate.runtime.Discard()

		if err != nil && !errors.Is(
			err,
			runtime.ErrRuntimeOwned,
		) {
			t.Errorf("discard candidate during cleanup: %v", err)
		}
	})

	assertManagerRuntimeCleanup(t, candidate, 0)

	buildCalls := 0

	err := manager.reload(
		func() (*runtime.Runtime, error) {
			buildCalls++
			return candidate.runtime, nil
		},
	)
	if err != nil {
		t.Fatalf("reload runtime: %v", err)
	}

	if buildCalls != 1 {
		t.Fatalf(
			"runtime builder calls = %d, want 1",
			buildCalls,
		)
	}

	// Successful reload must retire the previous runtime
	// before returning.
	assertManagerRuntimeCleanup(t, initial, 1)

	// The accepted candidate must remain operational.
	assertManagerRuntimeCleanup(t, candidate, 0)

	assertManagerProxyResponse(
		t,
		baseURL,
		"candidate-generation",
	)

	// The previous runtime must not be reusable.
	owner, err := initial.runtime.Claim()

	if owner != nil {
		owner.Retire()
		t.Fatal("retired initial runtime returned ownership")
	}

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable for initial runtime, got %v",
			err,
		)
	}

	// The candidate must now be exclusively server-owned.
	owner, err = candidate.runtime.Claim()

	if owner != nil {
		owner.Retire()
		t.Fatal("published candidate returned duplicate ownership")
	}

	if !errors.Is(err, runtime.ErrRuntimeAlreadyClaimed) {
		t.Fatalf(
			"expected ErrRuntimeAlreadyClaimed, got %v",
			err,
		)
	}

	if err := candidate.runtime.Discard(); !errors.Is(
		err,
		runtime.ErrRuntimeOwned,
	) {
		t.Fatalf(
			"expected ErrRuntimeOwned for candidate, got %v",
			err,
		)
	}

	assertManagerRuntimeCleanup(t, initial, 1)
	assertManagerRuntimeCleanup(t, candidate, 0)

	// Rejected disposal must not disrupt live traffic.
	assertManagerProxyResponse(
		t,
		baseURL,
		"candidate-generation",
	)

	// The server must retire the accepted candidate.
	if err := server.Shutdown(managerTestTimeout); err != nil {
		t.Fatalf("shutdown proxy server: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)
	assertManagerRuntimeCleanup(t, candidate, 1)

	owner, err = candidate.runtime.Claim()

	if owner != nil {
		owner.Retire()
		t.Fatal("retired candidate unexpectedly returned ownership")
	}

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable after shutdown, got %v",
			err,
		)
	}

	// Repeated shutdown must not finalize either generation
	// more than once.
	if err := server.Shutdown(managerTestTimeout); err != nil {
		t.Fatalf("repeat proxy shutdown: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)
	assertManagerRuntimeCleanup(t, candidate, 1)
}

func TestManagerReload_RunningServerRejectsForeignCandidate(
	t *testing.T,
) {
	logger := newManagerTestLogger()

	initialBackend := newManagerTestBackend(
		t,
		"target-generation",
	)

	foreignBackend := newManagerTestBackend(
		t,
		"foreign-generation",
	)

	initial := newManagerRoutableRuntime(
		t,
		1,
		initialBackend.URL,
	)

	server, baseURL := startManagerTestServer(
		t,
		initial,
		logger,
	)

	foreign := newManagerRoutableRuntime(
		t,
		2,
		foreignBackend.URL,
	)

	foreignServer, foreignBaseURL := startManagerTestServer(
		t,
		foreign,
		logger,
	)

	manager := NewManager("", logger)
	manager.SetServer(server)

	// Both publishers must initially be operational.
	assertManagerProxyResponse(
		t,
		baseURL,
		"target-generation",
	)

	assertManagerProxyResponse(
		t,
		foreignBaseURL,
		"foreign-generation",
	)

	assertManagerRuntimeCleanup(t, initial, 0)
	assertManagerRuntimeCleanup(t, foreign, 0)

	buildCalls := 0

	err := manager.reload(
		func() (*runtime.Runtime, error) {
			buildCalls++
			return foreign.runtime, nil
		},
	)

	// Unlike the previous foreign-candidate test, the target
	// server is running and reaches the ownership claim.
	if !errors.Is(err, runtime.ErrRuntimeAlreadyClaimed) {
		t.Fatalf(
			"expected ErrRuntimeAlreadyClaimed, got %v",
			err,
		)
	}

	if buildCalls != 1 {
		t.Fatalf(
			"runtime builder calls = %d, want 1",
			buildCalls,
		)
	}

	// Neither the failed claim nor the manager's disposal
	// attempt may finalize either runtime.
	assertManagerRuntimeCleanup(t, initial, 0)
	assertManagerRuntimeCleanup(t, foreign, 0)

	// Both servers must continue routing independently.
	assertManagerProxyResponse(
		t,
		baseURL,
		"target-generation",
	)

	assertManagerProxyResponse(
		t,
		foreignBaseURL,
		"foreign-generation",
	)

	if err := foreign.runtime.Discard(); !errors.Is(
		err,
		runtime.ErrRuntimeOwned,
	) {
		t.Fatalf(
			"expected ErrRuntimeOwned for foreign runtime, got %v",
			err,
		)
	}

	assertManagerRuntimeCleanup(t, foreign, 0)

	// Retiring the target runtime must not affect the
	// independently published foreign runtime.
	if err := server.Shutdown(managerTestTimeout); err != nil {
		t.Fatalf("shutdown target server: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)
	assertManagerRuntimeCleanup(t, foreign, 0)

	assertManagerProxyResponse(
		t,
		foreignBaseURL,
		"foreign-generation",
	)

	// Only the foreign publisher may retire its runtime.
	if err := foreignServer.Shutdown(managerTestTimeout); err != nil {
		t.Fatalf("shutdown foreign server: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)
	assertManagerRuntimeCleanup(t, foreign, 1)

	owner, err := foreign.runtime.Claim()

	if owner != nil {
		owner.Retire()
		t.Fatal("retired foreign runtime returned ownership")
	}

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable for foreign runtime, got %v",
			err,
		)
	}
}

func TestManagerReload_BuildFailurePreservesActiveRuntime(
	t *testing.T,
) {
	logger := newManagerTestLogger()

	backend := newManagerTestBackend(
		t,
		"initial-generation",
	)

	initial := newManagerRoutableRuntime(
		t,
		1,
		backend.URL,
	)

	server, baseURL := startManagerTestServer(
		t,
		initial,
		logger,
	)

	manager := NewManager("", logger)
	manager.SetServer(server)

	// Establish that the initial runtime is operational.
	assertManagerProxyResponse(
		t,
		baseURL,
		"initial-generation",
	)

	assertManagerRuntimeCleanup(t, initial, 0)

	buildErr := errors.New("runtime construction failed")
	buildCalls := 0

	err := manager.reload(
		func() (*runtime.Runtime, error) {
			buildCalls++
			return nil, buildErr
		},
	)

	// The manager must propagate the original builder error.
	if err != buildErr {
		t.Fatalf(
			"expected original build error %v, got %v",
			buildErr,
			err,
		)
	}

	if buildCalls != 1 {
		t.Fatalf(
			"runtime builder calls = %d, want 1",
			buildCalls,
		)
	}

	// Construction failure must not retire the active runtime.
	assertManagerRuntimeCleanup(t, initial, 0)

	// The original routing graph must remain operational.
	assertManagerProxyResponse(
		t,
		baseURL,
		"initial-generation",
	)

	// The active runtime must remain exclusively server-owned.
	if err := initial.runtime.Discard(); !errors.Is(
		err,
		runtime.ErrRuntimeOwned,
	) {
		t.Fatalf(
			"expected ErrRuntimeOwned for initial runtime, got %v",
			err,
		)
	}

	assertManagerRuntimeCleanup(t, initial, 0)

	assertManagerProxyResponse(
		t,
		baseURL,
		"initial-generation",
	)

	// Normal shutdown must still retire the initial runtime.
	if err := server.Shutdown(managerTestTimeout); err != nil {
		t.Fatalf("shutdown proxy server: %v", err)
	}

	assertManagerRuntimeCleanup(t, initial, 1)

	owner, err := initial.runtime.Claim()

	if owner != nil {
		owner.Retire()
		t.Fatal("retired initial runtime returned ownership")
	}

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable, got %v",
			err,
		)
	}
}

func TestManagerReload_WithoutServerDoesNotBuildRuntime(
	t *testing.T,
) {
	logger := newManagerTestLogger()

	manager := NewManager("", logger)

	buildCalls := 0

	err := manager.reload(
		func() (*runtime.Runtime, error) {
			buildCalls++

			return nil, errors.New(
				"runtime builder must not be invoked",
			)
		},
	)

	if err == nil {
		t.Fatal("expected reload without server to fail")
	}

	if buildCalls != 0 {
		t.Fatalf(
			"runtime builder calls = %d, want 0",
			buildCalls,
		)
	}

	if got, want := err.Error(),
		"reload manager has no server"; got != want {
		t.Fatalf(
			"reload error = %q, want %q",
			got,
			want,
		)
	}
}
