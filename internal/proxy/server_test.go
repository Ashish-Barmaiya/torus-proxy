package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"torus-proxy/internal/routing"
	"torus-proxy/internal/runtime"
	"torus-proxy/internal/service"
	"torus-proxy/internal/upstream"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

var testLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

type closeTrackingListener struct {
	net.Listener
	closed chan struct{}
	once   sync.Once
}

func newCloseTrackingListener(ln net.Listener) *closeTrackingListener {
	return &closeTrackingListener{
		Listener: ln,
		closed:   make(chan struct{}),
	}
}

func (l *closeTrackingListener) Close() error {
	var err error

	l.once.Do(func() {
		err = l.Listener.Close()
		close(l.closed)
	})

	return err
}

// Shutdown emits this event after committing the state and readiness change,
// before waiting for startup. The callback must never block the shutdown owner.
type shutdownSignalHandler struct {
	slog.Handler
	began chan struct{}
}

func (h *shutdownSignalHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "Shutting down server" {
		select {
		case h.began <- struct{}{}:
		default:
		}
	}
	return h.Handler.Handle(ctx, r)
}

func serverWithShutdownSignal(t *testing.T, rt *runtime.Runtime) (*Server, func()) {
	t.Helper()
	h := &shutdownSignalHandler{Handler: testLogger.Handler(), began: make(chan struct{}, 1)}
	s := mustNewServer(t, rt, slog.New(h))
	return s, func() {
		t.Helper()
		select {
		case <-h.began:
		case <-time.After(3 * time.Second):
			t.Fatal("missing shutdown transition")
		}
		if s.ready.Load() || serverState(s.state.Load()) != serverShuttingDown {
			t.Fatal("expected shutdown to be blocked with readiness cleared")
		}
	}
}

func assertTerminalShutdown(t *testing.T, server *Server) {
	t.Helper()
	if err := server.Start("127.0.0.1:0"); !errors.Is(err, ErrServerStopped) {
		t.Fatalf("restart returned %v, want ErrServerStopped", err)
	}
	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("repeated shutdown: %v", err)
	}
}

func realServerStartDeps() serverStartDeps {
	return serverStartDeps{
		listen: net.Listen,
		serve: func(srv *http.Server, ln net.Listener) error {
			return srv.Serve(ln)
		},
	}
}

// markServerRunningForTest marks a server as running for tests that bypass Start
func markServerRunningForTest(server *Server) {
	server.state.Store(uint32(serverRunning))
	server.ready.Store(true)
}

func newRunningServerForShutdownTest(
	t *testing.T,
	rt *runtime.Runtime,
) *Server {
	t.Helper()

	server := mustNewServer(t, rt, testLogger)

	server.srv = &http.Server{}
	server.forceCancel = func() {}
	server.state.Store(uint32(serverRunning))
	server.ready.Store(true)

	return server
}

// buildRuntime creates a test runtime with the given upstreams routed under /api
func buildRuntime(t *testing.T, generation uint64, targetURLs []string) *runtime.Runtime {
	t.Helper()

	var backends []*upstream.Backend

	for _, url := range targetURLs {
		b, err := upstream.NewBackend(url, false)
		if err != nil {
			t.Fatalf("failed to build test backend node: %v", err)
		}
		backends = append(backends, b)
	}

	svc := service.NewService(backends)

	router := routing.NewRouter()
	router.AddRoute("/api", svc)

	return runtime.NewRuntime(
		generation,
		"",
		router,
		nil,
		false,
		nil,
	)
}

func buildRuntimeBlockedOnRetirement(
	t *testing.T,
	generation uint64,
) (*runtime.Runtime, <-chan struct{}, func()) {
	t.Helper()

	stopStarted := make(chan struct{})

	rt := runtime.NewRuntime(
		generation,
		"",
		routing.NewRouter(),
		nil,
		false,
		func() {
			close(stopStarted)
		},
	)

	// Keep runtime retirement blocked until the test explicitly releases it.
	rt.AddWorker()

	var releaseOnce sync.Once

	releaseWorker := func() {
		releaseOnce.Do(rt.DoneWorker)
	}

	t.Cleanup(releaseWorker)

	return rt, stopStarted, releaseWorker
}

// buildTracingRuntime creates a test runtime with observability enabled.
func buildTracingRuntime(
	t *testing.T,
	generation uint64,
	targetURLs []string,
) *runtime.Runtime {
	t.Helper()

	var backends []*upstream.Backend

	for _, url := range targetURLs {
		b, err := upstream.NewBackend(url, false)
		if err != nil {
			t.Fatalf("failed to build test backend node: %v", err)
		}

		backends = append(backends, b)
	}

	svc := service.NewService(backends)

	router := routing.NewRouter()
	router.AddRoute("/api", svc)

	return runtime.NewRuntime(
		generation,
		"",
		router,
		nil,
		true,
		nil,
	)
}

// setupProxy creates a server backed by a test runtime
func setupProxy(t *testing.T, targetURLs []string) *Server {
	t.Helper()
	return mustNewServer(t, buildRuntime(t, 1, targetURLs), testLogger)
}

// TestProxyFlow_Basic verifies that requests are routed to the configured backend
func TestProxyFlow_Basic(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend_response"))
	}))
	defer backend.Close()

	proxy := setupProxy(t, []string{backend.URL})

	req := httptest.NewRequest("GET", "/api", nil)
	w := httptest.NewRecorder()

	proxy.Handler().ServeHTTP(w, req)

	resp := w.Result()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	if !strings.Contains(string(body), "backend_response") {
		t.Fatalf("unexpected body: %s", string(body))
	}
}

// TestProxyFlow_HeadersAndTracing verifies that forwarded requests contain an X-Request-ID
func TestProxyFlow_HeadersAndTracing(t *testing.T) {
	var capturedTrackingID string

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedTrackingID = r.Header.Get("X-Request-ID")
		_, _ = w.Write([]byte("ok"))
	}))

	defer backend.Close()

	proxy := setupProxy(t, []string{backend.URL})

	req := httptest.NewRequest("GET", "/api", nil)
	w := httptest.NewRecorder()

	proxy.Handler().ServeHTTP(w, req)

	if capturedTrackingID == "" {
		t.Error("expected proxy to inject a tracing X-Request-ID, got empty string")
	}
	if len(capturedTrackingID) != 36 {
		t.Errorf("expected standard crypto UUID format (36 chars), got length %d", len(capturedTrackingID))
	}
}

// TestProxyFlow_HTTPServerSpan verifies that proxied requests create the expected inbound HTTP server span.
func TestProxyFlow_HTTPServerSpan(t *testing.T) {
	previousProvider := otel.GetTracerProvider()
	previousPropagator := otel.GetTextMapPropagator()

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(recorder),
	)

	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(
		propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		),
	)

	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})

	backend := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	proxy := mustNewServer(t, buildTracingRuntime(
		t,
		7,
		[]string{backend.URL},
	),
		testLogger,
	)

	req := httptest.NewRequest(
		http.MethodGet,
		"https://proxy.example/api",
		nil,
	)

	req.Header.Set(
		"traceparent",
		"00-4bf92f3577b34da6a3ce929d3e0e4736-00f067aa0ba902b7-01",
	)
	req.Header.Set("X-Request-ID", "request-123")

	w := httptest.NewRecorder()

	proxy.Handler().ServeHTTP(w, req)

	if got := w.Result().StatusCode; got != http.StatusOK {
		t.Fatalf("expected 200, got %d", got)
	}

	spans := recorder.Ended()

	if len(spans) != 1 {
		t.Fatalf("recorded spans = %d, want 1", len(spans))
	}

	span := spans[0]

	if span.Name() != "GET /api" {
		t.Fatalf("span name = %q, want %q", span.Name(), "GET /api")
	}

	if span.SpanKind() != trace.SpanKindServer {
		t.Fatalf(
			"span kind = %v, want %v",
			span.SpanKind(),
			trace.SpanKindServer,
		)
	}

	if got := span.Parent().TraceID().String(); got != "4bf92f3577b34da6a3ce929d3e0e4736" {
		t.Fatalf(
			"parent trace ID = %q, want %q",
			got,
			"4bf92f3577b34da6a3ce929d3e0e4736",
		)
	}

	if value, ok := spanAttribute(span, "http.request.method"); !ok ||
		value.AsString() != "GET" {
		t.Fatalf(
			"http.request.method = %v, want GET",
			value,
		)
	}

	if _, ok := spanAttribute(span, "url.path"); ok {
		t.Fatal("unexpected url.path in server span")
	}

	if value, ok := spanAttribute(span, "url.scheme"); !ok ||
		value.AsString() != "https" {
		t.Fatalf(
			"url.scheme = %v, want https",
			value,
		)
	}

	if value, ok := spanAttribute(span, "http.route"); !ok ||
		value.AsString() != "/api" {
		t.Fatalf(
			"http.route = %v, want /api",
			value,
		)
	}

	if value, ok := spanAttribute(span, "http.response.status_code"); !ok ||
		value.AsInt64() != 200 {
		t.Fatalf(
			"http.response.status_code = %v, want 200",
			value,
		)
	}

	if value, ok := spanAttribute(span, "torus.runtime.generation"); !ok ||
		value.AsInt64() != 7 {
		t.Fatalf(
			"torus.runtime.generation = %v, want 7",
			value,
		)
	}

	if _, ok := spanAttribute(span, "torus.request.id"); ok {
		t.Fatal("unexpected torus.request.id in server span")
	}
}

// spanAttribute returns the value of a span attribute by key.
func spanAttribute(
	span sdktrace.ReadOnlySpan,
	key string,
) (attribute.Value, bool) {
	for _, attr := range span.Attributes() {
		if string(attr.Key) == key {
			return attr.Value, true
		}
	}

	return attribute.Value{}, false
}

func TestProxyFlow_HTTPServerSpan_Disabled(t *testing.T) {
	previousProvider := otel.GetTracerProvider()

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(recorder),
	)

	otel.SetTracerProvider(provider)

	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(previousProvider)
	})

	backend := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	proxy := mustNewServer(t, buildRuntime(t, 1, []string{backend.URL}),
		testLogger,
	)

	req := httptest.NewRequest(
		http.MethodGet,
		"/api",
		nil,
	)

	w := httptest.NewRecorder()

	proxy.Handler().ServeHTTP(w, req)

	if got := w.Result().StatusCode; got != http.StatusOK {
		t.Fatalf("expected 200, got %d", got)
	}

	if got := len(recorder.Ended()); got != 0 {
		t.Fatalf("recorded spans = %d, want 0", got)
	}
}

func TestProxyFlow_HTTPServerSpan_InternalServerError(t *testing.T) {
	previousProvider := otel.GetTracerProvider()

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(recorder),
	)

	otel.SetTracerProvider(provider)

	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
		otel.SetTracerProvider(previousProvider)
	})

	backend := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		http.Error(w, "backend error", http.StatusInternalServerError)
	}))
	defer backend.Close()

	proxy := mustNewServer(t, buildTracingRuntime(
		t,
		8,
		[]string{backend.URL},
	),
		testLogger,
	)

	req := httptest.NewRequest(
		http.MethodGet,
		"/api",
		nil,
	)

	w := httptest.NewRecorder()

	proxy.Handler().ServeHTTP(w, req)

	if got := w.Result().StatusCode; got != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", got)
	}

	spans := recorder.Ended()

	if len(spans) != 1 {
		t.Fatalf("recorded spans = %d, want 1", len(spans))
	}

	span := spans[0]

	if span.Status().Code != codes.Error {
		t.Fatalf(
			"span status = %v, want %v",
			span.Status().Code,
			codes.Error,
		)
	}

	value, ok := spanAttribute(span, "error.type")
	if !ok {
		t.Fatal("expected error.type attribute")
	}

	if got := value.AsString(); got != "500" {
		t.Fatalf("error.type = %q, want %q", got, "500")
	}
}

// TestProxyFlow_NotFound verifies that unmatched routes return 404
func TestProxyFlow_NotFound(t *testing.T) {
	proxy := setupProxy(t, nil)

	req := httptest.NewRequest("GET", "/unknown", nil)
	w := httptest.NewRecorder()

	proxy.Handler().ServeHTTP(w, req)

	if w.Result().StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Result().StatusCode)
	}
}

// TestProxyFlow_LoadBalancing verifies round-robin distribution across backends
func TestProxyFlow_LoadBalancing(t *testing.T) {
	backend1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("S1"))
	}))
	defer backend1.Close()

	backend2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("S2"))
	}))
	defer backend2.Close()

	proxy := setupProxy(t, []string{backend1.URL, backend2.URL})

	results := make(map[string]int)

	for i := 0; i < 10; i++ {
		req := httptest.NewRequest("GET", "/api", nil)
		w := httptest.NewRecorder()

		proxy.Handler().ServeHTTP(w, req)

		body, _ := io.ReadAll(w.Result().Body)
		results[string(body)]++
	}

	if len(results) < 2 {
		t.Fatalf("expected load balancing across backends, got: %v", results)
	}
}

// TestProxyFlow_Concurrency verifies concurrent requests can be served safely
func TestProxyFlow_Concurrency(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	proxy := setupProxy(t, []string{backend.URL})

	defer func() {
		if err := proxy.Shutdown(5 * time.Second); err != nil {
			t.Fatal(err)
		}
	}()

	var wg sync.WaitGroup

	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			req := httptest.NewRequest("GET", "/api", nil)
			w := httptest.NewRecorder()

			proxy.Handler().ServeHTTP(w, req)

			if w.Result().StatusCode != http.StatusOK {
				t.Errorf("unexpected status: %d", w.Result().StatusCode)
			}
		}()
	}

	wg.Wait()
}

// TestProxyFlow_BackendFailure verifies that an upstream failure returns 502
func TestProxyFlow_BackendFailure(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))

	proxy := setupProxy(t, []string{backend.URL})

	// simulate failure by forcing connection closure error
	backend.Close()

	req := httptest.NewRequest("GET", "/api", nil)
	w := httptest.NewRecorder()

	proxy.Handler().ServeHTTP(w, req)

	if w.Result().StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d", w.Result().StatusCode)
	}
}

// TestServerReload_RuntimeSwap verifies that a successful reload replaces the
// active runtime used by subsequent requests.
func TestServerReload_RuntimeSwap(t *testing.T) {
	backendA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("A"))
	}))
	defer backendA.Close()

	backendB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("B"))
	}))
	defer backendB.Close()

	rt1 := buildRuntime(t, 1, []string{backendA.URL})
	rt2 := buildRuntime(t, 2, []string{backendB.URL})

	server := mustNewServer(t, rt1, testLogger)
	markServerRunningForTest(server)

	req := httptest.NewRequest(http.MethodGet, "/api", nil)
	w := httptest.NewRecorder()

	server.Handler().ServeHTTP(w, req)

	body, _ := io.ReadAll(w.Result().Body)
	if string(body) != "A" {
		t.Fatalf("expected backend A before reload, got %q", body)
	}

	if err := server.Reload(rt2); err != nil {
		t.Fatalf("reload failed: %v", err)
	}

	req = httptest.NewRequest(http.MethodGet, "/api", nil)
	w = httptest.NewRecorder()

	server.Handler().ServeHTTP(w, req)

	body, _ = io.ReadAll(w.Result().Body)
	if string(body) != "B" {
		t.Fatalf("expected backend B after reload, got %q", body)
	}
}

// TestServerReload_WaitsForActiveRequests verifies that the old runtime is
// not retired until its in-flight requests complete.
func TestServerReload_WaitsForActiveRequests(t *testing.T) {
	block := make(chan struct{})
	requestStarted := make(chan struct{})

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)

		<-block

		_, _ = w.Write([]byte("done"))
	}))
	defer backend.Close()

	rt1 := buildRuntime(t, 1, []string{backend.URL})
	rt2 := buildRuntime(t, 2, []string{backend.URL})

	server := mustNewServer(t, rt1, testLogger)
	markServerRunningForTest(server)

	requestDone := make(chan struct{})

	go func() {
		defer close(requestDone)

		req := httptest.NewRequest(http.MethodGet, "/api", nil)
		w := httptest.NewRecorder()

		server.Handler().ServeHTTP(w, req)

		if w.Result().StatusCode != http.StatusOK {
			t.Errorf("expected 200, got %d", w.Result().StatusCode)
		}
	}()

	// Ensure the request has reached the backend and is therefore
	// associated with Runtime 1 before reload starts
	select {
	case <-requestStarted:
		// Expected
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for request to reach backend")
	}

	reloadDone := make(chan error, 1)

	go func() {
		reloadDone <- server.Reload(rt2)
	}()

	// Reload should block while Runtime 1 still has an active request.
	select {
	case err := <-reloadDone:
		t.Fatalf("reload returned before active request completed: %v", err)
	case <-time.After(100 * time.Millisecond):
		// Expected
	}

	// Allow the active request to finish
	close(block)

	select {
	case <-requestDone:
		// Expected
	case <-time.After(2 * time.Second):
		t.Fatal("active request did not complete")
	}

	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatalf("reload failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reload did not complete after active request finished")
	}
}

// TestServerReload_AfterShutdownBegins verifies that reloads are rejected once
// the server enters the shutting-down state.
func TestServerReload_AfterShutdownBegins(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend"))
	}))
	defer backend.Close()

	rt1 := buildRuntime(t, 1, []string{backend.URL})
	rt2 := buildRuntime(t, 2, []string{backend.URL})

	server := mustNewServer(t, rt1, testLogger)
	markServerRunningForTest(server)

	// Create a real HTTP server for Shutdown() to operate on
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to create listener: %v", err)
	}

	addr := listener.Addr().String()

	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})

	httpServer := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(requestStarted)

			<-releaseRequest

			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("done"))
		}),
	}

	server.srv = httpServer

	serveDone := make(chan error, 1)

	go func() {
		err := httpServer.Serve(listener)

		if err != nil && err != http.ErrServerClosed {
			serveDone <- err
			return
		}

		serveDone <- nil
	}()

	// Create an active request so http.Server.Shutdown() blocks
	// while waiting for that request to finish
	requestDone := make(chan error, 1)

	go func() {
		resp, err := http.Get("http://" + addr)
		if err != nil {
			requestDone <- err
			return
		}

		defer resp.Body.Close()

		_, err = io.ReadAll(resp.Body)
		requestDone <- err
	}()

	// Ensure Shutdown() will have an active request to wait for
	select {
	case <-requestStarted:
		// Expected
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for request to start")
	}

	// Begin shutdown
	shutdownDone := make(chan error, 1)

	go func() {
		shutdownDone <- server.Shutdown(5 * time.Second)
	}()

	// Wait until Shutdown() has entered its lifecycle transition
	deadline := time.Now().Add(2 * time.Second)

	for serverState(server.state.Load()) != serverShuttingDown {
		if time.Now().After(deadline) {
			t.Fatal("server did not enter shutting-down state")
		}

		time.Sleep(time.Millisecond)
	}

	// Shutdown has begun. Reload must now be rejected
	if err := server.Reload(rt2); !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf(
			"expected ErrServerNotRunning after shutdown began, got %v",
			err,
		)
	}

	// The old runtime must still be installed
	if got := activeRuntimeForTest(server).Generation; got != rt1.Generation {
		t.Fatalf(
			"runtime changed during shutdown: expected generation %d, got %d",
			rt1.Generation,
			got,
		)
	}

	// Allow the active request to finish so Shutdown() can complete
	close(releaseRequest)

	select {
	case err := <-requestDone:
		if err != nil {
			t.Fatalf("active request failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active request did not complete")
	}

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not complete")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf(
			"expected serverStopped after shutdown, got %v",
			got,
		)
	}

	// Ensure the Serve goroutine has exited
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("HTTP server failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP server did not stop")
	}
}

// TestServerShutdown_AfterReloadStopsNewRuntime verifies that shutdown retires
// the runtime that is active after a successful reload.
func TestServerShutdown_AfterReloadStopsNewRuntime(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend"))
	}))
	defer backend.Close()

	rt1 := buildRuntime(t, 1, []string{backend.URL})
	rt2 := buildRuntime(t, 2, []string{backend.URL})

	server := mustNewServer(t, rt1, testLogger)
	markServerRunningForTest(server)

	// Reload must succeed while the server is running
	if err := server.Reload(rt2); err != nil {
		t.Fatalf("reload failed: %v", err)
	}

	if got := activeRuntimeForTest(server).Generation; got != rt2.Generation {
		t.Fatalf(
			"expected runtime generation %d after reload, got %d",
			rt2.Generation,
			got,
		)
	}

	// Shutdown after the reload must retire the newly active runtime
	if err := server.Shutdown(5 * time.Second); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf(
			"expected serverStopped after shutdown, got %v",
			got,
		)
	}
}

// TestServerReload_AfterStopped verifies that stopped servers reject reloads
func TestServerReload_AfterStopped(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend"))
	}))
	defer backend.Close()

	rt1 := buildRuntime(t, 1, []string{backend.URL})
	rt2 := buildRuntime(t, 2, []string{backend.URL})

	server := mustNewServer(t, rt1, testLogger)
	markServerRunningForTest(server)

	// Shut the server down completely
	if err := server.Shutdown(0); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf(
			"expected serverStopped, got %v",
			got,
		)
	}

	// Reload must be rejected once the server has stopped
	err := server.Reload(rt2)

	if !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf(
			"expected ErrServerNotRunning after server stopped, got %v",
			err,
		)
	}

	// The stopped server must continue pointing at the original runtime
	if got := activeRuntimeForTest(server).Generation; got != rt1.Generation {
		t.Fatalf(
			"runtime changed after server stopped: expected generation %d, got %d",
			rt1.Generation,
			got,
		)
	}
}

// TestServerShutdown_ConcurrentCallsWaitForSameShutdown verifies that concurrent
// shutdown callers wait for the same shutdown operation.
func TestServerShutdown_ConcurrentCallsWaitForSameShutdown(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)

		<-releaseRequest

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("done"))
	}))
	defer backend.Close()

	rt := buildRuntime(t, 1, []string{backend.URL})
	server := mustNewServer(t, rt, testLogger)
	markServerRunningForTest(server)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to create listener: %v", err)
	}

	addr := listener.Addr().String()

	baseCtx, forceCancel := context.WithCancel(context.Background())
	defer forceCancel()

	mux := http.NewServeMux()
	mux.Handle("/", server.Handler())

	server.baseCtx = baseCtx
	server.forceCancel = forceCancel

	server.srv = &http.Server{
		Addr:    addr,
		Handler: mux,
		BaseContext: func(l net.Listener) context.Context {
			return baseCtx
		},
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	server.ready.Store(true)

	go func() {
		_ = server.srv.Serve(listener)
	}()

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

	select {
	case <-requestStarted:
		// Expected.
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for request to start")
	}

	// First shutdown starts and blocks on the active request
	firstShutdownDone := make(chan error, 1)

	go func() {
		firstShutdownDone <- server.Shutdown(5 * time.Second)
	}()

	// Wait until the first shutdown has entered SHUTTING_DOWN
	deadline := time.Now().Add(2 * time.Second)

	for serverState(server.state.Load()) != serverShuttingDown {
		if time.Now().After(deadline) {
			t.Fatal("server did not enter shutting-down state")
		}

		time.Sleep(time.Millisecond)
	}

	// Second shutdown starts while the first one is still in progress
	secondShutdownDone := make(chan error, 1)

	go func() {
		secondShutdownDone <- server.Shutdown(5 * time.Second)
	}()

	// The second shutdown must not report completion while the first
	// shutdown is still waiting for the active request
	select {
	case err := <-secondShutdownDone:
		t.Fatalf(
			"second shutdown returned before first shutdown completed: %v",
			err,
		)
	case <-time.After(100 * time.Millisecond):
		// Expected
	}

	// Let the active request finish
	close(releaseRequest)

	select {
	case err := <-requestDone:
		if err != nil {
			t.Fatalf("active request failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active request did not complete")
	}

	// First shutdown should now complete
	select {
	case err := <-firstShutdownDone:
		if err != nil {
			t.Fatalf("first shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first shutdown did not complete")
	}

	// Second shutdown should also complete after the first one
	select {
	case err := <-secondShutdownDone:
		if err != nil {
			t.Fatalf("second shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second shutdown did not complete")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf(
			"expected serverStopped, got %v",
			got,
		)
	}
}

// TestServerReload_ConcurrentReloads verifies that concurrent runtime swaps are
// serialized safely and leave a valid runtime active.
func TestServerReload_ConcurrentReloads(t *testing.T) {
	rt1 := runtime.NewRuntime(1, "", nil, nil, false, nil)
	rt2 := runtime.NewRuntime(2, "", nil, nil, false, nil)
	rt3 := runtime.NewRuntime(3, "", nil, nil, false, nil)

	server := mustNewServer(t, rt1, testLogger)
	markServerRunningForTest(server)

	start := make(chan struct{})
	reloadDone := make(chan error, 2)

	go func() {
		<-start
		reloadDone <- server.Reload(rt2)
	}()

	go func() {
		<-start
		reloadDone <- server.Reload(rt3)
	}()

	// Release both reloads simultaneously
	close(start)

	var errs []error

	for range 2 {
		select {
		case err := <-reloadDone:
			errs = append(errs, err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for concurrent reload")
		}
	}

	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent reload failed: %v", err)
		}
	}

	finalRuntime := activeRuntimeForTest(server)
	if finalRuntime == nil {
		t.Fatal("expected an active runtime after concurrent reload")
	}

	// Runtime 1 must no longer be active
	if finalRuntime.Generation == rt1.Generation {
		t.Fatalf("runtime 1 remained active after concurrent reloads")
	}

	// The final runtime must be one of the two successfully reloaded runtimes
	if finalRuntime.Generation != rt2.Generation &&
		finalRuntime.Generation != rt3.Generation {
		t.Fatalf(
			"unexpected final runtime generation: %d",
			finalRuntime.Generation,
		)
	}
}

// TestServerStart_ListenerFailureStopsServer verifies that a listener failure
// terminates startup and leaves the server stopped.
func TestServerStart_ListenerFailureStopsServer(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend"))
	}))
	defer backend.Close()

	rt := buildRuntime(t, 1, []string{backend.URL})
	server := mustNewServer(t, rt, testLogger)

	// Occupy the address so the server's listener creation fails
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to create blocking listener: %v", err)
	}
	defer listener.Close()

	addr := listener.Addr().String()

	err = server.Start(addr)
	if err == nil {
		t.Fatal("expected Start to fail because the address is already in use")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf(
			"expected serverStopped after startup failure, got %v",
			got,
		)
	}

	if server.ready.Load() {
		t.Fatal("server must not remain ready after startup failure")
	}
}

// TestServerStart_UnexpectedServeFailureStopsServer verifies that an unexpected
// Serve failure transitions the running server to stopped.
func TestServerStart_UnexpectedServeFailureStopsServer(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("backend"))
	}))
	defer backend.Close()

	rt := buildRuntime(t, 1, []string{backend.URL})
	server := mustNewServer(t, rt, testLogger)

	startDone := make(chan error, 1)

	go func() {
		startDone <- server.Start("127.0.0.1:0")
	}()

	// Wait until Start() has successfully created the listener
	select {
	case <-server.startDone:
		// Listener is ready
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server listener")
	}

	if addr, err := server.WaitStarted(); err != nil || addr == "" {
		t.Fatalf("startup failed: address=%q err=%v", addr, err)
	}

	// Simulate an unexpected external listener failure
	if server.listener == nil {
		t.Fatal("server listener is nil after startup")
	}

	if err := server.listener.Close(); err != nil {
		t.Fatalf("failed to close listener: %v", err)
	}

	// Start() should return the unexpected Serve() error
	select {
	case err := <-startDone:
		if err == nil {
			t.Fatal("expected Start to return an unexpected Serve error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after listener failure")
	}

	// A server that can no longer serve traffic must not remain RUNNING
	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf(
			"expected serverStopped after unexpected Serve failure, got %v",
			got,
		)
	}

	if server.ready.Load() {
		t.Fatal("server must not remain ready after unexpected Serve failure")
	}
}

func TestServerStart_ListenerFailureWaitsForRuntimeCleanup(t *testing.T) {
	rt, stopStarted, releaseWorker := buildRuntimeBlockedOnRetirement(t, 1)
	server := mustNewServer(t, rt, testLogger)

	// Occupy the address to force net.Listen() to fail.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("create blocking listener: %v", err)
	}
	defer listener.Close()

	startDone := make(chan error, 1)

	go func() {
		startDone <- server.Start(listener.Addr().String())
	}()

	// Runtime retirement must have started before testing concurrent shutdown.
	select {
	case <-stopStarted:
	case err := <-startDone:
		t.Fatalf("Start returned before runtime cleanup signal: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runtime cleanup to start")
	}

	shutdownDone := make(chan error, 1)

	go func() {
		shutdownDone <- server.Shutdown(time.Second)
	}()

	// Shutdown must not report success while runtime retirement is blocked.
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned before runtime cleanup completed: %v", err)
	case <-time.After(100 * time.Millisecond):
		// Expected.
	}

	releaseWorker()

	select {
	case err := <-startDone:
		if err == nil {
			t.Fatal("expected listener creation failure")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after runtime cleanup")
	}

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after runtime cleanup")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}
}

func TestServerStart_UnexpectedServeFailureWaitsForRuntimeCleanup(
	t *testing.T,
) {
	rt, stopStarted, releaseWorker := buildRuntimeBlockedOnRetirement(t, 1)
	server := mustNewServer(t, rt, testLogger)

	startDone := make(chan error, 1)

	go func() {
		startDone <- server.Start("127.0.0.1:0")
	}()

	select {
	case <-server.startDone:
		// Listener successfully created.
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server listener")
	}

	if addr, err := server.WaitStarted(); err != nil || addr == "" {
		t.Fatalf("startup failed: address=%q err=%v", addr, err)
	}

	if server.listener == nil {
		t.Fatal("server listener is nil")
	}

	if err := server.listener.Close(); err != nil {
		t.Fatalf("close server listener: %v", err)
	}

	select {
	case <-stopStarted:
	case err := <-startDone:
		t.Fatalf("Start returned before runtime cleanup signal: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runtime cleanup to start")
	}

	shutdownDone := make(chan error, 1)

	go func() {
		shutdownDone <- server.Shutdown(time.Second)
	}()

	// A concurrent Shutdown must wait for the cleanup owned by Start().
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned before runtime cleanup completed: %v", err)
	case <-time.After(100 * time.Millisecond):
		// Expected.
	}

	releaseWorker()

	select {
	case err := <-startDone:
		if err == nil {
			t.Fatal("expected unexpected Serve failure")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after runtime cleanup")
	}

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not return after runtime cleanup")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}
}

func TestServerShutdown_BeforeStartPreventsStart(t *testing.T) {
	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		nil,
	)

	server := mustNewServer(t, rt, testLogger)

	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}

	addr, startResultErr := server.WaitStarted()

	if addr != "" {
		t.Fatalf("startup address = %q, want empty", addr)
	}

	if !errors.Is(startResultErr, ErrServerStopped) {
		t.Fatalf(
			"startup result = %v, want ErrServerStopped",
			startResultErr,
		)
	}

	assertTerminalShutdown(t, server)

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	if server.ready.Load() {
		t.Fatal("server became ready after shutdown")
	}
}

func TestServerStart_ConcurrentCallsOnlyOneStarts(t *testing.T) {
	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		nil,
	)

	server := mustNewServer(t, rt, testLogger)

	listenEntered := make(chan struct{})
	releaseListen := make(chan struct{})

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseListen)
		})
	}
	defer release()

	deps := realServerStartDeps()
	deps.listen = func(network, address string) (net.Listener, error) {
		close(listenEntered)
		<-releaseListen

		return net.Listen(network, address)
	}

	firstStartResult := make(chan error, 1)

	go func() {
		firstStartResult <- server.start("127.0.0.1:0", deps)
	}()

	select {
	case <-listenEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first Start did not reach listener creation")
	}

	// The first Start owns the STARTING state.
	if got := serverState(server.state.Load()); got != serverStarting {
		t.Fatalf("server state = %v, want serverStarting", got)
	}

	// A second Start must be rejected.
	secondErr := server.Start("127.0.0.1:0")

	if !errors.Is(secondErr, ErrServerAlreadyStarted) {
		t.Fatalf(
			"second Start error = %v, want ErrServerAlreadyStarted",
			secondErr,
		)
	}

	// Allow the first Start to continue.
	release()

	addr, err := server.WaitStarted()
	if err != nil {
		t.Fatalf("first startup failed: %v", err)
	}

	if addr == "" {
		t.Fatal("successful startup returned an empty address")
	}

	if got := serverState(server.state.Load()); got != serverRunning {
		t.Fatalf("server state = %v, want serverRunning", got)
	}

	if err := server.Shutdown(5 * time.Second); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	select {
	case err := <-firstStartResult:
		if err != nil {
			t.Fatalf("first Start returned an error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first Start did not return after shutdown")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}
}

func TestServerStart_ShutdownBeforeListenerPublication(t *testing.T) {
	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		nil,
	)

	server, waitShutdown := serverWithShutdownSignal(t, rt)

	listenEntered := make(chan struct{})
	releaseListen := make(chan struct{})

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseListen)
		})
	}
	defer release()

	var createdListener *closeTrackingListener

	deps := realServerStartDeps()
	deps.listen = func(network, address string) (net.Listener, error) {
		close(listenEntered)
		<-releaseListen

		ln, err := net.Listen(network, address)
		if err != nil {
			return nil, err
		}

		createdListener = newCloseTrackingListener(ln)
		return createdListener, nil
	}

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.start("127.0.0.1:0", deps)
	}()

	select {
	case <-listenEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not reach listener creation")
	}

	shutdownResult := make(chan error, 1)

	go func() {
		shutdownResult <- server.Shutdown(5 * time.Second)
	}()

	waitShutdown()

	// Listener creation finishes only after Shutdown owns the lifecycle.
	release()

	addr, startErr := server.WaitStarted()

	if addr != "" {
		t.Fatalf("startup address = %q, want empty", addr)
	}

	if !errors.Is(startErr, ErrServerShuttingDown) {
		t.Fatalf(
			"startup error = %v, want ErrServerShuttingDown",
			startErr,
		)
	}

	select {
	case err := <-startResult:
		if err != nil {
			t.Fatalf("Start returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after startup was aborted")
	}

	select {
	case err := <-shutdownResult:
		if err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not complete")
	}

	if createdListener == nil {
		t.Fatal("listener was not created")
	}

	select {
	case <-createdListener.closed:
		// Expected: Start closed its unpublished listener.
	default:
		t.Fatal("unpublished listener was not closed")
	}

	if server.srv != nil {
		t.Fatal("HTTP server was published even though shutdown won")
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after shutdown")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}
	assertTerminalShutdown(t, server)
}

func TestServerStart_ShutdownBeforeServeRegistration(t *testing.T) {
	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		nil,
	)

	server, waitShutdown := serverWithShutdownSignal(t, rt)

	serveEntered := make(chan struct{})
	releaseServe := make(chan struct{})

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseServe)
		})
	}
	defer release()

	var createdListener *closeTrackingListener

	deps := realServerStartDeps()

	deps.listen = func(network, address string) (net.Listener, error) {
		ln, err := net.Listen(network, address)
		if err != nil {
			return nil, err
		}

		createdListener = newCloseTrackingListener(ln)
		return createdListener, nil
	}

	deps.serve = func(srv *http.Server, ln net.Listener) error {
		// Resources are already published at this point.
		// Serve has not registered the listener yet.
		close(serveEntered)

		<-releaseServe

		return srv.Serve(ln)
	}

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.start("127.0.0.1:0", deps)
	}()

	select {
	case <-serveEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not reach the Serve barrier")
	}

	if got := serverState(server.state.Load()); got != serverStarting {
		t.Fatalf("server state = %v, want serverStarting", got)
	}

	if server.srv == nil {
		t.Fatal("expected HTTP server resources to be published")
	}

	shutdownResult := make(chan error, 1)

	go func() {
		shutdownResult <- server.Shutdown(5 * time.Second)
	}()

	// Shutdown must claim the lifecycle while Serve is paused.
	waitShutdown()

	// Allow the real Serve call to register the listener.
	release()

	addr, startErr := server.WaitStarted()

	if addr != "" {
		t.Fatalf("startup address = %q, want empty", addr)
	}

	if !errors.Is(startErr, ErrServerShuttingDown) {
		t.Fatalf(
			"startup error = %v, want ErrServerShuttingDown",
			startErr,
		)
	}

	// Shutdown is intentional, so Start must return normally.
	select {
	case err := <-startResult:
		if err != nil {
			t.Fatalf("Start returned unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after shutdown")
	}

	select {
	case err := <-shutdownResult:
		if err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not complete")
	}

	if createdListener == nil {
		t.Fatal("listener was not created")
	}

	select {
	case <-createdListener.closed:
		// Expected.
	default:
		t.Fatal("listener was not closed")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after shutdown")
	}
	assertTerminalShutdown(t, server)
}

func TestServerWaitStarted_MultipleWaiters(t *testing.T) {
	const waiterCount = 8

	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		nil,
	)

	server := mustNewServer(t, rt, testLogger)

	type result struct {
		addr string
		err  error
	}

	waitersReady := make(chan struct{}, waiterCount)
	results := make(chan result, waiterCount)

	for range waiterCount {
		go func() {
			waitersReady <- struct{}{}

			addr, err := server.WaitStarted()
			results <- result{
				addr: addr,
				err:  err,
			}
		}()
	}

	// Ensure all waiter goroutines have been launched before startup.
	for range waiterCount {
		select {
		case <-waitersReady:
		case <-time.After(2 * time.Second):
			t.Fatal("not all WaitStarted callers were launched")
		}
	}

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.Start("127.0.0.1:0")
	}()

	var expectedAddr string

	for range waiterCount {
		select {
		case got := <-results:
			if got.err != nil {
				t.Fatalf("WaitStarted returned error: %v", got.err)
			}

			if got.addr == "" {
				t.Fatal("WaitStarted returned an empty address")
			}

			if expectedAddr == "" {
				expectedAddr = got.addr
			} else if got.addr != expectedAddr {
				t.Fatalf(
					"WaitStarted returned inconsistent addresses: %q and %q",
					expectedAddr,
					got.addr,
				)
			}

		case <-time.After(5 * time.Second):
			t.Fatal("not all WaitStarted callers returned")
		}
	}

	if err := server.Shutdown(5 * time.Second); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	select {
	case err := <-startResult:
		if err != nil {
			t.Fatalf("Start returned an error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after shutdown")
	}
}

func TestServerWaitStarted_MultipleWaitersOnFailure(t *testing.T) {
	const waiterCount = 8

	expectedErr := errors.New("injected listener failure")

	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		nil,
	)

	server := mustNewServer(t, rt, testLogger)

	type result struct {
		addr string
		err  error
	}

	waitersReady := make(chan struct{}, waiterCount)
	results := make(chan result, waiterCount)

	for range waiterCount {
		go func() {
			waitersReady <- struct{}{}

			addr, err := server.WaitStarted()
			results <- result{
				addr: addr,
				err:  err,
			}
		}()
	}

	for range waiterCount {
		select {
		case <-waitersReady:
		case <-time.After(2 * time.Second):
			t.Fatal("not all WaitStarted callers were launched")
		}
	}

	deps := realServerStartDeps()
	deps.listen = func(network, address string) (net.Listener, error) {
		return nil, expectedErr
	}

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.start("127.0.0.1:0", deps)
	}()

	for range waiterCount {
		select {
		case got := <-results:
			if got.addr != "" {
				t.Fatalf("startup address = %q, want empty", got.addr)
			}

			if !errors.Is(got.err, expectedErr) {
				t.Fatalf(
					"WaitStarted error = %v, want %v",
					got.err,
					expectedErr,
				)
			}

		case <-time.After(5 * time.Second):
			t.Fatal("not all WaitStarted callers returned")
		}
	}

	select {
	case err := <-startResult:
		if !errors.Is(err, expectedErr) {
			t.Fatalf("Start error = %v, want %v", err, expectedErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after listener failure")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	// A caller arriving after startup failure must see the same result.
	addr, err := server.WaitStarted()

	if addr != "" {
		t.Fatalf("late WaitStarted address = %q, want empty", addr)
	}

	if !errors.Is(err, expectedErr) {
		t.Fatalf("late WaitStarted error = %v, want %v", err, expectedErr)
	}
}

func TestServerStart_ServeFailureBeforeAccept(t *testing.T) {
	expectedErr := errors.New("injected Serve failure")

	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		nil,
	)

	server := mustNewServer(t, rt, testLogger)

	var createdListener *closeTrackingListener

	deps := realServerStartDeps()

	deps.listen = func(network, address string) (net.Listener, error) {
		ln, err := net.Listen(network, address)
		if err != nil {
			return nil, err
		}

		createdListener = newCloseTrackingListener(ln)
		return createdListener, nil
	}

	deps.serve = func(srv *http.Server, ln net.Listener) error {
		// Simulate a Serve failure before Accept is reached.
		_ = ln.Close()
		return expectedErr
	}

	startErr := server.start("127.0.0.1:0", deps)

	if !errors.Is(startErr, expectedErr) {
		t.Fatalf("Start error = %v, want %v", startErr, expectedErr)
	}

	addr, waitErr := server.WaitStarted()

	if addr != "" {
		t.Fatalf("startup address = %q, want empty", addr)
	}

	if !errors.Is(waitErr, expectedErr) {
		t.Fatalf("WaitStarted error = %v, want %v", waitErr, expectedErr)
	}

	if createdListener == nil {
		t.Fatal("listener was not created")
	}

	select {
	case <-createdListener.closed:
		// Expected.
	default:
		t.Fatal("listener was not closed after Serve failure")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after Serve failure")
	}
}

func TestAcceptSignalListener_SignalsOnFirstAccept(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}

	wrapped := newAcceptSignalListener(ln)

	acceptResult := make(chan error, 1)

	go func() {
		_, err := wrapped.Accept()
		acceptResult <- err
	}()

	// The notification must close as soon as Accept is entered,
	// without waiting for a connection.
	select {
	case <-wrapped.accepted:
		// Expected.
	case <-time.After(2 * time.Second):
		_ = ln.Close()
		t.Fatal("Accept notification was not signalled")
	}

	// Closing the underlying listener releases the blocked Accept.
	if err := ln.Close(); err != nil {
		t.Fatalf("listener Close failed: %v", err)
	}

	select {
	case err := <-acceptResult:
		if err == nil {
			t.Fatal("Accept returned nil error after listener closure")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return after listener closure")
	}

	// Calling Accept again must not attempt to close the notification
	// channel a second time.
	_, err = wrapped.Accept()
	if err == nil {
		t.Fatal("second Accept returned nil error on a closed listener")
	}

	select {
	case <-wrapped.accepted:
		// The notification remains closed.
	default:
		t.Fatal("Accept notification unexpectedly became open")
	}
}

func TestServerStart_ListenerFailureRacesWithShutdown(t *testing.T) {
	expectedErr := errors.New("injected listener failure")

	stopStarted := make(chan struct{})
	var stopStartedOnce sync.Once

	var stopMu sync.Mutex
	stopCalls := 0

	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		func() {
			stopMu.Lock()
			stopCalls++
			stopMu.Unlock()

			stopStartedOnce.Do(func() {
				close(stopStarted)
			})
		},
	)

	// Keep runtime retirement blocked until the test releases this worker.
	rt.AddWorker()

	var releaseWorkerOnce sync.Once
	releaseWorker := func() {
		releaseWorkerOnce.Do(rt.DoneWorker)
	}
	t.Cleanup(releaseWorker)

	server, waitShutdown := serverWithShutdownSignal(t, rt)

	listenEntered := make(chan struct{})
	releaseListen := make(chan struct{})

	var releaseListenOnce sync.Once
	releaseListenFunc := func() {
		releaseListenOnce.Do(func() {
			close(releaseListen)
		})
	}
	t.Cleanup(releaseListenFunc)

	deps := realServerStartDeps()

	deps.listen = func(network, address string) (net.Listener, error) {
		close(listenEntered)

		// Pause listener creation until Shutdown owns the lifecycle.
		<-releaseListen

		return nil, expectedErr
	}

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.start("127.0.0.1:0", deps)
	}()

	select {
	case <-listenEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not reach listener creation")
	}

	if got := serverState(server.state.Load()); got != serverStarting {
		t.Fatalf("server state = %v, want serverStarting", got)
	}

	shutdownResult := make(chan error, 1)

	go func() {
		shutdownResult <- server.Shutdown(5 * time.Second)
	}()

	// Ensure Shutdown has claimed lifecycle ownership before
	// allowing listener creation to fail.
	waitShutdown()

	// Release listener creation using the idempotent release function.
	releaseListenFunc()

	// Start must return the actual listener failure.
	select {
	case err := <-startResult:
		if !errors.Is(err, expectedErr) {
			t.Fatalf("Start error = %v, want %v", err, expectedErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after listener failure")
	}

	// WaitStarted must publish the same failure.
	addr, err := server.WaitStarted()

	if addr != "" {
		t.Fatalf("startup address = %q, want empty", addr)
	}

	if !errors.Is(err, expectedErr) {
		t.Fatalf("WaitStarted error = %v, want %v", err, expectedErr)
	}

	// Shutdown owns cleanup and must have reached runtime retirement.
	select {
	case <-stopStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not begin runtime cleanup")
	}

	// Runtime retirement must remain blocked while the worker is active.
	// Release it so shutdown can finish.
	releaseWorker()

	select {
	case err := <-shutdownResult:
		if err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not finish after runtime cleanup")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after shutdown")
	}

	stopMu.Lock()
	gotStopCalls := stopCalls
	stopMu.Unlock()

	if gotStopCalls != 1 {
		t.Fatalf(
			"runtime stop callback called %d times, want 1",
			gotStopCalls,
		)
	}
	assertTerminalShutdown(t, server)
}

func TestServerStart_UnexpectedServeFailureRacesWithShutdown(t *testing.T) {
	expectedErr := errors.New("injected unexpected Serve failure")

	stopStarted := make(chan struct{})
	var stopStartedOnce sync.Once

	var stopMu sync.Mutex
	stopCalls := 0

	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		func() {
			stopMu.Lock()
			stopCalls++
			stopMu.Unlock()

			stopStartedOnce.Do(func() {
				close(stopStarted)
			})
		},
	)

	// Keep runtime retirement blocked until explicitly released.
	rt.AddWorker()

	var releaseWorkerOnce sync.Once
	releaseWorker := func() {
		releaseWorkerOnce.Do(rt.DoneWorker)
	}
	t.Cleanup(releaseWorker)

	server, waitShutdown := serverWithShutdownSignal(t, rt)

	serveReturned := make(chan struct{})
	releaseServeResult := make(chan struct{})

	var releaseServeOnce sync.Once
	releaseServe := func() {
		releaseServeOnce.Do(func() {
			close(releaseServeResult)
		})
	}
	t.Cleanup(releaseServe)

	deps := realServerStartDeps()

	deps.serve = func(
		srv *http.Server,
		ln net.Listener,
	) error {
		// Run the real HTTP server.
		err := srv.Serve(ln)

		// Signal that the real Serve operation has returned.
		close(serveReturned)

		// Pause before returning its result to Start().
		// This allows Shutdown to own the lifecycle first.
		<-releaseServeResult

		// Inject an unexpected error to exercise the competing
		// lifecycle completion path.
		if errors.Is(err, http.ErrServerClosed) {
			return expectedErr
		}

		return err
	}

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.start("127.0.0.1:0", deps)
	}()

	// Wait for successful startup and listener registration.
	addr, err := server.WaitStarted()
	if err != nil {
		t.Fatalf("server failed to start: %v", err)
	}

	if addr == "" {
		t.Fatal("successful startup returned an empty address")
	}

	if got := serverState(server.state.Load()); got != serverRunning {
		t.Fatalf("server state = %v, want serverRunning", got)
	}

	// Begin shutdown. This goroutine becomes the cleanup owner.
	shutdownResult := make(chan error, 1)

	go func() {
		shutdownResult <- server.Shutdown(5 * time.Second)
	}()

	// Ensure Shutdown has claimed the lifecycle.
	waitShutdown()

	// The real Serve operation should return because Shutdown closes
	// the listener. Our injected function is still holding its result.
	select {
	case <-serveReturned:
		// Expected.
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after Shutdown closed the listener")
	}

	// Shutdown must have started runtime cleanup and must be blocked
	// waiting for the registered worker.
	select {
	case <-stopStarted:
		// Expected.
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not begin runtime cleanup")
	}

	// Now allow Start to observe the injected Serve failure.
	releaseServe()

	select {
	case err := <-startResult:
		if !errors.Is(err, expectedErr) {
			t.Fatalf("Start error = %v, want %v", err, expectedErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after Serve failure")
	}

	// Start must not have completed shutdown itself.
	// The registered worker still prevents runtime retirement from finishing.
	select {
	case err := <-shutdownResult:
		t.Fatalf(
			"Shutdown returned before runtime worker was released: %v",
			err,
		)
	default:
		// Expected.
	}

	if got := serverState(server.state.Load()); got != serverShuttingDown {
		t.Fatalf("server state = %v, want serverShuttingDown", got)
	}

	// Allow the shutdown owner to finish runtime cleanup.
	releaseWorker()

	select {
	case err := <-shutdownResult:
		if err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown did not complete after runtime cleanup")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after shutdown")
	}

	stopMu.Lock()
	gotStopCalls := stopCalls
	stopMu.Unlock()

	if gotStopCalls != 1 {
		t.Fatalf(
			"runtime stop callback called %d times, want 1",
			gotStopCalls,
		)
	}
	assertTerminalShutdown(t, server)
}

func TestServerShutdown_ForcedCloseAfterSecondTimeout(t *testing.T) {
	gracefulCalls := 0
	closeCalls := 0
	forceCancelCalls := 0
	runtimeStopCalls := 0

	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		func() {
			runtimeStopCalls++

			if closeCalls != 1 {
				t.Errorf(
					"runtime retired before forced close: close calls = %d",
					closeCalls,
				)
			}
		},
	)

	server := newRunningServerForShutdownTest(t, rt)

	server.forceCancel = func() {
		forceCancelCalls++

		if gracefulCalls != 1 {
			t.Errorf(
				"forceCancel called after %d graceful attempts, want 1",
				gracefulCalls,
			)
		}

		if closeCalls != 0 {
			t.Error("forceCancel called after forced close")
		}
	}

	deps := serverShutdownDeps{
		gracefulShutdown: func(
			srv *http.Server,
			ctx context.Context,
		) error {
			gracefulCalls++

			if _, ok := ctx.Deadline(); !ok {
				t.Error("graceful shutdown context has no deadline")
			}

			switch gracefulCalls {
			case 1:
				// Simulate expiration of the initial graceful
				// shutdown deadline.
				if forceCancelCalls != 0 {
					t.Error("requests cancelled before first drain")
				}

			case 2:
				// The second drain must happen after active
				// request contexts have been cancelled.
				if forceCancelCalls != 1 {
					t.Errorf(
						"forceCancel calls before second drain = %d, want 1",
						forceCancelCalls,
					)
				}

			default:
				t.Errorf(
					"unexpected graceful shutdown attempt %d",
					gracefulCalls,
				)
			}

			if closeCalls != 0 {
				t.Error("forced close occurred before drain completed")
			}

			if runtimeStopCalls != 0 {
				t.Error("runtime retired before HTTP drain completed")
			}

			return context.DeadlineExceeded
		},

		close: func(srv *http.Server) error {
			closeCalls++

			if gracefulCalls != 2 {
				t.Errorf(
					"forced close after %d graceful attempts, want 2",
					gracefulCalls,
				)
			}

			if forceCancelCalls != 1 {
				t.Errorf(
					"forceCancel calls before forced close = %d, want 1",
					forceCancelCalls,
				)
			}

			if runtimeStopCalls != 0 {
				t.Error("runtime retired before forced close")
			}

			return nil
		},
	}

	err := server.shutdown(time.Second, deps)

	// Both graceful attempts expired. A successful forced close
	// must still preserve the second shutdown deadline failure.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf(
			"Shutdown error = %v, want context.DeadlineExceeded",
			err,
		)
	}

	if gracefulCalls != 2 {
		t.Fatalf("graceful shutdown calls = %d, want 2", gracefulCalls)
	}

	if closeCalls != 1 {
		t.Fatalf("Close calls = %d, want 1", closeCalls)
	}

	if forceCancelCalls != 1 {
		t.Fatalf("forceCancel calls = %d, want 1", forceCancelCalls)
	}

	if runtimeStopCalls != 1 {
		t.Fatalf("runtime retirement calls = %d, want 1", runtimeStopCalls)
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after shutdown")
	}

	if !errors.Is(server.shutdownErr, context.DeadlineExceeded) {
		t.Fatalf(
			"stored shutdown error = %v, want context.DeadlineExceeded",
			server.shutdownErr,
		)
	}

	select {
	case <-server.shutdownDone:
		// Shutdown completion was published.
	default:
		t.Fatal("shutdownDone was not closed")
	}

	// Subsequent callers must receive the same terminal result
	// without repeating shutdown or runtime retirement.
	repeatedErr := server.Shutdown(time.Second)

	if repeatedErr != err {
		t.Fatalf(
			"repeated Shutdown error = %v, want same error %v",
			repeatedErr,
			err,
		)
	}

	if gracefulCalls != 2 ||
		closeCalls != 1 ||
		forceCancelCalls != 1 ||
		runtimeStopCalls != 1 {
		t.Fatalf(
			"shutdown operations repeated: graceful=%d close=%d cancel=%d retirement=%d",
			gracefulCalls,
			closeCalls,
			forceCancelCalls,
			runtimeStopCalls,
		)
	}
}

func TestServerShutdown_ForcedCloseFailure(t *testing.T) {
	firstErr := errors.New("first graceful shutdown failed")
	secondErr := errors.New("second graceful shutdown failed")
	closeErr := errors.New("forced connection close failed")

	gracefulCalls := 0
	closeCalls := 0
	runtimeStopCalls := 0

	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		func() {
			runtimeStopCalls++
		},
	)

	server := newRunningServerForShutdownTest(t, rt)

	server.forceCancel = func() {}

	deps := serverShutdownDeps{
		gracefulShutdown: func(
			srv *http.Server,
			ctx context.Context,
		) error {
			gracefulCalls++

			if gracefulCalls == 1 {
				return firstErr
			}

			return secondErr
		},
		close: func(srv *http.Server) error {
			closeCalls++
			return closeErr
		},
	}

	err := server.shutdown(time.Second, deps)

	if err == nil {
		t.Fatal("expected shutdown error")
	}

	if !errors.Is(err, secondErr) {
		t.Errorf("shutdown error does not contain second graceful error: %v", err)
	}

	if !errors.Is(err, closeErr) {
		t.Errorf("shutdown error does not contain Close error: %v", err)
	}

	if gracefulCalls != 2 {
		t.Errorf("graceful shutdown calls = %d, want 2", gracefulCalls)
	}

	if closeCalls != 1 {
		t.Errorf("Close calls = %d, want 1", closeCalls)
	}

	if runtimeStopCalls != 1 {
		t.Errorf("runtime stop calls = %d, want 1", runtimeStopCalls)
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Errorf("server state = %v, want serverStopped", got)
	}

	select {
	case <-server.shutdownDone:
		// Expected: even a failed shutdown attempt is terminal.
	default:
		t.Error("shutdownDone was not closed")
	}
}

func TestServerShutdown_ConcurrentCallersReceiveSameFailure(t *testing.T) {
	firstErr := errors.New("first graceful shutdown failed")
	secondErr := errors.New("second graceful shutdown failed")

	gracefulEntered := make(chan struct{})
	releaseGraceful := make(chan struct{})

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseGraceful)
		})
	}
	t.Cleanup(release)

	var gracefulCalls int
	var closeCalls int
	var runtimeStopCalls int
	var mu sync.Mutex

	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		func() {
			mu.Lock()
			runtimeStopCalls++
			mu.Unlock()
		},
	)

	server := newRunningServerForShutdownTest(t, rt)
	server.forceCancel = func() {}

	firstDeps := serverShutdownDeps{
		gracefulShutdown: func(
			srv *http.Server,
			ctx context.Context,
		) error {
			mu.Lock()
			gracefulCalls++
			call := gracefulCalls
			mu.Unlock()

			if call == 1 {
				close(gracefulEntered)
				<-releaseGraceful
				return firstErr
			}

			return secondErr
		},
		close: func(srv *http.Server) error {
			mu.Lock()
			closeCalls++
			mu.Unlock()
			return nil
		},
	}

	firstResult := make(chan error, 1)

	go func() {
		firstResult <- server.shutdown(time.Second, firstDeps)
	}()

	select {
	case <-gracefulEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first shutdown did not enter graceful shutdown")
	}

	// The first caller is blocked inside its graceful shutdown attempt.
	// Start a second caller while the first owns the lifecycle.
	secondCallerStarted := make(chan struct{})
	secondResult := make(chan error, 1)

	var secondDepsCalls int

	secondDeps := serverShutdownDeps{
		gracefulShutdown: func(
			srv *http.Server,
			ctx context.Context,
		) error {
			secondDepsCalls++
			return nil
		},
		close: func(srv *http.Server) error {
			secondDepsCalls++
			return nil
		},
	}

	go func() {
		close(secondCallerStarted)
		secondResult <- server.shutdown(time.Second, secondDeps)
	}()

	select {
	case <-secondCallerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("second shutdown caller did not start")
	}

	// Let the first shutdown owner continue.
	release()

	var firstErrResult error
	select {
	case firstErrResult = <-firstResult:
	case <-time.After(5 * time.Second):
		t.Fatal("first shutdown caller did not finish")
	}

	var secondErrResult error
	select {
	case secondErrResult = <-secondResult:
	case <-time.After(5 * time.Second):
		t.Fatal("second shutdown caller did not finish")
	}

	if !errors.Is(firstErrResult, secondErr) {
		t.Fatalf("first caller error = %v, want second graceful error", firstErrResult)
	}

	if !errors.Is(secondErrResult, secondErr) {
		t.Fatalf("second caller error = %v, want same shutdown error", secondErrResult)
	}

	if firstErrResult != secondErrResult {
		t.Fatalf(
			"callers received different error values: first=%v, second=%v",
			firstErrResult,
			secondErrResult,
		)
	}

	mu.Lock()
	gotGracefulCalls := gracefulCalls
	gotCloseCalls := closeCalls
	gotRuntimeStopCalls := runtimeStopCalls
	mu.Unlock()

	if gotGracefulCalls != 2 {
		t.Errorf("graceful shutdown calls = %d, want 2", gotGracefulCalls)
	}

	if gotCloseCalls != 1 {
		t.Errorf("Close calls = %d, want 1", gotCloseCalls)
	}

	if gotRuntimeStopCalls != 1 {
		t.Errorf("runtime stop calls = %d, want 1", gotRuntimeStopCalls)
	}

	if secondDepsCalls != 0 {
		t.Errorf("second caller executed its dependencies %d times, want 0", secondDepsCalls)
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Errorf("server state = %v, want serverStopped", got)
	}
}

func TestServerShutdown_RuntimeStoppedExactlyOnce(t *testing.T) {
	const callerCount = 8

	gracefulEntered := make(chan struct{})
	releaseGraceful := make(chan struct{})

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseGraceful)
		})
	}
	t.Cleanup(release)

	var mu sync.Mutex
	gracefulCalls := 0
	closeCalls := 0
	runtimeStopCalls := 0

	rt := runtime.NewRuntime(
		1,
		"",
		routing.NewRouter(),
		nil,
		false,
		func() {
			mu.Lock()
			runtimeStopCalls++
			mu.Unlock()
		},
	)

	server := newRunningServerForShutdownTest(t, rt)

	deps := serverShutdownDeps{
		gracefulShutdown: func(
			srv *http.Server,
			ctx context.Context,
		) error {
			mu.Lock()
			gracefulCalls++
			mu.Unlock()

			close(gracefulEntered)
			<-releaseGraceful

			return nil
		},
		close: func(srv *http.Server) error {
			mu.Lock()
			closeCalls++
			mu.Unlock()
			return nil
		},
	}

	results := make(chan error, callerCount)

	// Start the first caller and hold it inside graceful shutdown.
	go func() {
		results <- server.shutdown(5*time.Second, deps)
	}()

	select {
	case <-gracefulEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("first shutdown caller did not enter graceful shutdown")
	}

	// Launch the remaining callers while the first owns shutdown.
	callersReady := make(chan struct{}, callerCount-1)

	for range callerCount - 1 {
		go func() {
			callersReady <- struct{}{}
			results <- server.shutdown(5*time.Second, deps)
		}()
	}

	for range callerCount - 1 {
		select {
		case <-callersReady:
		case <-time.After(2 * time.Second):
			t.Fatal("not all concurrent shutdown callers started")
		}
	}

	// Allow the exclusive shutdown owner to finish.
	release()

	for range callerCount {
		select {
		case err := <-results:
			if err != nil {
				t.Errorf("concurrent Shutdown returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("not all Shutdown callers completed")
		}
	}

	mu.Lock()
	gotGracefulCalls := gracefulCalls
	gotCloseCalls := closeCalls
	gotRuntimeStopCalls := runtimeStopCalls
	mu.Unlock()

	if gotGracefulCalls != 1 {
		t.Errorf("graceful shutdown calls = %d, want 1", gotGracefulCalls)
	}

	if gotCloseCalls != 0 {
		t.Errorf("Close calls = %d, want 0", gotCloseCalls)
	}

	if gotRuntimeStopCalls != 1 {
		t.Errorf("runtime stop calls = %d, want 1", gotRuntimeStopCalls)
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Errorf("server state = %v, want serverStopped", got)
	}

	select {
	case <-server.shutdownDone:
		// Expected.
	default:
		t.Error("shutdownDone was not closed")
	}
}

func TestServerShutdown_ForcedCloseClosesActiveConnection(t *testing.T) {
	backendStarted := make(chan struct{})
	backendContextCanceled := make(chan struct{})
	releaseBackend := make(chan struct{})

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseBackend)
		})
	}
	t.Cleanup(release)

	backend := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		close(backendStarted)

		select {
		case <-r.Context().Done():
			close(backendContextCanceled)
		case <-releaseBackend:
			return
		}
	}))
	defer backend.Close()

	rt := buildRuntime(t, 1, []string{backend.URL})
	server := mustNewServer(t, rt, testLogger)

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.Start("127.0.0.1:0")
	}()

	addr, err := server.WaitStarted()
	if err != nil {
		t.Fatalf("server failed to start: %v", err)
	}

	if addr == "" {
		t.Fatal("server started with an empty address")
	}

	// Disable explicit context cancellation so this test isolates
	// the effect of http.Server.Close() on active request connections.
	server.runtimeMu.Lock()
	server.forceCancel = func() {}
	server.runtimeMu.Unlock()

	requestResult := make(chan error, 1)

	go func() {
		resp, err := http.Get("http://" + addr + "/api")
		if err != nil {
			requestResult <- err
			return
		}

		defer resp.Body.Close()

		_, err = io.ReadAll(resp.Body)
		requestResult <- err
	}()

	// Ensure the request has reached the upstream and is active.
	select {
	case <-backendStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach the backend")
	}

	secondErr := errors.New("injected second graceful shutdown failure")

	gracefulCalls := 0
	closeCalled := make(chan struct{})

	deps := serverShutdownDeps{
		gracefulShutdown: func(
			srv *http.Server,
			ctx context.Context,
		) error {
			gracefulCalls++
			return secondErr
		},
		close: func(srv *http.Server) error {
			close(closeCalled)
			return srv.Close()
		},
	}

	shutdownResult := make(chan error, 1)

	go func() {
		shutdownResult <- server.shutdown(time.Second, deps)
	}()

	// Wait until the real http.Server.Close() is invoked.
	select {
	case <-closeCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("forced HTTP server close was not invoked")
	}

	// Closing the active HTTP connection must cancel the request
	// context, which must propagate to the upstream request.
	select {
	case <-backendContextCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream request context was not cancelled by server Close")
	}

	// The proxy request must also terminate.
	select {
	case <-requestResult:
		// Expected. The client connection was forcibly closed.
	case <-time.After(3 * time.Second):
		t.Fatal("proxy request did not terminate after forced connection close")
	}

	// Shutdown returns the second graceful-shutdown error, even though
	// the forced Close succeeded.
	select {
	case err := <-shutdownResult:
		if !errors.Is(err, secondErr) {
			t.Fatalf("Shutdown error = %v, want %v", err, secondErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not complete")
	}

	if gracefulCalls != 2 {
		t.Fatalf("graceful shutdown calls = %d, want 2", gracefulCalls)
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after shutdown")
	}

	// Start must interpret the HTTP server's normal closure as
	// an intentional shutdown, not as a fatal startup/serve error.
	select {
	case err := <-startResult:
		if err != nil {
			t.Fatalf("Start returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after forced server close")
	}
}

func TestServerReload_RequestsUseCorrectRuntimeDuringReload(t *testing.T) {
	requestAStarted := make(chan struct{})
	releaseA := make(chan struct{})

	var releaseOnce sync.Once
	releaseRequestA := func() {
		releaseOnce.Do(func() {
			close(releaseA)
		})
	}
	t.Cleanup(releaseRequestA)

	backendA := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		close(requestAStarted)
		<-releaseA

		_, _ = w.Write([]byte("runtime-A"))
	}))
	defer backendA.Close()

	backendB := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		_, _ = w.Write([]byte("runtime-B"))
	}))
	defer backendB.Close()

	rt1 := buildRuntime(t, 1, []string{backendA.URL})
	rt2 := buildRuntime(t, 2, []string{backendB.URL})

	server := mustNewServer(t, rt1, testLogger)

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.Start("127.0.0.1:0")
	}()

	addr, err := server.WaitStarted()
	if err != nil {
		t.Fatalf("server failed to start: %v", err)
	}

	t.Cleanup(func() {
		releaseRequestA()
		_ = server.Shutdown(5 * time.Second)
	})

	type response struct {
		status int
		body   string
		err    error
	}

	firstRequestResult := make(chan response, 1)

	// This request must acquire Runtime 1 and remain active there.
	go func() {
		resp, err := http.Get("http://" + addr + "/api")
		if err != nil {
			firstRequestResult <- response{err: err}
			return
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)

		firstRequestResult <- response{
			status: resp.StatusCode,
			body:   string(body),
			err:    err,
		}
	}()

	// Ensure the first request has reached Backend A.
	select {
	case <-requestAStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not reach Backend A")
	}

	reloadResult := make(chan error, 1)

	go func() {
		reloadResult <- server.Reload(rt2)
	}()

	// Wait until Runtime 2 has actually been installed.
	deadline := time.Now().Add(3 * time.Second)

	for {
		current := activeRuntimeForTest(server)

		if current != nil && current.Generation == rt2.Generation {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("Runtime 2 was not installed")
		}

		time.Sleep(time.Millisecond)
	}

	// Runtime 1 still has an active request. Reload must therefore
	// still be waiting inside Runtime 1's Stop().
	select {
	case err := <-reloadResult:
		t.Fatalf(
			"Reload returned while Runtime 1 still had an active request: %v",
			err,
		)
	default:
		// Expected.
	}

	// New requests must use Runtime 2 even while Reload is waiting
	// for requests using Runtime 1.
	resp, err := http.Get("http://" + addr + "/api")
	if err != nil {
		t.Fatalf("request through Runtime 2 failed: %v", err)
	}

	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()

	if readErr != nil {
		t.Fatalf("failed to read Runtime 2 response: %v", readErr)
	}

	if closeErr != nil {
		t.Fatalf("failed to close Runtime 2 response: %v", closeErr)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Runtime 2 status = %d, want 200", resp.StatusCode)
	}

	if string(body) != "runtime-B" {
		t.Fatalf("Runtime 2 response = %q, want %q", body, "runtime-B")
	}

	// Release the original request. It must still complete through
	// Backend A, despite Runtime 2 now being active.
	releaseRequestA()

	select {
	case result := <-firstRequestResult:
		if result.err != nil {
			t.Fatalf("request using Runtime 1 failed: %v", result.err)
		}

		if result.status != http.StatusOK {
			t.Fatalf("Runtime 1 status = %d, want 200", result.status)
		}

		if result.body != "runtime-A" {
			t.Fatalf(
				"Runtime 1 response = %q, want %q",
				result.body,
				"runtime-A",
			)
		}

	case <-time.After(3 * time.Second):
		t.Fatal("request using Runtime 1 did not complete")
	}

	select {
	case err := <-reloadResult:
		if err != nil {
			t.Fatalf("Reload failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Reload did not complete after Runtime 1 request finished")
	}

	if err := server.Shutdown(5 * time.Second); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	select {
	case err := <-startResult:
		if err != nil {
			t.Fatalf("Start returned an unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after shutdown")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}
}

func TestServerReload_RacesWithShutdownRetiresBothRuntimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt1, oldStopStarted, releaseOld := buildRuntimeBlockedOnRetirement(t, 1)

		rt2, newStopStarted, releaseNew := buildRuntimeBlockedOnRetirement(t, 2)

		server := mustNewServer(t, rt1, testLogger)
		markServerRunningForTest(server)

		defer releaseOld()
		defer releaseNew()

		reloadResult := make(chan error, 1)

		go func() {
			reloadResult <- server.Reload(rt2)
		}()

		synctest.Wait()

		select {
		case <-oldStopStarted:
			// Runtime 1 retirement has started.
		default:
			t.Fatal("Reload did not begin retiring Runtime 1")
		}

		if got := activeRuntimeForTest(server); got != rt2 {
			t.Fatal("Runtime 2 was not published")
		}

		select {
		case err := <-reloadResult:
			t.Fatalf(
				"Reload returned before Runtime 1 retirement: %v",
				err,
			)
		default:
		}

		shutdownResult := make(chan error, 1)

		go func() {
			shutdownResult <- server.Shutdown(5 * time.Second)
		}()

		synctest.Wait()

		select {
		case <-newStopStarted:
			// Runtime 2 retirement has started.
		default:
			t.Fatal("Shutdown did not begin retiring Runtime 2")
		}

		// Release the active runtime FIRST.
		//
		// Shutdown must still wait for Runtime 1, whose retirement
		// is being performed by the concurrent Reload.
		releaseNew()

		synctest.Wait()

		select {
		case err := <-shutdownResult:
			t.Fatalf(
				"Shutdown returned while Runtime 1 was still retiring: %v",
				err,
			)
		default:
		}

		select {
		case err := <-reloadResult:
			t.Fatalf(
				"Reload returned before Runtime 1 was released: %v",
				err,
			)
		default:
		}

		if got := serverState(server.state.Load()); got != serverShuttingDown {
			t.Fatalf(
				"server state = %v, want serverShuttingDown",
				got,
			)
		}

		// All outstanding runtime retirements may now finish.
		releaseOld()

		synctest.Wait()

		select {
		case err := <-reloadResult:
			if err != nil {
				t.Fatalf("Reload failed: %v", err)
			}
		default:
			t.Fatal("Reload did not complete")
		}

		select {
		case err := <-shutdownResult:
			if err != nil {
				t.Fatalf("Shutdown failed: %v", err)
			}
		default:
			t.Fatal("Shutdown did not complete")
		}

		if got := serverState(server.state.Load()); got != serverStopped {
			t.Fatalf("server state = %v, want serverStopped", got)
		}

		if server.ready.Load() {
			t.Fatal("server remained ready after shutdown")
		}

		if got := activeRuntimeForTest(server); got != rt2 {
			t.Fatal("active runtime pointer changed during shutdown")
		}
	})
}

func TestServerReload_ConcurrentRequestsAndReloads(t *testing.T) {
	const (
		requestWorkers    = 12
		requestsPerWorker = 20
		reloaderCount     = 3
		reloadsPerWorker  = 8
	)

	const expectedRequests = requestWorkers * requestsPerWorker

	backendValues := []string{
		"backend-A",
		"backend-B",
		"backend-C",
	}

	var backendURLs []string

	for _, value := range backendValues {
		backend := httptest.NewServer(http.HandlerFunc(func(
			w http.ResponseWriter,
			r *http.Request,
		) {
			time.Sleep(2 * time.Millisecond)
			_, _ = io.WriteString(w, value)
		}))

		backendURLs = append(backendURLs, backend.URL)

		t.Cleanup(backend.Close)
	}

	// Track the state of every connection accepted by the proxy server.
	var connStateMu sync.Mutex
	connStates := make(map[string]http.ConnState)
	closedConnections := 0

	connStateChanged := make(chan struct{}, 1)

	startDeps := realServerStartDeps()

	startDeps.connState = func(conn net.Conn, state http.ConnState) {
		key := conn.RemoteAddr().String()

		connStateMu.Lock()

		switch state {
		case http.StateClosed:
			delete(connStates, key)
			closedConnections++

		case http.StateHijacked:
			delete(connStates, key)

		default:
			connStates[key] = state
		}

		connStateMu.Unlock()

		select {
		case connStateChanged <- struct{}{}:
		default:
		}
	}

	initialRuntime := buildRuntime(t, 1, []string{backendURLs[0]})
	server := mustNewServer(t, initialRuntime, testLogger)

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.start("127.0.0.1:0", startDeps)
	}()

	addr, err := server.WaitStarted()
	if err != nil {
		t.Fatalf("server failed to start: %v", err)
	}

	if addr == "" {
		t.Fatal("server started with an empty address")
	}

	t.Cleanup(func() {
		_ = server.Shutdown(5 * time.Second)
	})

	// DisableKeepAlives ensures each request uses a connection that
	// is closed after its response, rather than leaving idle connections.
	transport := &http.Transport{
		DisableKeepAlives: true,
	}

	client := &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
	}

	t.Cleanup(func() {
		client.CloseIdleConnections()
	})

	// Prepare distinct runtimes for every reload operation.
	reloadJobs := make([][]*runtime.Runtime, reloaderCount)

	var generation uint64 = 2

	for reloader := range reloaderCount {
		for i := range reloadsPerWorker {
			backendIndex := (reloader*reloadsPerWorker + i) % len(backendURLs)

			rt := buildRuntime(
				t,
				generation,
				[]string{backendURLs[backendIndex]},
			)

			reloadJobs[reloader] = append(reloadJobs[reloader], rt)
			generation++
		}
	}

	startGate := make(chan struct{})

	failures := make(chan error,
		expectedRequests+reloaderCount,
	)

	var requestWG sync.WaitGroup

	for worker := range requestWorkers {
		requestWG.Add(1)

		go func(worker int) {
			defer requestWG.Done()

			<-startGate

			for request := range requestsPerWorker {
				resp, err := client.Get("http://" + addr + "/api")
				if err != nil {
					failures <- fmt.Errorf(
						"worker %d request %d: HTTP request failed: %w",
						worker,
						request,
						err,
					)
					continue
				}

				body, readErr := io.ReadAll(resp.Body)
				closeErr := resp.Body.Close()

				if readErr != nil {
					failures <- fmt.Errorf(
						"worker %d request %d: failed to read response: %w",
						worker,
						request,
						readErr,
					)
					continue
				}

				if closeErr != nil {
					failures <- fmt.Errorf(
						"worker %d request %d: failed to close response: %w",
						worker,
						request,
						closeErr,
					)
					continue
				}

				if resp.StatusCode != http.StatusOK {
					failures <- fmt.Errorf(
						"worker %d request %d: status = %d, want 200",
						worker,
						request,
						resp.StatusCode,
					)
					continue
				}

				validResponse := false

				for _, expected := range backendValues {
					if string(body) == expected {
						validResponse = true
						break
					}
				}

				if !validResponse {
					failures <- fmt.Errorf(
						"worker %d request %d: unexpected response %q",
						worker,
						request,
						string(body),
					)
				}
			}
		}(worker)
	}

	reloadResults := make(chan error, reloaderCount)

	for reloader := range reloaderCount {
		go func(reloader int) {
			<-startGate

			for _, rt := range reloadJobs[reloader] {
				if err := server.Reload(rt); err != nil {
					reloadResults <- fmt.Errorf(
						"reloader %d failed to install generation %d: %w",
						reloader,
						rt.Generation,
						err,
					)
					return
				}
			}

			reloadResults <- nil
		}(reloader)
	}

	// Release all request and reload workers simultaneously.
	close(startGate)

	for range reloaderCount {
		select {
		case err := <-reloadResults:
			if err != nil {
				failures <- err
			}
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for concurrent reloads")
		}
	}

	requestsDone := make(chan struct{})

	go func() {
		requestWG.Wait()
		close(requestsDone)
	}()

	select {
	case <-requestsDone:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for concurrent requests")
	}

	close(failures)

	var failureCount int

	for err := range failures {
		failureCount++
		t.Error(err)
	}

	if failureCount > 0 {
		t.Fatalf("observed %d failures during concurrent requests and reloads", failureCount)
	}

	// Ensure all 240 server-side connections have actually closed.
	// Client-side response completion alone is insufficient.
	connectionDeadline := time.NewTimer(5 * time.Second)
	defer connectionDeadline.Stop()

	for {
		connStateMu.Lock()

		closed := closedConnections
		remaining := len(connStates)

		currentStates := make(map[string]http.ConnState, remaining)
		for key, state := range connStates {
			currentStates[key] = state
		}

		connStateMu.Unlock()

		if closed == expectedRequests && remaining == 0 {
			break
		}

		select {
		case <-connStateChanged:
			// A server-side connection changed state. Check again.

		case <-connectionDeadline.C:
			t.Fatalf(
				"server connections did not become quiescent: closed=%d/%d, remaining=%d, states=%v",
				closed,
				expectedRequests,
				remaining,
				currentStates,
			)
		}
	}

	t.Logf(
		"all %d server-side connections reached StateClosed",
		expectedRequests,
	)

	// The active runtime must remain valid after all reloads.
	activeRuntime := activeRuntimeForTest(server)

	if activeRuntime == nil {
		t.Fatal("active runtime is nil after concurrent reloads")
	}

	if activeRuntime.Generation == 0 {
		t.Fatal("active runtime has an invalid generation")
	}

	// Measure the real graceful shutdown operation.
	gracefulCalls := 0

	shutdownDeps := serverShutdownDeps{
		gracefulShutdown: func(
			srv *http.Server,
			ctx context.Context,
		) error {
			gracefulCalls++

			started := time.Now()
			err := srv.Shutdown(ctx)

			t.Logf(
				"graceful shutdown attempt %d: duration=%v error=%v",
				gracefulCalls,
				time.Since(started),
				err,
			)

			return err
		},

		close: func(srv *http.Server) error {
			t.Fatal("forced Close should not be necessary after all connections closed")
			return nil
		},
	}

	shutdownStarted := time.Now()

	if err := server.shutdown(5*time.Second, shutdownDeps); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	t.Logf("total graceful shutdown duration: %v", time.Since(shutdownStarted))

	if gracefulCalls != 1 {
		t.Fatalf("graceful shutdown calls = %d, want exactly 1", gracefulCalls)
	}

	select {
	case err := <-startResult:
		if err != nil {
			t.Fatalf("Start returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after shutdown")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after shutdown")
	}
}

func TestServerReload_RequestWaitingForRuntimeLockUsesNewRuntime(t *testing.T) {
	backendA := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		_, _ = io.WriteString(w, "runtime-A")
	}))
	defer backendA.Close()

	backendB := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		_, _ = io.WriteString(w, "runtime-B")
	}))
	defer backendB.Close()

	// Runtime 1 has a worker that keeps Stop() blocked.
	// This lets us observe the period after the runtime swap
	// but before the old runtime has finished retiring.
	backendAInstance, err := upstream.NewBackend(backendA.URL, false)
	if err != nil {
		t.Fatalf("failed to create Backend A: %v", err)
	}

	routerA := routing.NewRouter()
	routerA.AddRoute(
		"/api",
		service.NewService([]*upstream.Backend{backendAInstance}),
	)

	oldStopStarted := make(chan struct{})
	var stopStartedOnce sync.Once

	rt1 := runtime.NewRuntime(
		1,
		"",
		routerA,
		nil,
		false,
		func() {
			stopStartedOnce.Do(func() {
				close(oldStopStarted)
			})
		},
	)

	rt1.AddWorker()

	var releaseOldOnce sync.Once
	releaseOld := func() {
		releaseOldOnce.Do(rt1.DoneWorker)
	}
	t.Cleanup(releaseOld)

	rt2 := buildRuntime(t, 2, []string{backendB.URL})

	server := mustNewServer(t, rt1, testLogger)

	// Observe when the HTTP server accepts the request connection.
	requestAccepted := make(chan struct{}, 1)

	startDeps := realServerStartDeps()
	startDeps.connState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateActive {
			select {
			case requestAccepted <- struct{}{}:
			default:
			}
		}
	}

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.start("127.0.0.1:0", startDeps)
	}()

	addr, err := server.WaitStarted()
	if err != nil {
		t.Fatalf("server failed to start: %v", err)
	}

	if addr == "" {
		t.Fatal("server started with an empty address")
	}

	// Register cleanup before acquiring runtimeMu.
	// The lock-release cleanup below will therefore run first.
	t.Cleanup(func() {
		if got := serverState(server.state.Load()); got != serverStopped {
			_ = server.Shutdown(5 * time.Second)
		}
	})

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}
	defer client.CloseIdleConnections()

	// Hold a read lock so that the Reload writer cannot proceed.
	server.runtimeMu.RLock()

	lockHeld := true

	t.Cleanup(func() {
		if lockHeld {
			server.runtimeMu.RUnlock()
		}
	})

	// Start Reload. It will wait for our read lock to be released.
	reloadResult := make(chan error, 1)
	reloadStarted := make(chan struct{})

	go func() {
		close(reloadStarted)
		reloadResult <- server.Reload(rt2)
	}()

	select {
	case <-reloadStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Reload goroutine did not start")
	}

	// Detect that Reload is actually waiting for the write lock.
	//
	// TryRLock succeeds while only readers hold the lock.
	// Once a writer is waiting, TryRLock fails.
	writerWaiting := false
	deadline := time.Now().Add(2 * time.Second)

	for time.Now().Before(deadline) {
		if !server.runtimeMu.TryRLock() {
			writerWaiting = true
			break
		}

		server.runtimeMu.RUnlock()
		time.Sleep(100 * time.Microsecond)
	}

	if !writerWaiting {
		t.Fatal("Reload did not queue for the runtime write lock")
	}

	// Send a request while Reload is waiting for the write lock.
	//
	// The HTTP server will accept the connection, but the request
	// handler cannot acquire runtimeMu.RLock() while the writer
	// is waiting.
	type response struct {
		status int
		body   string
		err    error
	}

	requestResult := make(chan response, 1)

	go func() {
		resp, err := client.Get("http://" + addr + "/api")
		if err != nil {
			requestResult <- response{err: err}
			return
		}

		body, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()

		if readErr != nil {
			requestResult <- response{err: readErr}
			return
		}

		if closeErr != nil {
			requestResult <- response{err: closeErr}
			return
		}

		requestResult <- response{
			status: resp.StatusCode,
			body:   string(body),
		}
	}()

	// Wait until the server has accepted the request connection.
	select {
	case <-requestAccepted:
		// The request is active. Its handler must acquire runtimeMu
		// before it can load and acquire a runtime.
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP server did not accept the request")
	}

	// Release our read lock. Reload is already waiting as a writer,
	// so it must acquire the lock before the request's new reader.
	server.runtimeMu.RUnlock()
	lockHeld = false

	// Wait until Reload has installed Runtime 2 and started retiring
	// Runtime 1.
	select {
	case <-oldStopStarted:
		// Expected.
	case <-time.After(3 * time.Second):
		t.Fatal("Reload did not begin retiring Runtime 1")
	}

	// Runtime 2 must now be active.
	if got := activeRuntimeForTest(server); got != rt2 {
		t.Fatal("Runtime 2 was not installed")
	}

	// The request must use Runtime 2, not the retired Runtime 1.
	select {
	case got := <-requestResult:
		if got.err != nil {
			t.Fatalf("request failed: %v", got.err)
		}

		if got.status != http.StatusOK {
			t.Fatalf("request status = %d, want 200", got.status)
		}

		if got.body != "runtime-B" {
			t.Fatalf(
				"request body = %q, want %q",
				got.body,
				"runtime-B",
			)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("request did not complete after runtime replacement")
	}

	// Reload must still be blocked because Runtime 1 has an
	// outstanding worker.
	select {
	case err := <-reloadResult:
		t.Fatalf(
			"Reload returned before Runtime 1 stopped: %v",
			err,
		)
	default:
		// Expected.
	}

	// Release the old runtime worker.
	releaseOld()

	select {
	case err := <-reloadResult:
		if err != nil {
			t.Fatalf("Reload failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Reload did not complete after Runtime 1 was released")
	}

	// The new runtime must remain active.
	if got := activeRuntimeForTest(server); got != rt2 {
		t.Fatal("Runtime 2 was unexpectedly replaced")
	}

	if err := server.Shutdown(5 * time.Second); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	select {
	case err := <-startResult:
		if err != nil {
			t.Fatalf("Start returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after shutdown")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}
}

func TestServerShutdown_RequestWaitingForRuntimeLockIsDrained(t *testing.T) {
	requestStarted := make(chan struct{})
	releaseBackend := make(chan struct{})

	var requestStartedOnce sync.Once
	var releaseBackendOnce sync.Once

	releaseRequest := func() {
		releaseBackendOnce.Do(func() {
			close(releaseBackend)
		})
	}

	backend := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		requestStartedOnce.Do(func() {
			close(requestStarted)
		})

		select {
		case <-releaseBackend:
			_, _ = io.WriteString(w, "completed")
		case <-r.Context().Done():
			return
		}
	}))

	// Cleanup executes in LIFO order. Release blocked backend
	// requests before attempting to close the backend server.
	t.Cleanup(backend.Close)
	t.Cleanup(releaseRequest)

	rt := buildRuntime(t, 1, []string{backend.URL})
	server := mustNewServer(t, rt, testLogger)

	// Ensure the proxy server is shut down even if an assertion
	// fails before the normal shutdown sequence completes.
	t.Cleanup(func() {
		releaseRequest()
		_ = server.Shutdown(5 * time.Second)
	})

	// StateActive can fire before net/http decides whether to dispatch
	// the request. Signal from inside the handler, past that decision.
	handlerEntered := make(chan struct{})
	drainStarted := make(chan struct{})
	signalEntry := sync.OnceFunc(func() { close(handlerEntered) })

	startDeps := realServerStartDeps()
	serve := startDeps.serve
	startDeps.serve = func(srv *http.Server, ln net.Listener) error {
		next := srv.Handler
		srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api" {
				signalEntry()
			}
			next.ServeHTTP(w, r)
		})

		// Torus can call http.Server.Shutdown again after a timeout.
		srv.RegisterOnShutdown(sync.OnceFunc(func() { close(drainStarted) }))
		return serve(srv, ln)
	}

	startResult := make(chan error, 1)

	go func() {
		startResult <- server.start("127.0.0.1:0", startDeps)
	}()

	// Bound the startup wait so a startup regression cannot
	// indefinitely block the test's normal execution.
	select {
	case <-server.startDone:
	case <-time.After(3 * time.Second):
		t.Fatal("server startup did not complete")
	}

	addr, err := server.WaitStarted()
	if err != nil {
		t.Fatalf("server failed to start: %v", err)
	}

	if addr == "" {
		t.Fatal("server started with an empty address")
	}

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}
	t.Cleanup(client.CloseIdleConnections)

	// Hold a read lock to prevent Shutdown from acquiring
	// the lifecycle write lock.
	server.runtimeMu.RLock()

	lockHeld := true

	// Registered after server shutdown cleanup, so this executes
	// first if the test fails while holding runtimeMu.
	t.Cleanup(func() {
		if lockHeld {
			server.runtimeMu.RUnlock()
		}
	})

	// Start Shutdown. It must wait for our read lock.
	shutdownResult := make(chan error, 1)

	go func() {
		shutdownResult <- server.Shutdown(5 * time.Second)
	}()

	// Wait until Shutdown is queued as a writer.
	//
	// Because this test holds a read lock, TryRLock failing means
	// a writer is pending. Once a writer is pending, new readers
	// cannot acquire the RWMutex ahead of it.
	writerWaiting := false
	deadline := time.Now().Add(2 * time.Second)

	for time.Now().Before(deadline) {
		if !server.runtimeMu.TryRLock() {
			writerWaiting = true
			break
		}

		server.runtimeMu.RUnlock()
		time.Sleep(100 * time.Microsecond)
	}

	if !writerWaiting {
		t.Fatal("Shutdown did not queue for runtimeMu write lock")
	}

	// Start a request while Shutdown is waiting for the write lock.
	type requestOutcome struct {
		status int
		body   string
		err    error
	}

	requestResult := make(chan requestOutcome, 1)

	go func() {
		resp, err := client.Get("http://" + addr + "/api")
		if err != nil {
			requestResult <- requestOutcome{err: err}
			return
		}

		body, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()

		if readErr != nil {
			requestResult <- requestOutcome{err: readErr}
			return
		}

		if closeErr != nil {
			requestResult <- requestOutcome{err: closeErr}
			return
		}

		requestResult <- requestOutcome{
			status: resp.StatusCode,
			body:   string(body),
		}
	}()

	// Shutdown is queued as a writer. The dispatched handler cannot
	// acquire its runtime read lock ahead of that writer.
	select {
	case <-handlerEntered:
	case result := <-requestResult:
		t.Fatalf("request ended before dispatch: %+v", result)
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP server did not dispatch /api")
	}

	server.runtimeMu.RUnlock()
	lockHeld = false

	// The backend and the HTTP shutdown callback can run in either
	// order. Keep the backend blocked until both have been observed.
	waitFor := func(event <-chan struct{}, name string) {
		t.Helper()
		select {
		case <-event:
		case result := <-requestResult:
			t.Fatalf("request ended while waiting for %s: %+v", name, result)
		case err := <-shutdownResult:
			t.Fatalf("Shutdown returned while waiting for %s: %v", name, err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s", name)
		}
	}
	waitFor(drainStarted, "HTTP shutdown to start")
	waitFor(requestStarted, "the request to reach the backend")

	if got := serverState(server.state.Load()); got != serverShuttingDown {
		t.Fatalf("server state = %v during drain, want serverShuttingDown", got)
	}
	if server.ready.Load() {
		t.Fatal("server remained ready during drain")
	}

	// Shutdown must not complete while the backend request
	// remains blocked.
	select {
	case err := <-shutdownResult:
		t.Fatalf(
			"Shutdown returned while the request was still blocked: %v",
			err,
		)
	default:
	}

	// Allow the backend request to finish.
	releaseRequest()

	select {
	case result := <-requestResult:
		if result.err != nil {
			t.Fatalf("request failed: %v", result.err)
		}

		if result.status != http.StatusOK {
			t.Fatalf(
				"request status = %d, want %d",
				result.status,
				http.StatusOK,
			)
		}

		if result.body != "completed" {
			t.Fatalf(
				"request body = %q, want %q",
				result.body,
				"completed",
			)
		}

	case <-time.After(3 * time.Second):
		t.Fatal("request did not finish after backend was released")
	}

	// Shutdown can now retire the runtime and finish.
	select {
	case err := <-shutdownResult:
		if err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}

	case <-time.After(3 * time.Second):
		t.Fatal("Shutdown did not complete after request finished")
	}

	// Verify that the serving goroutine also terminates.
	select {
	case err := <-startResult:
		if err != nil {
			t.Fatalf("Start returned unexpected error: %v", err)
		}

	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after shutdown")
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	if server.ready.Load() {
		t.Fatal("server remained ready after shutdown")
	}
}

func TestServerHandler_AfterShutdownRejectsRequests(t *testing.T) {
	var backendRequests atomic.Int64

	backend := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			backendRequests.Add(1)
			_, _ = io.WriteString(w, "backend response")
		},
	))
	defer backend.Close()

	rt := buildRuntime(t, 1, []string{backend.URL})
	server := mustNewServer(t, rt, testLogger)

	handler := server.Handler()

	// Direct handler usage must remain supported before Start.
	beforeReq := httptest.NewRequest(
		http.MethodGet,
		"/api",
		nil,
	)
	beforeRec := httptest.NewRecorder()

	handler.ServeHTTP(beforeRec, beforeReq)

	if beforeRec.Code != http.StatusOK {
		t.Fatalf(
			"request before shutdown returned %d, want %d",
			beforeRec.Code,
			http.StatusOK,
		)
	}

	if got := backendRequests.Load(); got != 1 {
		t.Fatalf("backend requests = %d, want 1", got)
	}

	// Retire the runtime without starting a network listener.
	if err := server.Shutdown(5 * time.Second); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	// Even a previously obtained handler must reject new requests.
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(
			http.MethodGet,
			"/api",
			nil,
		)
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf(
				"request %d after shutdown returned %d, want %d",
				i,
				rec.Code,
				http.StatusServiceUnavailable,
			)
		}
	}

	if got := backendRequests.Load(); got != 1 {
		t.Fatalf(
			"retired runtime forwarded requests: backend requests = %d, want 1",
			got,
		)
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}
}

func TestServerShutdown_ClosesAdmissionBeforeRuntimeStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, stopStarted, releaseWorker := buildRuntimeBlockedOnRetirement(t, 1)

		server := mustNewServer(t, rt, testLogger)

		defer releaseWorker()

		shutdownResult := make(chan error, 1)

		go func() {
			shutdownResult <- server.Shutdown(5 * time.Second)
		}()

		synctest.Wait()

		select {
		case <-stopStarted:
			// Runtime retirement has started.
		default:
			t.Fatal("runtime retirement did not begin")
		}

		server.runtimeMu.RLock()
		admissionClosed := server.admissionClosed
		server.runtimeMu.RUnlock()

		if !admissionClosed {
			t.Fatal("request admission remained open during runtime retirement")
		}

		select {
		case err := <-shutdownResult:
			t.Fatalf(
				"Shutdown returned before worker completion: %v",
				err,
			)
		default:
		}

		req := httptest.NewRequest(
			http.MethodGet,
			"/api",
			nil,
		)
		rec := httptest.NewRecorder()

		server.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf(
				"request during runtime retirement returned %d, want %d",
				rec.Code,
				http.StatusServiceUnavailable,
			)
		}

		releaseWorker()

		synctest.Wait()

		select {
		case err := <-shutdownResult:
			if err != nil {
				t.Fatalf("Shutdown failed: %v", err)
			}
		default:
			t.Fatal("Shutdown did not complete after worker release")
		}

		if got := serverState(server.state.Load()); got != serverStopped {
			t.Fatalf("server state = %v, want serverStopped", got)
		}
	})
}

func TestServerShutdown_WaitsForMultipleRetiringRuntimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt1, stop1, release1 := buildRuntimeBlockedOnRetirement(t, 1)

		rt2, stop2, release2 := buildRuntimeBlockedOnRetirement(t, 2)

		rt3, stop3, release3 := buildRuntimeBlockedOnRetirement(t, 3)

		defer release1()
		defer release2()
		defer release3()

		server := mustNewServer(t, rt1, testLogger)
		markServerRunningForTest(server)

		reload1Result := make(chan error, 1)
		reload2Result := make(chan error, 1)
		shutdownResult := make(chan error, 1)

		// Publish Runtime 2 and block retirement of Runtime 1.
		go func() {
			reload1Result <- server.Reload(rt2)
		}()

		synctest.Wait()

		select {
		case <-stop1:
		default:
			t.Fatal("Runtime 1 retirement did not begin")
		}

		if got := activeRuntimeForTest(server); got != rt2 {
			t.Fatal("Runtime 2 was not published")
		}

		// Publish Runtime 3 while Runtime 1 is still retiring.
		go func() {
			reload2Result <- server.Reload(rt3)
		}()

		synctest.Wait()

		select {
		case <-stop2:
		default:
			t.Fatal("Runtime 2 retirement did not begin")
		}

		if got := activeRuntimeForTest(server); got != rt3 {
			t.Fatal("Runtime 3 was not published")
		}

		// Shutdown must retire Runtime 3 and join both previous
		// retirement operations.
		go func() {
			shutdownResult <- server.Shutdown(5 * time.Second)
		}()

		synctest.Wait()

		select {
		case <-stop3:
		default:
			t.Fatal("Runtime 3 retirement did not begin")
		}

		assertShutdownBlocked := func(stage string) {
			t.Helper()

			select {
			case err := <-shutdownResult:
				t.Fatalf(
					"Shutdown returned prematurely at %s: %v",
					stage,
					err,
				)
			default:
			}

			if got := serverState(server.state.Load()); got != serverShuttingDown {
				t.Fatalf(
					"server state at %s = %v, want serverShuttingDown",
					stage,
					got,
				)
			}
		}

		assertShutdownBlocked("all runtimes blocked")

		// Retire the active runtime first.
		release3()
		synctest.Wait()

		assertShutdownBlocked("Runtime 3 retired")

		// Retire Runtime 2, leaving Runtime 1 outstanding.
		release2()
		synctest.Wait()

		select {
		case err := <-reload2Result:
			if err != nil {
				t.Fatalf("second Reload failed: %v", err)
			}
		default:
			t.Fatal("second Reload did not complete")
		}

		assertShutdownBlocked("Runtimes 2 and 3 retired")

		select {
		case err := <-reload1Result:
			t.Fatalf(
				"first Reload returned before Runtime 1 retirement: %v",
				err,
			)
		default:
		}

		// Complete the final outstanding retirement.
		release1()
		synctest.Wait()

		select {
		case err := <-reload1Result:
			if err != nil {
				t.Fatalf("first Reload failed: %v", err)
			}
		default:
			t.Fatal("first Reload did not complete")
		}

		select {
		case err := <-shutdownResult:
			if err != nil {
				t.Fatalf("Shutdown failed: %v", err)
			}
		default:
			t.Fatal("Shutdown did not complete after all retirements")
		}

		if got := serverState(server.state.Load()); got != serverStopped {
			t.Fatalf("server state = %v, want serverStopped", got)
		}

		if server.ready.Load() {
			t.Fatal("server remained ready after shutdown")
		}

		if got := activeRuntimeForTest(server); got != rt3 {
			t.Fatal("active runtime pointer changed during shutdown")
		}
	})
}

func TestServerReload_RejectsNilRuntime(t *testing.T) {
	rt, stopStarted, releaseWorker := buildRuntimeBlockedOnRetirement(t, 1)

	server := mustNewServer(t, rt, testLogger)
	markServerRunningForTest(server)

	t.Cleanup(func() {
		releaseWorker()
		_ = server.Shutdown(5 * time.Second)
	})

	err := server.Reload(nil)

	if !errors.Is(err, ErrNilRuntime) {
		t.Fatalf("Reload(nil) error = %v, want %v", err, ErrNilRuntime)
	}

	if got := activeRuntimeForTest(server); got != rt {
		t.Fatal("nil reload changed the active runtime")
	}

	select {
	case <-stopStarted:
		t.Fatal("nil reload initiated retirement of the active runtime")
	default:
	}

	if got := serverState(server.state.Load()); got != serverRunning {
		t.Fatalf("server state = %v, want serverRunning", got)
	}

	if !server.ready.Load() {
		t.Fatal("rejected reload changed server readiness")
	}
}

func TestServerReload_RejectsCurrentRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, stopStarted, releaseWorker := buildRuntimeBlockedOnRetirement(t, 1)

		server := mustNewServer(t, rt, testLogger)
		markServerRunningForTest(server)

		defer func() {
			releaseWorker()
			_ = server.Shutdown(5 * time.Second)
		}()

		reloadResult := make(chan error, 1)

		go func() {
			reloadResult <- server.Reload(rt)
		}()

		synctest.Wait()

		select {
		case err := <-reloadResult:
			if !errors.Is(err, ErrRuntimeAlreadyActive) {
				t.Fatalf(
					"Reload(active runtime) error = %v, want %v",
					err,
					ErrRuntimeAlreadyActive,
				)
			}
		default:
			t.Fatal("Reload blocked instead of rejecting the active runtime")
		}

		if got := activeRuntimeForTest(server); got != rt {
			t.Fatal("rejected reload changed the active runtime")
		}

		select {
		case <-stopStarted:
			t.Fatal("rejected reload initiated active runtime retirement")
		default:
		}

		if got := serverState(server.state.Load()); got != serverRunning {
			t.Fatalf("server state = %v, want serverRunning", got)
		}

		if !server.ready.Load() {
			t.Fatal("rejected reload changed server readiness")
		}
	})
}
