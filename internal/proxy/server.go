package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
	"torus-proxy/internal/middleware"
	"torus-proxy/internal/observability"
	"torus-proxy/internal/runtime"
	"torus-proxy/internal/transport"

	"go.opentelemetry.io/otel/trace"
)

type serverState uint32

var (
	ErrServerNotRunning     = errors.New("server is not running")
	ErrServerAlreadyStarted = errors.New("server has already been started")
	ErrServerShuttingDown   = errors.New("server is shutting down")
	ErrServerStopped        = errors.New("server has been stopped")
	ErrNilRuntime           = errors.New("runtime must not be nil")
	ErrRuntimeAlreadyActive = errors.New("runtime is already active")
)

const (
	serverNew serverState = iota
	serverStarting
	serverRunning
	serverShuttingDown
	serverStopped
)

// publishedRuntime binds a runtime to its exclusive retirement
// capability.
//
// The publication is immutable after construction.
type publishedRuntime struct {
	runtime   *runtime.Runtime
	ownership *runtime.Ownership
}

type Server struct {
	runtime   atomic.Pointer[publishedRuntime]
	runtimeMu sync.RWMutex

	// Protected by runtimeMu. Once closed, request admission
	// cannot be reopened.
	admissionClosed bool

	// Hijacked connections outlive the HTTP drain and may belong to
	// any runtime generation. Only terminal shutdown cancels this scope.
	tunnelCtx   context.Context
	stopTunnels context.CancelFunc

	// Tracks retirement of previously published runtimes.
	// Registration is synchronized with shutdown by runtimeMu.
	retirementWG sync.WaitGroup

	logger       *slog.Logger
	srv          *http.Server
	listener     net.Listener
	startDone    chan struct{}
	startAddr    string
	startErr     error
	shutdownDone chan struct{}
	shutdownErr  error
	ready        atomic.Bool
	state        atomic.Uint32
	baseCtx      context.Context
	forceCancel  context.CancelFunc
}

type serverStartDeps struct {
	listen func(network, address string) (net.Listener, error)
	serve  func(*http.Server, net.Listener) error

	connState func(net.Conn, http.ConnState)
}

type acceptSignalListener struct {
	net.Listener
	accepted chan struct{}
	once     sync.Once
}

func newAcceptSignalListener(ln net.Listener) *acceptSignalListener {
	return &acceptSignalListener{
		Listener: ln,
		accepted: make(chan struct{}),
	}
}

func (l *acceptSignalListener) Accept() (net.Conn, error) {
	l.once.Do(func() {
		close(l.accepted)
	})

	return l.Listener.Accept()
}

type serverShutdownDeps struct {
	gracefulShutdown func(*http.Server, context.Context) error
	close            func(*http.Server) error
}

// NewServer creates a proxy server and claims exclusive ownership
// of its initial runtime.
//
// The runtime must be freshly constructed and must not have been
// previously claimed or discarded.
//
// On success, the server assumes responsibility for retiring the
// runtime. On failure, runtime ownership remains unchanged.
func NewServer(
	rt *runtime.Runtime,
	logger *slog.Logger,
) (*Server, error) {
	if rt == nil {
		return nil, ErrNilRuntime
	}

	ownership, err := rt.Claim()
	if err != nil {
		return nil, fmt.Errorf(
			"claim initial runtime: %w",
			err,
		)
	}

	tunnelCtx, stopTunnels := context.WithCancel(context.Background())
	s := &Server{
		tunnelCtx:    tunnelCtx,
		stopTunnels:  stopTunnels,
		logger:       logger,
		startDone:    make(chan struct{}),
		shutdownDone: make(chan struct{}),
	}

	s.runtime.Store(&publishedRuntime{
		runtime:   rt,
		ownership: ownership,
	})

	s.state.Store(uint32(serverNew))

	return s, nil
}

// httpHandler routes a request through the current runtime and forwards it to
// the selected upstream backend.
func (s *Server) httpHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rt := s.acquireRuntime()
	if rt == nil {
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	defer rt.ReleaseRequest()
	s.proxyRequest(w, r, rt, start)
}

// acquireRuntime selects and registers a request under the publication lock.
// The caller must release a non-nil result when the request completes.
func (s *Server) acquireRuntime() *runtime.Runtime {
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()

	publication := s.runtime.Load()
	if s.admissionClosed || publication == nil {
		return nil
	}
	rt := publication.runtime
	rt.AcquireRequest()
	return rt
}

// metricsHandler makes one runtime selection for both the exposure decision
// and any fallback routing. A reload cannot split them across generations.
func (s *Server) metricsHandler(metrics http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt := s.acquireRuntime()
		if rt == nil {
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
			return
		}
		defer rt.ReleaseRequest()
		if rt.ObservabilityEnabled {
			rt.MetricsHandler(metrics).ServeHTTP(w, r)
			return
		}

		// With metrics disabled, preserve ordinary proxy logging and routing.
		var fallback http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.proxyRequest(w, r, rt, time.Now())
		})
		if s.logger != nil {
			fallback = middleware.LoggingMiddleware(s.logger)(fallback)
		}
		fallback.ServeHTTP(w, r)
	})
}

func (s *Server) proxyRequest(
	w http.ResponseWriter, r *http.Request, rt *runtime.Runtime, start time.Time,
) {
	rec := middleware.NewStatusRecorder(w)
	w = rec

	var done func()
	if rt.ObservabilityEnabled {
		done = observability.TrackInflight()
	} else {
		done = func() {}
	}
	defer done()

	var span trace.Span

	if rt.ObservabilityEnabled {
		r, span = observability.StartHTTPServerSpan(
			r,
			rt.Generation,
		)

		defer func() {
			observability.FinishHTTPServerSpan(
				span,
				rec.Status(),
			)
		}()
	}

	route, svc := rt.Router.Route(r.URL.Path)

	if rt.ObservabilityEnabled {
		observability.SetHTTPServerRoute(
			span,
			r.Method,
			route,
		)
	}

	defer func() {
		if !rt.ObservabilityEnabled {
			return
		}

		observability.RecordHTTPRequest(
			r.Method,
			route,
			rec.Status(),
		)

		observability.ObserveHTTPRequestDuration(
			r.Method,
			route,
			time.Since(start),
		)
	}()

	if svc == nil {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	backend := svc.NextBackend()

	if backend == nil {
		http.Error(
			w,
			"Service Unavailable",
			http.StatusServiceUnavailable,
		)
		return
	}

	out := rec.ForReverseProxy()
	if r.Header.Get("Upgrade") != "" && s.tunnelCtx != nil {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		tunnel := &tunnelWriter{ResponseWriter: out, shutdown: s.tunnelCtx, cancel: cancel}
		defer tunnel.detach()
		out = tunnel
		r = r.WithContext(ctx)
	}
	transport.Forward(out, r, backend.Proxy)
}

// Handler returns the proxy's HTTP handler with request logging applied
func (s *Server) Handler() http.Handler {
	var h http.Handler = http.HandlerFunc(s.httpHandler)
	if s.logger != nil {
		h = middleware.LoggingMiddleware(s.logger)(h)
	}
	return h
}

// WaitStarted blocks until the startup attempt completes.
// Multiple callers can safely wait for and observe the same result.
func (s *Server) WaitStarted() (string, error) {
	<-s.startDone

	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()

	return s.startAddr, s.startErr
}

func (s *Server) Start(addr string) error {
	return s.start(addr, serverStartDeps{
		listen: net.Listen,
		serve: func(srv *http.Server, ln net.Listener) error {
			return srv.Serve(ln)
		},
	})
}

// start initializes and serves the HTTP server for the current runtime.
//
// A successful start transitions the server to serverRunning only after
// http.Server.Serve has registered its listener and entered Accept.
//
// start blocks until Serve returns.
func (s *Server) start(addr string, deps serverStartDeps) error {
	s.runtimeMu.Lock()

	switch serverState(s.state.Load()) {
	case serverNew:
		// This goroutine exclusively owns startup.
		s.state.Store(uint32(serverStarting))

	case serverStarting, serverRunning:
		s.runtimeMu.Unlock()
		return ErrServerAlreadyStarted

	case serverShuttingDown:
		s.runtimeMu.Unlock()
		return ErrServerShuttingDown

	case serverStopped:
		s.runtimeMu.Unlock()
		return ErrServerStopped

	default:
		s.runtimeMu.Unlock()
		return ErrServerStopped
	}

	publication := s.runtime.Load()
	rt := publication.runtime

	s.runtimeMu.Unlock()

	mux := http.NewServeMux()
	mux.Handle("/", s.Handler())

	mux.Handle("/metrics", s.metricsHandler(observability.Handler()))

	// Readiness endpoint.
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.ready.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ready"))
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready"))
		}
	})

	baseCtx, forceCancel := context.WithCancel(context.Background())

	srv := &http.Server{
		Addr:    addr,
		Handler: mux,
		BaseContext: func(l net.Listener) context.Context {
			return baseCtx
		},
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	if deps.connState != nil {
		srv.ConnState = deps.connState
	}

	ln, err := deps.listen("tcp", addr)
	if err != nil {
		forceCancel()

		s.runtimeMu.Lock()

		currentState := serverState(s.state.Load())
		ownsCleanup := currentState == serverStarting

		if ownsCleanup {
			// Startup failed before another goroutine claimed shutdown.
			// This goroutine now owns the cleanup.
			s.ready.Store(false)
			s.state.Store(uint32(serverShuttingDown))
			publication = s.runtime.Load()
		}

		s.completeStartLocked("", err)

		s.runtimeMu.Unlock()

		if ownsCleanup {
			s.retireRuntimes(publication)
			s.completeShutdown(nil)
		}

		return err
	}

	// Signal when Serve reaches Accept.
	//
	// Put the signal wrapper underneath the TLS listener so that
	// Serve still receives the TLS listener and BaseContext sees
	// the same listener type it did before this change.
	signalListener := newAcceptSignalListener(ln)

	var serveListener net.Listener = signalListener

	if rt.TLSConfig != nil {
		serveListener = tls.NewListener(signalListener, rt.TLSConfig)
	}

	// Publish all server resources together, but only if startup
	// still owns the STARTING state.
	s.runtimeMu.Lock()

	currentState := serverState(s.state.Load())

	if currentState != serverStarting {
		s.runtimeMu.Unlock()

		// Shutdown won the race while resources were being prepared.
		// These resources were never published, so Start owns their
		// cleanup. Shutdown is waiting for startDone before proceeding.
		_ = ln.Close()
		forceCancel()

		startErr := ErrServerStopped
		if currentState == serverShuttingDown {
			startErr = ErrServerShuttingDown
		}

		s.completeStart("", startErr)

		if currentState == serverShuttingDown {
			return nil
		}

		return startErr
	}

	s.srv = srv
	s.listener = ln
	s.baseCtx = baseCtx
	s.forceCancel = forceCancel

	s.runtimeMu.Unlock()

	// Serve runs in its own goroutine because Start must wait for
	// either listener registration or an early Serve failure.
	serveResult := make(chan error, 1)

	go func() {
		serveResult <- deps.serve(srv, serveListener)
	}()

	var serveErr error
	serveReturned := false

	select {
	case <-signalListener.accepted:
		// Serve has registered the listener and entered Accept.

	case serveErr = <-serveResult:
		serveReturned = true

		// Both the Accept signal and Serve result can become ready
		// close together. Check whether Accept was reached before
		// deciding that startup failed.
		select {
		case <-signalListener.accepted:
			// The listener was registered. Treat this as a post-start
			// Serve failure.
		default:
			return s.handleServeError(serveErr, true)
		}
	}

	// Publish the startup result atomically with the lifecycle
	// transition. Shutdown cannot observe RUNNING before startDone
	// has been closed.
	s.runtimeMu.Lock()

	started := false
	var boundAddr string

	switch serverState(s.state.Load()) {
	case serverStarting:
		s.ready.Store(true)
		s.state.Store(uint32(serverRunning))

		boundAddr = ln.Addr().String()
		s.completeStartLocked(boundAddr, nil)
		started = true

	case serverShuttingDown:
		// Shutdown claimed the lifecycle while Serve was starting.
		// Do not revive the server.
		s.ready.Store(false)
		s.completeStartLocked("", ErrServerShuttingDown)

	default:
		s.ready.Store(false)
		s.completeStartLocked("", ErrServerStopped)
	}

	s.runtimeMu.Unlock()

	if started && s.logger != nil {
		s.logger.Info(
			"runtime started",
			"generation", rt.Generation,
		)

		s.logger.Info(
			"Torus listening",
			"addr", boundAddr,
			"tls", rt.TLSConfig != nil,
		)
	}

	// If Serve already returned, its result was consumed by the
	// select above. Otherwise, wait for it now.
	if !serveReturned {
		serveErr = <-serveResult
	}

	return s.handleServeError(serveErr, false)
}

// Shutdown drains the HTTP server and retires all runtime generations.
//
// The first caller owns shutdown. Concurrent callers wait for the same
// shutdown operation and receive its result.
//
// Shutdown first attempts a graceful HTTP drain using the supplied timeout.
// If that fails, it cancels request contexts and attempts another bounded
// drain. If the second attempt fails, it forcibly closes active connections.
//
// Request admission is permanently closed before runtime retirement.
// Shutdown waits for the active runtime and all outstanding retirements
// of previously published runtimes.
//
// The supplied timeout bounds the first graceful HTTP drain, not the
// entire shutdown operation. Runtime retirement may take additional time.
func (s *Server) Shutdown(timeout time.Duration) error {
	deps := serverShutdownDeps{
		gracefulShutdown: func(
			srv *http.Server,
			ctx context.Context,
		) error {
			return srv.Shutdown(ctx)
		},
		close: func(srv *http.Server) error {
			return srv.Close()
		},
	}

	return s.shutdown(timeout, deps)
}

// shutdown implements the shutdown lifecycle using the supplied dependencies.
func (s *Server) shutdown(
	timeout time.Duration,
	deps serverShutdownDeps,
) error {
	s.runtimeMu.Lock()

	currentState := serverState(s.state.Load())

	switch currentState {
	case serverStopped:
		err := s.shutdownErr
		s.runtimeMu.Unlock()
		return err

	case serverShuttingDown:
		// Another goroutine already owns shutdown.
		// Wait for its result.
		done := s.shutdownDone
		s.runtimeMu.Unlock()

		<-done

		s.runtimeMu.RLock()
		err := s.shutdownErr
		s.runtimeMu.RUnlock()

		return err

	case serverNew, serverStarting, serverRunning:
		startupNotAttempted := currentState == serverNew
		startupInProgress := currentState == serverStarting

		// This goroutine becomes the exclusive shutdown owner.
		s.state.Store(uint32(serverShuttingDown))
		s.ready.Store(false)

		rt := s.runtime.Load()
		startDone := s.startDone

		s.runtimeMu.Unlock()

		if s.logger != nil {
			s.logger.Info(
				"Shutting down server",
				"timeout", timeout,
			)
		}

		// If Start was never called, publish a terminal startup result.
		if startupNotAttempted {
			s.completeStart("", ErrServerStopped)
		}

		// If startup is in progress, wait until it either publishes
		// its resources or aborts.
		if startupInProgress {
			<-startDone
		}

		// Read the published server resources after startup settles.
		s.runtimeMu.RLock()
		srv := s.srv
		forceCancel := s.forceCancel
		s.runtimeMu.RUnlock()

		// Startup may have been aborted before an HTTP server
		// was published.
		if srv == nil {
			if forceCancel != nil {
				forceCancel()
			}

			s.retireRuntimes(rt)

			return s.completeShutdown(nil)
		}

		// First attempt: graceful HTTP server shutdown.
		ctx, cancel := context.WithTimeout(
			context.Background(),
			timeout,
		)

		drainStart := time.Now()
		err := deps.gracefulShutdown(srv, ctx)
		cancel()

		if err == nil {
			if s.logger != nil {
				s.logger.Info("HTTP drain complete", "attempt", 1,
					"elapsed_ms", time.Since(drainStart).Milliseconds())
			}
			s.retireRuntimes(rt)

			return s.completeShutdown(nil)
		}

		// A bare deadline is the expected escalation signal. A listener
		// error can disappear on retry once the listener is unregistered.
		// Preserve it, including errors joined with a deadline.
		var drainErr error
		if err != context.DeadlineExceeded {
			drainErr = fmt.Errorf("initial HTTP shutdown: %w", err)
		}

		if s.logger != nil {
			s.logger.Warn(
				"graceful shutdown failed; cancelling pending requests",
				"attempt", 1, "elapsed_ms", time.Since(drainStart).Milliseconds(),
				"error", err,
			)
		}

		// Cancel request contexts to encourage active handlers
		// and upstream requests to terminate.
		if forceCancel != nil {
			forceCancel()
		}

		// Second attempt: give cancelled requests another bounded
		// opportunity to finish.
		forcedCtx, forcedCancel := context.WithTimeout(
			context.Background(),
			5*time.Second,
		)

		drainStart = time.Now()
		err2 := deps.gracefulShutdown(srv, forcedCtx)
		forcedCancel()

		if err2 == nil {
			if s.logger != nil {
				s.logger.Info("HTTP drain complete", "attempt", 2,
					"elapsed_ms", time.Since(drainStart).Milliseconds())
			}
			s.retireRuntimes(rt)

			return s.completeShutdown(drainErr)
		}

		// The second graceful attempt also failed.
		// Forcefully close active network connections.
		if s.logger != nil {
			s.logger.Warn(
				"forced graceful shutdown failed; closing active connections",
				"attempt", 2, "elapsed_ms", time.Since(drainStart).Milliseconds(),
				"error", err2,
			)
		}

		closeErr := deps.close(srv)

		if closeErr != nil && s.logger != nil {
			s.logger.Error(
				"failed to force-close HTTP server connections",
				"error", closeErr,
			)
		}

		// Retire the runtime regardless of whether Close returned
		// an error. Runtime retirement waits for outstanding requests and
		// workers, so it may take additional time.
		s.retireRuntimes(rt)

		// Preserve the graceful-shutdown failure. If force-closing
		// connections also failed, report both errors.
		finalErr := err2
		if drainErr != nil {
			finalErr = errors.Join(drainErr, err2)
		}

		if closeErr != nil {
			finalErr = errors.Join(
				finalErr,
				fmt.Errorf("force-close HTTP server: %w", closeErr),
			)
		}

		return s.completeShutdown(finalErr)

	default:
		s.runtimeMu.Unlock()
		return ErrServerStopped
	}
}

// Reload claims and publishes a new runtime, then retires the
// previously published runtime.
//
// Reload is only allowed while the server is running.
//
// The candidate must be freshly constructed and must not have
// been previously claimed or discarded.
//
// Ownership transfers to the server on successful publication.
// If Reload rejects the candidate, ownership remains unchanged.
func (s *Server) Reload(newRuntime *runtime.Runtime) error {
	s.runtimeMu.Lock()

	if serverState(s.state.Load()) != serverRunning {
		s.runtimeMu.Unlock()
		return ErrServerNotRunning
	}

	if newRuntime == nil {
		s.runtimeMu.Unlock()
		return ErrNilRuntime
	}

	oldPublication := s.runtime.Load()

	if newRuntime == oldPublication.runtime {
		s.runtimeMu.Unlock()
		return ErrRuntimeAlreadyActive
	}

	// Claim the candidate before publishing it.
	//
	// Claim rejects runtimes owned by another publisher and
	// runtimes undergoing or having completed cleanup.
	ownership, err := newRuntime.Claim()
	if err != nil {
		s.runtimeMu.Unlock()

		return fmt.Errorf(
			"claim reload runtime: %w",
			err,
		)
	}

	newPublication := &publishedRuntime{
		runtime:   newRuntime,
		ownership: ownership,
	}

	// Publish the new runtime while request acquisition is excluded.
	s.runtime.Store(newPublication)

	// Register retirement before releasing runtimeMu.
	// Shutdown cannot begin waiting before this registration.
	s.retirementWG.Add(1)

	// Publish generation metrics in the same order as runtime swaps.
	observability.SetRuntimeGeneration(newRuntime.Generation)
	observability.RecordRuntimeReload(true)

	s.runtimeMu.Unlock()

	defer s.retirementWG.Done()

	if s.logger != nil {
		s.logger.Info(
			"runtime reloaded",
			"old_generation", oldPublication.runtime.Generation,
			"new_generation", newRuntime.Generation,
		)
	}

	// Only the ownership capability may retire a published runtime.
	oldPublication.ownership.Retire()

	if s.logger != nil {
		s.logger.Info(
			"runtime retired",
			"generation", oldPublication.runtime.Generation,
		)
	}

	return nil
}

// retireRuntimes permanently closes request admission, retires the
// active runtime through its ownership capability, and waits for
// all previously published runtimes to finish retirement.
//
// Only the lifecycle shutdown owner may call this method.
// The server must already be in serverShuttingDown.
//
// runtimeMu must not be held by the caller.
func (s *Server) retireRuntimes(publication *publishedRuntime) {
	s.runtimeMu.Lock()
	s.admissionClosed = true
	s.runtimeMu.Unlock()

	// HTTP shutdown excludes hijacked connections. Release those requests
	// before waiting for either current or previous runtime generations.
	if s.stopTunnels != nil {
		s.stopTunnels()
	}

	logger := s.logger
	var activeMS int64
	if publication != nil {
		if logger != nil {
			logger = logger.With("generation", publication.runtime.Generation)
		}
		activeMS = measureRetirementWait(logger, "active_runtime", publication.ownership.Retire)
	}

	// The WaitGroup covers older generations. Its wait time excludes
	// retirement work that already finished during the active drain.
	previousMS := measureRetirementWait(s.logger, "previous_runtimes", s.retirementWG.Wait)
	if logger != nil {
		logger.Info("runtime retirement complete", "active_ms", activeMS, "previous_ms", previousMS)
	}
}

// measureRetirementWait warns once per slow stage. The timer never
// cancels a worker, retires a runtime or releases a shutdown caller.
func measureRetirementWait(logger *slog.Logger, stage string, wait func()) int64 {
	if logger == nil {
		wait()
		return 0
	}

	start := time.Now()
	logged := make(chan struct{})
	timer := time.AfterFunc(5*time.Second, func() {
		defer close(logged)
		logger.Warn("runtime retirement delayed", "stage", stage,
			"elapsed_ms", time.Since(start).Milliseconds())
	})
	wait()
	elapsed := time.Since(start).Milliseconds()
	if !timer.Stop() {
		// Keep a warning already in progress ahead of the summary.
		<-logged
	}
	return elapsed
}

// completeShutdown publishes the terminal shutdown result.
//
// runtimeMu must not be held by the caller.
// Shutdown ownership guarantees this method is called exactly once.
func (s *Server) completeShutdown(err error) error {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()

	s.shutdownErr = err
	s.state.Store(uint32(serverStopped))

	close(s.shutdownDone)

	return err
}

// completeStartLocked publishes the result of startup.
// runtimeMu must be held by the caller.
func (s *Server) completeStartLocked(addr string, err error) {
	select {
	case <-s.startDone:
		return
	default:
	}

	s.startAddr = addr
	s.startErr = err

	close(s.startDone)
}

// completeStart publishes the result of startup.
func (s *Server) completeStart(addr string, err error) {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()

	s.completeStartLocked(addr, err)
}

// handleServeError handles an early Serve failure or an unexpected
// Serve termination after startup.
//
// startupPending indicates whether WaitStarted still needs a result.
func (s *Server) handleServeError(
	serveErr error,
	startupPending bool,
) error {
	if serveErr == nil {
		serveErr = errors.New("http.Server.Serve returned unexpectedly")
	}

	s.runtimeMu.Lock()

	currentState := serverState(s.state.Load())

	ownsCleanup := currentState == serverStarting ||
		currentState == serverRunning

	var publication *publishedRuntime
	var srv *http.Server
	var forceCancel context.CancelFunc

	if ownsCleanup {
		s.ready.Store(false)
		s.state.Store(uint32(serverShuttingDown))

		publication = s.runtime.Load()
		srv = s.srv
		forceCancel = s.forceCancel
	}

	if startupPending {
		startErr := serveErr

		// An intentional shutdown during startup is not a startup
		// failure from the caller's perspective.
		if currentState == serverShuttingDown &&
			errors.Is(serveErr, http.ErrServerClosed) {
			startErr = ErrServerShuttingDown
		}

		s.completeStartLocked("", startErr)
	}

	s.runtimeMu.Unlock()

	if ownsCleanup {
		// Serve has returned. Close any remaining active connections,
		// cancel request contexts, and retire the runtime.
		var cleanupErr error
		if srv != nil {
			if err := srv.Close(); err != nil {
				cleanupErr = fmt.Errorf("close HTTP server after Serve failure: %w", err)
			}
		}

		if forceCancel != nil {
			forceCancel()
		}

		s.retireRuntimes(publication)

		// Start reports the serving failure. Shutdown reports cleanup
		// separately so the application can join both results once.
		s.completeShutdown(cleanupErr)
	}

	if errors.Is(serveErr, http.ErrServerClosed) {
		return nil
	}

	if s.logger != nil {
		s.logger.Error("server stopped", "error", serveErr)
	}

	return serveErr
}
