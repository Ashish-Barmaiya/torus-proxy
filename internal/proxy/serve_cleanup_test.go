package proxy

import (
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"torus-proxy/internal/runtime"
)

// Keep an HTTP listener registered until cleanup closes it. This simulates
// an outstanding listener when the serving operation reports a failure.
type cleanupErrorListener struct {
	closed chan struct{}
	once   sync.Once
	err    error
}

func (l *cleanupErrorListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

func (l *cleanupErrorListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *cleanupErrorListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.err
}

func TestServerServeFailure_CleanupResult(t *testing.T) {
	serveErr := errors.New("serve failed")
	closeErr := errors.New("listener cleanup failed")
	for _, tc := range []struct {
		name    string
		pending bool
		cleanup error
	}{
		{"startup", true, closeErr},
		{"running", false, closeErr},
		{"clean_shutdown", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retired := 0
			rt := runtime.NewRuntime(1, "", nil, nil, false, func() { retired++ })
			s, err := NewServer(rt, testLogger)
			if err != nil {
				t.Fatal(errors.Join(err, rt.Discard()))
			}
			cancelled := 0
			s.forceCancel = func() { cancelled++ }
			s.srv = &http.Server{}
			if tc.pending {
				s.state.Store(uint32(serverStarting))
			} else {
				s.state.Store(uint32(serverRunning))
				s.ready.Store(true)
				s.completeStart("127.0.0.1:1234", nil)
			}

			raw := &cleanupErrorListener{closed: make(chan struct{}), err: tc.cleanup}
			defer raw.Close()
			ln := newAcceptSignalListener(raw)
			done := make(chan error, 1)
			go func() { done <- s.srv.Serve(ln) }()
			select {
			case <-ln.accepted:
			case err := <-done:
				t.Fatalf("HTTP server exited before registration: %v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("HTTP listener was not registered")
			}

			// Exercise the same cleanup handler used by Start. The auxiliary
			// Serve call above supplies a real http.Server.Close error.
			got := s.handleServeError(serveErr, tc.pending)
			if !errors.Is(got, serveErr) || errors.Is(got, closeErr) {
				t.Errorf("serve result = %v, want only the serve failure", got)
			}
			select {
			case err := <-done:
				if !errors.Is(err, http.ErrServerClosed) {
					t.Errorf("auxiliary Serve returned %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cleanup did not stop the HTTP listener")
			}

			_, startupErr := s.WaitStarted()
			if tc.pending && !errors.Is(startupErr, serveErr) {
				t.Errorf("startup failure lost: %v", startupErr)
			}
			if !tc.pending && startupErr != nil {
				t.Errorf("successful startup overwritten: %v", startupErr)
			}
			first := s.Shutdown(time.Second)
			if !errors.Is(first, tc.cleanup) || errors.Is(first, serveErr) {
				t.Errorf("Shutdown returned %v, want cleanup result %v", first, tc.cleanup)
			}
			if again := s.Shutdown(time.Second); again != first {
				t.Errorf("repeated Shutdown returned %v, first result %v", again, first)
			}
			if cancelled != 1 || retired != 1 {
				t.Errorf("cancellations=%d retirements=%d, want one each", cancelled, retired)
			}
			if s.ready.Load() || serverState(s.state.Load()) != serverStopped {
				t.Error("server was not stopped and unready")
			}
		})
	}
}
