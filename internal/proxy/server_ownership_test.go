package proxy

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"torus-proxy/internal/runtime"
)

// newOwnershipTestRuntime creates a minimal runtime with
// observable finalization and no network dependencies.
func newOwnershipTestRuntime(
	generation uint64,
) (*runtime.Runtime, *atomic.Int64) {
	cancelCalls := &atomic.Int64{}

	rt := runtime.NewRuntime(
		generation,
		"",
		nil,
		nil,
		false,
		func() {
			cancelCalls.Add(1)
		},
	)

	return rt, cancelCalls
}

func TestNewServer_RejectsNilRuntime(t *testing.T) {
	server, err := NewServer(nil, testLogger)

	if !errors.Is(err, ErrNilRuntime) {
		t.Fatalf(
			"NewServer(nil) error = %v, want %v",
			err,
			ErrNilRuntime,
		)
	}

	if server != nil {
		t.Fatal("NewServer returned a server for a nil runtime")
	}
}

func TestNewServer_RejectsClaimedRuntime(t *testing.T) {
	rt, cancelCalls := newOwnershipTestRuntime(1)

	first := mustNewServer(t, rt, testLogger)

	t.Cleanup(func() {
		if err := first.Shutdown(time.Second); err != nil {
			t.Errorf("shut down first server: %v", err)
		}
	})

	second, err := NewServer(rt, testLogger)

	if !errors.Is(err, runtime.ErrRuntimeAlreadyClaimed) {
		t.Fatalf(
			"duplicate NewServer error = %v, want %v",
			err,
			runtime.ErrRuntimeAlreadyClaimed,
		)
	}

	if second != nil {
		t.Fatal("second server acquired an already claimed runtime")
	}

	if got := activeRuntimeForTest(first); got != rt {
		t.Fatal("failed constructor changed the first server's runtime")
	}

	if got := cancelCalls.Load(); got != 0 {
		t.Fatalf(
			"failed constructor finalized the owned runtime %d times",
			got,
		)
	}

	if err := rt.Discard(); !errors.Is(err, runtime.ErrRuntimeOwned) {
		t.Fatalf(
			"Discard error = %v, want %v",
			err,
			runtime.ErrRuntimeOwned,
		)
	}

	if got := cancelCalls.Load(); got != 0 {
		t.Fatalf(
			"rejected discard finalized the owned runtime %d times",
			got,
		)
	}

	if err := first.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down first server: %v", err)
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("runtime finalized %d times, want 1", got)
	}
}

func TestNewServer_RejectsDiscardedRuntime(t *testing.T) {
	rt, cancelCalls := newOwnershipTestRuntime(1)

	if err := rt.Discard(); err != nil {
		t.Fatalf("discard runtime: %v", err)
	}

	server, err := NewServer(rt, testLogger)

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"NewServer error = %v, want %v",
			err,
			runtime.ErrRuntimeNotReusable,
		)
	}

	if server != nil {
		t.Fatal("server acquired a discarded runtime")
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("runtime finalized %d times, want 1", got)
	}
}

func TestNewServer_RejectsRetiredRuntime(t *testing.T) {
	rt, cancelCalls := newOwnershipTestRuntime(1)

	first := mustNewServer(t, rt, testLogger)

	if err := first.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down first server: %v", err)
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("runtime finalized %d times, want 1", got)
	}

	second, err := NewServer(rt, testLogger)

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"NewServer error = %v, want %v",
			err,
			runtime.ErrRuntimeNotReusable,
		)
	}

	if second != nil {
		t.Fatal("server acquired a retired runtime")
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf(
			"rejected constructor changed finalization count to %d",
			got,
		)
	}
}

func TestServerShutdown_RetiresOwnedRuntime(t *testing.T) {
	rt, cancelCalls := newOwnershipTestRuntime(1)

	server := mustNewServer(t, rt, testLogger)

	if got := cancelCalls.Load(); got != 0 {
		t.Fatalf("runtime finalized before shutdown: %d", got)
	}

	for i := 0; i < 3; i++ {
		if err := server.Shutdown(time.Second); err != nil {
			t.Fatalf("Shutdown call %d: %v", i+1, err)
		}
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("runtime finalized %d times, want 1", got)
	}

	if got := serverState(server.state.Load()); got != serverStopped {
		t.Fatalf("server state = %v, want serverStopped", got)
	}

	owner, err := rt.Claim()

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"Claim after shutdown error = %v, want %v",
			err,
			runtime.ErrRuntimeNotReusable,
		)
	}

	if owner != nil {
		t.Fatal("retired runtime returned a new ownership capability")
	}

	if err := rt.Discard(); !errors.Is(err, runtime.ErrRuntimeOwned) {
		t.Fatalf(
			"Discard after retirement error = %v, want %v",
			err,
			runtime.ErrRuntimeOwned,
		)
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("runtime finalized %d times, want 1", got)
	}
}

func TestServerReload_RejectsForeignRuntime(t *testing.T) {
	rt1, cancelCalls1 := newOwnershipTestRuntime(1)
	rt2, cancelCalls2 := newOwnershipTestRuntime(2)

	first := mustNewServer(t, rt1, testLogger)
	second := mustNewServer(t, rt2, testLogger)

	t.Cleanup(func() {
		if err := first.Shutdown(time.Second); err != nil {
			t.Errorf("shut down first server: %v", err)
		}

		if err := second.Shutdown(time.Second); err != nil {
			t.Errorf("shut down second server: %v", err)
		}
	})

	markServerRunningForTest(first)

	err := first.Reload(rt2)

	if !errors.Is(err, runtime.ErrRuntimeAlreadyClaimed) {
		t.Fatalf(
			"Reload error = %v, want %v",
			err,
			runtime.ErrRuntimeAlreadyClaimed,
		)
	}

	if got := activeRuntimeForTest(first); got != rt1 {
		t.Fatal("rejected reload changed the first server's runtime")
	}

	if got := activeRuntimeForTest(second); got != rt2 {
		t.Fatal("rejected reload changed the second server's runtime")
	}

	if got := cancelCalls1.Load(); got != 0 {
		t.Fatalf("first runtime finalized %d times, want 0", got)
	}

	if got := cancelCalls2.Load(); got != 0 {
		t.Fatalf("foreign runtime finalized %d times, want 0", got)
	}

	if err := first.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down first server: %v", err)
	}

	if got := cancelCalls1.Load(); got != 1 {
		t.Fatalf("first runtime finalized %d times, want 1", got)
	}

	if got := cancelCalls2.Load(); got != 0 {
		t.Fatalf(
			"first server shutdown finalized foreign runtime %d times",
			got,
		)
	}

	if err := second.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down second server: %v", err)
	}

	if got := cancelCalls2.Load(); got != 1 {
		t.Fatalf("second runtime finalized %d times, want 1", got)
	}
}

func TestServerReload_RejectsDiscardedRuntime(t *testing.T) {
	active, activeCancelCalls := newOwnershipTestRuntime(1)
	candidate, candidateCancelCalls := newOwnershipTestRuntime(2)

	server := mustNewServer(t, active, testLogger)

	t.Cleanup(func() {
		if err := server.Shutdown(time.Second); err != nil {
			t.Errorf("shut down server: %v", err)
		}
	})

	markServerRunningForTest(server)

	if err := candidate.Discard(); err != nil {
		t.Fatalf("discard candidate: %v", err)
	}

	if got := candidateCancelCalls.Load(); got != 1 {
		t.Fatalf("candidate finalized %d times, want 1", got)
	}

	err := server.Reload(candidate)

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"Reload error = %v, want %v",
			err,
			runtime.ErrRuntimeNotReusable,
		)
	}

	if got := activeRuntimeForTest(server); got != active {
		t.Fatal("discarded candidate replaced the active runtime")
	}

	if got := activeCancelCalls.Load(); got != 0 {
		t.Fatalf("active runtime finalized %d times, want 0", got)
	}

	if got := candidateCancelCalls.Load(); got != 1 {
		t.Fatalf("candidate finalized %d times, want 1", got)
	}

	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down server: %v", err)
	}

	if got := activeCancelCalls.Load(); got != 1 {
		t.Fatalf("active runtime finalized %d times, want 1", got)
	}

	if got := candidateCancelCalls.Load(); got != 1 {
		t.Fatalf("candidate finalized %d times, want 1", got)
	}
}

func TestServerReload_RejectsRetiredRuntime(t *testing.T) {
	rt1, cancelCalls1 := newOwnershipTestRuntime(1)
	rt2, cancelCalls2 := newOwnershipTestRuntime(2)

	server := mustNewServer(t, rt1, testLogger)

	t.Cleanup(func() {
		if err := server.Shutdown(time.Second); err != nil {
			t.Errorf("shut down server: %v", err)
		}
	})

	markServerRunningForTest(server)

	// Publish Runtime 2 and retire Runtime 1.
	if err := server.Reload(rt2); err != nil {
		t.Fatalf("initial reload: %v", err)
	}

	if got := activeRuntimeForTest(server); got != rt2 {
		t.Fatal("Runtime 2 was not published")
	}

	if got := cancelCalls1.Load(); got != 1 {
		t.Fatalf("Runtime 1 finalized %d times, want 1", got)
	}

	if got := cancelCalls2.Load(); got != 0 {
		t.Fatalf("Runtime 2 finalized %d times, want 0", got)
	}

	// Attempt to resurrect the retired Runtime 1.
	err := server.Reload(rt1)

	if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"Reload error = %v, want %v",
			err,
			runtime.ErrRuntimeNotReusable,
		)
	}

	if got := activeRuntimeForTest(server); got != rt2 {
		t.Fatal("retired runtime replaced the active runtime")
	}

	if got := cancelCalls1.Load(); got != 1 {
		t.Fatalf("Runtime 1 finalized %d times, want 1", got)
	}

	if got := cancelCalls2.Load(); got != 0 {
		t.Fatalf("Runtime 2 finalized %d times, want 0", got)
	}

	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down server: %v", err)
	}

	if got := cancelCalls1.Load(); got != 1 {
		t.Fatalf("Runtime 1 finalized %d times, want 1", got)
	}

	if got := cancelCalls2.Load(); got != 1 {
		t.Fatalf("Runtime 2 finalized %d times, want 1", got)
	}
}

func TestServerReload_RejectedCandidateRemainsDiscardable(t *testing.T) {
	active, activeCancelCalls := newOwnershipTestRuntime(1)
	candidate, candidateCancelCalls := newOwnershipTestRuntime(2)

	server := mustNewServer(t, active, testLogger)

	t.Cleanup(func() {
		if err := server.Shutdown(time.Second); err != nil {
			t.Errorf("shut down server: %v", err)
		}

		if err := candidate.Discard(); err != nil {
			t.Errorf("discard candidate: %v", err)
		}
	})

	// The server is still in serverNew, so publication must fail.
	err := server.Reload(candidate)

	if !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf(
			"Reload error = %v, want %v",
			err,
			ErrServerNotRunning,
		)
	}

	if got := activeRuntimeForTest(server); got != active {
		t.Fatal("rejected reload changed the active runtime")
	}

	if got := activeCancelCalls.Load(); got != 0 {
		t.Fatalf("active runtime finalized %d times, want 0", got)
	}

	if got := candidateCancelCalls.Load(); got != 0 {
		t.Fatalf("candidate finalized %d times, want 0", got)
	}

	// Publication failed, so the caller must retain disposal authority.
	if err := candidate.Discard(); err != nil {
		t.Fatalf("discard rejected candidate: %v", err)
	}

	if got := candidateCancelCalls.Load(); got != 1 {
		t.Fatalf("candidate finalized %d times, want 1", got)
	}

	if got := activeCancelCalls.Load(); got != 0 {
		t.Fatalf(
			"candidate disposal finalized active runtime %d times",
			got,
		)
	}

	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down server: %v", err)
	}

	if got := activeCancelCalls.Load(); got != 1 {
		t.Fatalf("active runtime finalized %d times, want 1", got)
	}

	if got := candidateCancelCalls.Load(); got != 1 {
		t.Fatalf("candidate finalized %d times, want 1", got)
	}
}

func TestNewServer_ConcurrentClaims(t *testing.T) {
	const contenders = 32

	rt, cancelCalls := newOwnershipTestRuntime(1)

	type result struct {
		server *Server
		err    error
	}

	results := make(chan result, contenders)
	start := make(chan struct{})

	var ready sync.WaitGroup
	var workers sync.WaitGroup

	ready.Add(contenders)
	workers.Add(contenders)

	for i := 0; i < contenders; i++ {
		go func() {
			defer workers.Done()

			ready.Done()
			<-start

			server, err := NewServer(rt, testLogger)

			results <- result{
				server: server,
				err:    err,
			}
		}()
	}

	// Release all contenders through the same start barrier.
	ready.Wait()
	close(start)

	workers.Wait()
	close(results)

	var winners []*Server
	var rejected int

	for res := range results {
		if res.server != nil {
			winners = append(winners, res.server)
		}

		if res.err == nil {
			if res.server == nil {
				t.Error("successful constructor returned a nil server")
			}

			continue
		}

		if !errors.Is(res.err, runtime.ErrRuntimeAlreadyClaimed) {
			t.Errorf("unexpected constructor error: %v", res.err)
			continue
		}

		if res.server != nil {
			t.Error("rejected constructor returned a server")
		}

		rejected++
	}

	// Register cleanup before asserting the number of winners.
	t.Cleanup(func() {
		for _, server := range winners {
			if err := server.Shutdown(time.Second); err != nil {
				t.Errorf("shut down server: %v", err)
			}
		}

		if len(winners) == 0 {
			if err := rt.Discard(); err != nil {
				t.Errorf("discard unclaimed runtime: %v", err)
			}
		}
	})

	if got := len(winners); got != 1 {
		t.Fatalf("constructor winners = %d, want 1", got)
	}

	if rejected != contenders-1 {
		t.Fatalf(
			"rejected constructors = %d, want %d",
			rejected,
			contenders-1,
		)
	}

	winner := winners[0]

	if got := activeRuntimeForTest(winner); got != rt {
		t.Fatal("winning server does not own the candidate runtime")
	}

	if got := cancelCalls.Load(); got != 0 {
		t.Fatalf("runtime finalized %d times, want 0", got)
	}

	if err := rt.Discard(); !errors.Is(err, runtime.ErrRuntimeOwned) {
		t.Fatalf(
			"Discard error = %v, want %v",
			err,
			runtime.ErrRuntimeOwned,
		)
	}

	if got := cancelCalls.Load(); got != 0 {
		t.Fatalf("runtime finalized %d times, want 0", got)
	}

	if err := winner.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down winning server: %v", err)
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("runtime finalized %d times, want 1", got)
	}

	owner, err := rt.Claim()

	if owner != nil ||
		!errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"Claim after retirement = (%v, %v), want nil and %v",
			owner,
			err,
			runtime.ErrRuntimeNotReusable,
		)
	}
}

func TestServerReload_ConcurrentCandidateClaims(t *testing.T) {
	const contenders = 16

	type participant struct {
		server      *Server
		initial     *runtime.Runtime
		cancelCalls *atomic.Int64
	}

	type result struct {
		index int
		err   error
	}

	participants := make([]participant, contenders)

	for i := range participants {
		rt, cancelCalls := newOwnershipTestRuntime(uint64(i + 1))

		server := mustNewServer(t, rt, testLogger)
		markServerRunningForTest(server)

		participants[i] = participant{
			server:      server,
			initial:     rt,
			cancelCalls: cancelCalls,
		}

		t.Cleanup(func() {
			if err := server.Shutdown(time.Second); err != nil {
				t.Errorf("shut down participant: %v", err)
			}
		})
	}

	candidate, candidateCancelCalls := newOwnershipTestRuntime(
		uint64(contenders + 1),
	)

	start := make(chan struct{})
	results := make(chan result, contenders)

	var ready sync.WaitGroup
	var workers sync.WaitGroup

	ready.Add(contenders)
	workers.Add(contenders)

	for i := range participants {
		go func(index int) {
			defer workers.Done()

			ready.Done()
			<-start

			err := participants[index].server.Reload(candidate)

			results <- result{
				index: index,
				err:   err,
			}
		}(i)
	}

	ready.Wait()
	close(start)

	workers.Wait()
	close(results)

	var winners []int
	var rejected int

	for res := range results {
		if res.err == nil {
			winners = append(winners, res.index)
			continue
		}

		if !errors.Is(res.err, runtime.ErrRuntimeAlreadyClaimed) {
			t.Errorf(
				"participant %d returned unexpected error: %v",
				res.index,
				res.err,
			)

			continue
		}

		rejected++
	}

	if len(winners) == 0 {
		// If nobody acquired the candidate, attempt caller-owned
		// disposal. Discard must not destroy an owned runtime.
		if err := candidate.Discard(); err != nil {
			t.Errorf("discard unclaimed candidate: %v", err)
		}
	}

	if got := len(winners); got != 1 {
		t.Fatalf("successful reloads = %d, want 1", got)
	}

	if rejected != contenders-1 {
		t.Fatalf(
			"rejected reloads = %d, want %d",
			rejected,
			contenders-1,
		)
	}

	winnerIndex := winners[0]

	// Only the winner may publish the candidate and retire
	// its previous runtime.
	for i, p := range participants {
		if i == winnerIndex {
			if got := activeRuntimeForTest(p.server); got != candidate {
				t.Fatal("winning server did not publish candidate")
			}

			if got := p.cancelCalls.Load(); got != 1 {
				t.Fatalf(
					"winner's previous runtime finalized %d times, want 1",
					got,
				)
			}

			continue
		}

		if got := activeRuntimeForTest(p.server); got != p.initial {
			t.Fatalf(
				"losing participant %d changed its active runtime",
				i,
			)
		}

		if got := p.cancelCalls.Load(); got != 0 {
			t.Fatalf(
				"losing participant %d finalized its runtime %d times",
				i,
				got,
			)
		}
	}

	if got := candidateCancelCalls.Load(); got != 0 {
		t.Fatalf("candidate finalized %d times, want 0", got)
	}

	if err := candidate.Discard(); !errors.Is(err, runtime.ErrRuntimeOwned) {
		t.Fatalf(
			"Discard error = %v, want %v",
			err,
			runtime.ErrRuntimeOwned,
		)
	}

	// Shut down every losing server first.
	// None of them may retire the winning candidate.
	for i, p := range participants {
		if i == winnerIndex {
			continue
		}

		if err := p.server.Shutdown(time.Second); err != nil {
			t.Fatalf("shut down participant %d: %v", i, err)
		}

		if got := p.cancelCalls.Load(); got != 1 {
			t.Fatalf(
				"participant %d runtime finalized %d times, want 1",
				i,
				got,
			)
		}

		if got := candidateCancelCalls.Load(); got != 0 {
			t.Fatalf(
				"losing participant %d finalized candidate %d times",
				i,
				got,
			)
		}
	}

	winner := participants[winnerIndex]

	if err := winner.server.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down winning server: %v", err)
	}

	if got := candidateCancelCalls.Load(); got != 1 {
		t.Fatalf("candidate finalized %d times, want 1", got)
	}

	for i, p := range participants {
		if got := p.cancelCalls.Load(); got != 1 {
			t.Fatalf(
				"participant %d initial runtime finalized %d times, want 1",
				i,
				got,
			)
		}
	}

	owner, err := candidate.Claim()

	if owner != nil ||
		!errors.Is(err, runtime.ErrRuntimeNotReusable) {
		t.Fatalf(
			"Claim after retirement = (%v, %v), want nil and %v",
			owner,
			err,
			runtime.ErrRuntimeNotReusable,
		)
	}
}

func TestServerReload_RejectsRetiringRuntime(t *testing.T) {
	rt1, retirementStarted, releaseWorker := buildRuntimeBlockedOnRetirement(t, 1)

	rt2, cancelCalls2 := newOwnershipTestRuntime(2)

	server := mustNewServer(t, rt1, testLogger)
	markServerRunningForTest(server)

	reloadResult := make(chan error, 1)
	reloadDone := make(chan struct{})

	// Release the blocked worker before waiting for reload
	// completion or shutting down the server.
	t.Cleanup(func() {
		releaseWorker()

		<-reloadDone

		if err := server.Shutdown(time.Second); err != nil {
			t.Errorf("shut down server: %v", err)
		}
	})

	go func() {
		defer close(reloadDone)

		reloadResult <- server.Reload(rt2)
	}()

	// Runtime 1 must enter retirement but remain blocked
	// by its registered worker.
	select {
	case <-retirementStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("Runtime 1 retirement did not begin")
	}

	if got := activeRuntimeForTest(server); got != rt2 {
		t.Fatal("Runtime 2 was not published")
	}

	if got := cancelCalls2.Load(); got != 0 {
		t.Fatalf("Runtime 2 finalized %d times, want 0", got)
	}

	select {
	case err := <-reloadResult:
		t.Fatalf(
			"initial reload returned before retirement completed: %v",
			err,
		)
	default:
	}

	// Runtime 1 is no longer active, but its retirement
	// has not completed. It must still be rejected.
	rejectedResult := make(chan error, 1)
	rejectedDone := make(chan struct{})

	t.Cleanup(func() {
		releaseWorker()
		<-rejectedDone
	})

	go func() {
		defer close(rejectedDone)

		rejectedResult <- server.Reload(rt1)
	}()

	select {
	case err := <-rejectedResult:
		if !errors.Is(err, runtime.ErrRuntimeNotReusable) {
			t.Fatalf(
				"Reload error = %v, want %v",
				err,
				runtime.ErrRuntimeNotReusable,
			)
		}

	case <-time.After(3 * time.Second):
		t.Fatal("reload blocked instead of rejecting retiring runtime")
	}

	if got := activeRuntimeForTest(server); got != rt2 {
		t.Fatal("retiring runtime replaced the active runtime")
	}

	if got := cancelCalls2.Load(); got != 0 {
		t.Fatalf("Runtime 2 finalized %d times, want 0", got)
	}

	if err := rt1.Discard(); !errors.Is(err, runtime.ErrRuntimeOwned) {
		t.Fatalf(
			"Discard error = %v, want %v",
			err,
			runtime.ErrRuntimeOwned,
		)
	}

	// Allow the original retirement operation to finish.
	releaseWorker()

	select {
	case err := <-reloadResult:
		if err != nil {
			t.Fatalf("initial reload failed: %v", err)
		}

	case <-time.After(3 * time.Second):
		t.Fatal("initial reload did not finish")
	}

	// Runtime 1 must remain non-reusable after transitioning
	// from retiring to retired.
	if err := server.Reload(rt1); !errors.Is(
		err,
		runtime.ErrRuntimeNotReusable,
	) {
		t.Fatalf(
			"Reload after retirement error = %v, want %v",
			err,
			runtime.ErrRuntimeNotReusable,
		)
	}

	if got := activeRuntimeForTest(server); got != rt2 {
		t.Fatal("active runtime changed after rejected reload")
	}

	if err := server.Shutdown(time.Second); err != nil {
		t.Fatalf("shut down server: %v", err)
	}

	if got := cancelCalls2.Load(); got != 1 {
		t.Fatalf("Runtime 2 finalized %d times, want 1", got)
	}
}
