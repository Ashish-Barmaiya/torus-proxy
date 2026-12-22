package proxy

import (
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// Quiescence proves the waiters reached WaitStarted before the listen
// error, and that shutdown joins cleanup even when startup already failed.
func TestServerWaitStarted_BlockedAtFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, retiring, release := buildRuntimeBlockedOnRetirement(t, 1)
		defer release()
		s := mustNewServer(t, rt, testLogger)
		fail := make(chan struct{})
		want := errors.New("listen failed")
		deps := realServerStartDeps()
		deps.listen = func(string, string) (net.Listener, error) {
			<-fail
			return nil, want
		}
		started := make(chan error, 1)
		go func() { started <- s.start("127.0.0.1:0", deps) }()
		type result struct {
			addr string
			err  error
		}
		waiters := make(chan result, 3)
		for range cap(waiters) {
			go func() {
				addr, err := s.WaitStarted()
				waiters <- result{addr, err}
			}()
		}
		synctest.Wait()
		if len(waiters) != 0 || serverState(s.state.Load()) != serverStarting {
			t.Error("startup did not hold all waiters")
		}
		close(fail)
		<-retiring
		joined := make(chan error, 1)
		go func() { joined <- s.Shutdown(time.Second) }()
		synctest.Wait()
		if len(waiters) != cap(waiters) || len(started) != 0 || len(joined) != 0 {
			t.Fatal("waiters must receive the error while Start and Shutdown await retirement")
		}
		for range cap(waiters) {
			if got := <-waiters; got.addr != "" || !errors.Is(got.err, want) {
				t.Fatalf("startup result: %+v", got)
			}
		}
		release()
		if err := <-started; !errors.Is(err, want) {
			t.Fatalf("Start: %v", err)
		}
		if err := <-joined; err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		assertTerminalShutdown(t, s)
	})
}

// Exercise the real Serve and Shutdown paths with a channel-backed listener.
// Its Close error survives the drain retry and must reach every caller.
func TestServerShutdown_JoinAfterFirstAccept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, retiring, release := buildRuntimeBlockedOnRetirement(t, 1)
		defer release()
		s := mustNewServer(t, rt, testLogger)
		want := errors.New("listener close failed")
		ln := &cleanupErrorListener{closed: make(chan struct{}), err: want}
		defer ln.Close()
		deps := realServerStartDeps()
		deps.listen = func(string, string) (net.Listener, error) { return ln, nil }
		served := make(chan error, 1)
		go func() { served <- s.start("127.0.0.1:0", deps) }()
		if addr, err := s.WaitStarted(); addr == "" || err != nil {
			t.Fatalf("startup: %q %v", addr, err)
		}
		results := make(chan error, 4)
		stop := func() { results <- s.Shutdown(time.Second) }
		go stop()
		<-retiring
		for range cap(results) - 1 {
			go stop()
		}
		synctest.Wait()
		if len(results) != 0 || s.ready.Load() || serverState(s.state.Load()) != serverShuttingDown {
			t.Fatal("shutdown failed to hold all callers during retirement")
		}
		release()
		first := <-results
		if !errors.Is(first, want) {
			t.Fatalf("lost listener close error: %v", first)
		}
		for range cap(results) - 1 {
			if err := <-results; err != first {
				t.Fatalf("shutdown results differ: %v and %v", first, err)
			}
		}
		if err := s.Shutdown(time.Second); err != first {
			t.Fatalf("repeated shutdown: %v", err)
		}
		if err := <-served; err != nil {
			t.Fatalf("Start: %v", err)
		}
	})
}

// Reverse the shutdown-first schedule: the Accept failure owns cleanup.
func TestServerStart_ServeFailureOwnsRetirement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rt, retiring, release := buildRuntimeBlockedOnRetirement(t, 1)
		defer release()
		s := mustNewServer(t, rt, testLogger)
		ln := &cleanupErrorListener{closed: make(chan struct{})}
		defer ln.Close()
		deps := realServerStartDeps()
		deps.listen = func(string, string) (net.Listener, error) { return ln, nil }
		started := make(chan error, 1)
		go func() { started <- s.start("127.0.0.1:0", deps) }()
		addr, err := s.WaitStarted()
		if err != nil || addr == "" {
			t.Fatalf("startup: %q %v", addr, err)
		}
		ln.Close()
		<-retiring
		joined := make(chan error, 1)
		go func() { joined <- s.Shutdown(time.Second) }()
		synctest.Wait()
		if len(started) != 0 || len(joined) != 0 || s.ready.Load() {
			t.Fatal("Serve failure must hold both callers until retirement finishes")
		}
		release()
		if err := <-started; !errors.Is(err, net.ErrClosed) {
			t.Fatalf("lost Accept error: %v", err)
		}
		if err := <-joined; err != nil {
			t.Fatalf("unexpected cleanup error: %v", err)
		}
		if got, err := s.WaitStarted(); got != addr || err != nil {
			t.Fatalf("startup result changed: %q %v", got, err)
		}
		assertTerminalShutdown(t, s)
	})
}
