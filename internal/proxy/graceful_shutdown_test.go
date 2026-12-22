package proxy

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"torus-proxy/internal/runtime"
)

// Start returning tells us Serve has exited. Shutdown may still be draining.
func startLifecycleServer(t *testing.T, s *Server, start func(string) error) (string, <-chan struct{}) {
	t.Helper()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		if err := start("127.0.0.1:0"); err != nil {
			t.Errorf("Start: %v", err)
		}
	}()
	t.Cleanup(func() {
		if err := s.Shutdown(5 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
		awaitLifecycleEvent(t, exited, "Serve exit")
	})
	awaitLifecycleEvent(t, s.startDone, "startup")
	addr, err := s.WaitStarted()
	if err != nil || addr == "" {
		t.Fatalf("WaitStarted: %q %v", addr, err)
	}
	return addr, exited
}

func awaitLifecycleEvent[T any](t *testing.T, ch <-chan T, name string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
		panic("unreachable")
	}
}

func TestGracefulShutdown(t *testing.T) {
	testLifecycleDrain(t, false)
}

func TestServerShutdown_MarksUnreadyBeforeDrain(t *testing.T) {
	testLifecycleDrain(t, true)
}

// Hold a real HTTP request either at the upstream or just before admission.
// In both cases the listener must close before we allow the request to finish.
func testLifecycleDrain(t *testing.T, beforeAdmission bool) {
	t.Helper()
	entered := make(chan struct{})
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	hold := func() {
		close(entered)
		<-gate
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !beforeAdmission {
			hold()
		}
		_, _ = io.WriteString(w, "OK")
	}))
	t.Cleanup(backend.Close)
	s := mustNewServer(t, buildRuntime(t, 1, []string{backend.URL}), testLogger)
	start := s.Start
	if beforeAdmission {
		deps := realServerStartDeps()
		deps.serve = func(srv *http.Server, ln net.Listener) error {
			next := srv.Handler
			srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api" {
					hold()
				}
				next.ServeHTTP(w, r)
			})
			return srv.Serve(ln)
		}
		start = func(addr string) error { return s.start(addr, deps) }
	}
	addr, exited := startLifecycleServer(t, s, start)
	defer release()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	base := "http://" + addr
	resp, err := client.Get(base + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial readiness: %s", resp.Status)
	}
	result := make(chan error, 1)
	go func() {
		resp, err := client.Get(base + "/api")
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			err = errors.Join(readErr, resp.Body.Close())
			if err == nil && (resp.StatusCode != http.StatusOK || string(body) != "OK") {
				err = errors.New("in-flight request lost its upstream response")
			}
		}
		result <- err
	}()
	awaitLifecycleEvent(t, entered, "request barrier")
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(10 * time.Second) }()
	awaitLifecycleEvent(t, exited, "listener closure")
	if s.ready.Load() || serverState(s.state.Load()) != serverShuttingDown {
		t.Fatal("expected an unready server draining the request")
	}
	select {
	case err := <-done:
		t.Fatalf("shutdown returned with a blocked handler: %v", err)
	default:
	}
	candidate := runtime.NewRuntime(2, "", nil, nil, false, nil)
	if err := s.Reload(candidate); !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("reload during drain: %v", err)
	}
	if err := candidate.Discard(); err != nil {
		t.Fatalf("rejected candidate was claimed: %v", err)
	}
	if resp, err := client.Get(base + "/readyz"); err == nil {
		resp.Body.Close()
		t.Fatal("listener accepted a new request during drain")
	}
	release()
	if err := awaitLifecycleEvent(t, result, "response"); err != nil {
		t.Fatal(err)
	}
	if err := awaitLifecycleEvent(t, done, "shutdown"); err != nil {
		t.Fatal(err)
	}
}

// TestGracefulShutdown_ForceCancellation verifies that an in-flight request
// is cancelled when the graceful shutdown deadline is exceeded.
//
// The test exercises the full cancellation path:
//
//	shutdown timeout → forceCancel → request context cancellation →
//	upstream request exits → forced shutdown completes
func TestGracefulShutdown_ForceCancellation(t *testing.T) {
	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)

		<-r.Context().Done()

		close(requestCanceled)
	}))
	defer backend.Close()

	rt := buildRuntime(t, 1, []string{backend.URL})
	server := mustNewServer(t, rt, testLogger)

	startDone := make(chan error, 1)

	go func() {
		startDone <- server.Start("127.0.0.1:0")
	}()

	addr, err := server.WaitStarted()
	if err != nil {
		t.Fatalf("server failed to start: %v", err)
	}

	requestDone := make(chan error, 1)

	go func() {
		resp, err := http.Get("http://" + addr + "/api")
		if err != nil {
			requestDone <- err
			return
		}

		defer resp.Body.Close()

		_, err = io.ReadAll(resp.Body)
		requestDone <- err
	}()

	// Ensure the request has reached the upstream before shutdown begins.
	select {
	case <-requestStarted:
		// Expected.
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream request to start")
	}

	// Force the graceful shutdown deadline to expire while the request is
	// still blocked in the upstream.
	if err := server.Shutdown(100 * time.Millisecond); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}

	// forceCancel() should propagate cancellation through the request context
	// to the upstream ReverseProxy request.
	select {
	case <-requestCanceled:
		// Expected.
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request was not cancelled")
	}

	// The proxy request must also terminate.
	select {
	case <-requestDone:
		// Expected.
	case <-time.After(2 * time.Second):
		t.Fatal("proxy request did not terminate after forced cancellation")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf(
			"expected serverStopped after forced shutdown, got %v",
			got,
		)
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after forced shutdown")
	}

	// Start should return normally after http.Server.Shutdown().
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("server start returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server Start did not return after shutdown")
	}
}
