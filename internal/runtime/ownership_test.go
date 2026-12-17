package runtime

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRuntimeClaim_FreshRuntime(t *testing.T) {
	resource := &trackingResource{}

	rt := NewRuntime(
		1, "", nil, nil, false, nil, resource,
	)

	owner, err := rt.Claim()
	if err != nil {
		t.Fatalf("claim fresh runtime: %v", err)
	}

	if owner == nil {
		t.Fatal("successful claim returned nil ownership")
	}

	t.Cleanup(owner.Retire)

	if owner.runtime != rt {
		t.Fatal("ownership refers to the wrong runtime")
	}

	if got := runtimeState(rt.state.Load()); got != runtimePublished {
		t.Fatalf("expected published state, got %v", got)
	}

	if got := resource.closeCalls.Load(); got != 0 {
		t.Fatalf("claim finalized resources: %d calls", got)
	}
}

func TestRuntimeClaim_RejectsDuplicateClaim(t *testing.T) {
	rt := NewRuntime(1, "", nil, nil, false, nil)

	owner, err := rt.Claim()
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}

	t.Cleanup(owner.Retire)

	duplicate, err := rt.Claim()

	if !errors.Is(err, ErrRuntimeAlreadyClaimed) {
		t.Fatalf(
			"expected ErrRuntimeAlreadyClaimed, got %v",
			err,
		)
	}

	if duplicate != nil {
		t.Fatal("duplicate claim returned ownership")
	}
}

func TestRuntimeClaim_RejectsDiscardedRuntime(t *testing.T) {
	rt := NewRuntime(1, "", nil, nil, false, nil)

	if err := rt.Discard(); err != nil {
		t.Fatalf("discard runtime: %v", err)
	}

	owner, err := rt.Claim()

	if !errors.Is(err, ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable, got %v",
			err,
		)
	}

	if owner != nil {
		t.Fatal("discarded runtime returned ownership")
	}

	if got := runtimeState(rt.state.Load()); got != runtimeDiscarded {
		t.Fatalf("expected discarded state, got %v", got)
	}
}

func TestRuntimeClaim_RejectsRetiredRuntime(t *testing.T) {
	rt := NewRuntime(1, "", nil, nil, false, nil)

	owner, err := rt.Claim()
	if err != nil {
		t.Fatalf("claim runtime: %v", err)
	}

	owner.Retire()

	duplicate, err := rt.Claim()

	if !errors.Is(err, ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable, got %v",
			err,
		)
	}

	if duplicate != nil {
		t.Fatal("retired runtime returned ownership")
	}

	if got := runtimeState(rt.state.Load()); got != runtimeRetired {
		t.Fatalf("expected retired state, got %v", got)
	}
}

func TestRuntimeDiscard_RejectsPublishedRuntime(t *testing.T) {
	var cancelCalls atomic.Int64

	resource := &trackingResource{}

	rt := NewRuntime(
		1, "", nil, nil, false,
		func() {
			cancelCalls.Add(1)
		},
		resource,
	)

	owner, err := rt.Claim()
	if err != nil {
		t.Fatalf("claim runtime: %v", err)
	}

	t.Cleanup(owner.Retire)

	if err := rt.Discard(); !errors.Is(err, ErrRuntimeOwned) {
		t.Fatalf("expected ErrRuntimeOwned, got %v", err)
	}

	if got := cancelCalls.Load(); got != 0 {
		t.Fatalf("discard cancelled published runtime: %d", got)
	}

	if got := resource.closeCalls.Load(); got != 0 {
		t.Fatalf("discard finalized published runtime: %d", got)
	}

	if got := runtimeState(rt.state.Load()); got != runtimePublished {
		t.Fatalf("expected published state, got %v", got)
	}

	owner.Retire()

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("expected one cancellation, got %d", got)
	}

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf("expected one finalization, got %d", got)
	}

	if err := rt.Discard(); !errors.Is(err, ErrRuntimeOwned) {
		t.Fatalf(
			"discard after retirement: expected ErrRuntimeOwned, got %v",
			err,
		)
	}
}

func TestRuntimeDiscard_RepeatedCallsAreIdempotent(t *testing.T) {
	var cancelCalls atomic.Int64

	resource := &trackingResource{}

	rt := NewRuntime(
		1, "", nil, nil, false,
		func() {
			cancelCalls.Add(1)
		},
		resource,
	)

	for i := 0; i < 10; i++ {
		if err := rt.Discard(); err != nil {
			t.Fatalf("discard iteration %d: %v", i, err)
		}
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("expected one cancellation, got %d", got)
	}

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf("expected one finalization, got %d", got)
	}

	if got := runtimeState(rt.state.Load()); got != runtimeDiscarded {
		t.Fatalf("expected discarded state, got %v", got)
	}
}

func TestRuntimeOwnership_RetireIsIdempotent(t *testing.T) {
	var cancelCalls atomic.Int64

	resource := &trackingResource{}

	rt := NewRuntime(
		1, "", nil, nil, false,
		func() {
			cancelCalls.Add(1)
		},
		resource,
	)

	owner, err := rt.Claim()
	if err != nil {
		t.Fatalf("claim runtime: %v", err)
	}

	for i := 0; i < 10; i++ {
		owner.Retire()
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("expected one cancellation, got %d", got)
	}

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf("expected one finalization, got %d", got)
	}

	if got := runtimeState(rt.state.Load()); got != runtimeRetired {
		t.Fatalf("expected retired state, got %v", got)
	}
}

func TestRuntimeOwnership_NilRuntime(t *testing.T) {
	var rt *Runtime

	owner, err := rt.Claim()

	if !errors.Is(err, ErrNilRuntime) {
		t.Fatalf("expected ErrNilRuntime, got %v", err)
	}

	if owner != nil {
		t.Fatal("nil runtime returned ownership")
	}

	if err := rt.Discard(); !errors.Is(err, ErrNilRuntime) {
		t.Fatalf("expected ErrNilRuntime, got %v", err)
	}
}

func TestRuntimeOwnership_EmptyCapability(t *testing.T) {
	var nilOwner *Ownership
	nilOwner.Retire()

	var emptyOwner Ownership
	emptyOwner.Retire()
}

func TestRuntimeClaim_ConcurrentClaimsHaveSingleWinner(
	t *testing.T,
) {
	const callers = 64

	resource := &trackingResource{}

	rt := NewRuntime(
		1, "", nil, nil, false, nil, resource,
	)

	type claimResult struct {
		owner *Ownership
		err   error
	}

	start := make(chan struct{})
	results := make(chan claimResult, callers)

	var wg sync.WaitGroup

	for i := 0; i < callers; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-start

			owner, err := rt.Claim()

			results <- claimResult{
				owner: owner,
				err:   err,
			}
		}()
	}

	close(start)

	wg.Wait()
	close(results)

	var winners []*Ownership
	var rejected int

	for result := range results {
		if result.err == nil {
			if result.owner == nil {
				t.Error("successful claim returned nil ownership")
				continue
			}

			winners = append(winners, result.owner)
			t.Cleanup(result.owner.Retire)

			continue
		}

		if result.owner != nil {
			t.Error("failed claim returned ownership")
		}

		if !errors.Is(
			result.err,
			ErrRuntimeAlreadyClaimed,
		) {
			t.Errorf("unexpected claim error: %v", result.err)
		}

		rejected++
	}

	if len(winners) != 1 {
		t.Fatalf("expected one winner, got %d", len(winners))
	}

	if rejected != callers-1 {
		t.Fatalf(
			"expected %d rejected claims, got %d",
			callers-1,
			rejected,
		)
	}

	if got := resource.closeCalls.Load(); got != 0 {
		t.Fatalf("claim finalized resources: %d", got)
	}

	winners[0].Retire()

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf("expected one finalization, got %d", got)
	}
}

func TestRuntimeClaim_RacesWithDiscard(t *testing.T) {
	const iterations = 100

	for i := 0; i < iterations; i++ {
		var cancelCalls atomic.Int64

		resource := &trackingResource{}

		rt := NewRuntime(
			uint64(i+1),
			"",
			nil,
			nil,
			false,
			func() {
				cancelCalls.Add(1)
			},
			resource,
		)

		type claimResult struct {
			owner *Ownership
			err   error
		}

		start := make(chan struct{})
		claimed := make(chan claimResult, 1)
		discarded := make(chan error, 1)

		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()

			<-start

			owner, err := rt.Claim()

			claimed <- claimResult{
				owner: owner,
				err:   err,
			}
		}()

		go func() {
			defer wg.Done()

			<-start

			discarded <- rt.Discard()
		}()

		close(start)

		wg.Wait()

		claim := <-claimed
		discardErr := <-discarded

		switch {
		case claim.err == nil:
			if claim.owner == nil {
				t.Fatalf(
					"iteration %d: successful claim returned nil ownership",
					i,
				)
			}

			if !errors.Is(discardErr, ErrRuntimeOwned) {
				claim.owner.Retire()

				t.Fatalf(
					"iteration %d: claim won but discard returned %v",
					i,
					discardErr,
				)
			}

			if got := resource.closeCalls.Load(); got != 0 {
				claim.owner.Retire()

				t.Fatalf(
					"iteration %d: discard finalized claimed runtime",
					i,
				)
			}

			claim.owner.Retire()

			if got := runtimeState(rt.state.Load()); got != runtimeRetired {
				t.Fatalf(
					"iteration %d: expected retired state, got %v",
					i,
					got,
				)
			}

		case discardErr == nil:
			if !errors.Is(claim.err, ErrRuntimeNotReusable) {
				t.Fatalf(
					"iteration %d: discard won but claim returned %v",
					i,
					claim.err,
				)
			}

			if claim.owner != nil {
				t.Fatalf(
					"iteration %d: discarded runtime returned ownership",
					i,
				)
			}

			if got := runtimeState(rt.state.Load()); got != runtimeDiscarded {
				t.Fatalf(
					"iteration %d: expected discarded state, got %v",
					i,
					got,
				)
			}

		default:
			t.Fatalf(
				"iteration %d: neither operation succeeded: claim=%v discard=%v",
				i,
				claim.err,
				discardErr,
			)
		}

		if got := cancelCalls.Load(); got != 1 {
			t.Fatalf(
				"iteration %d: expected one cancellation, got %d",
				i,
				got,
			)
		}

		if got := resource.closeCalls.Load(); got != 1 {
			t.Fatalf(
				"iteration %d: expected one finalization, got %d",
				i,
				got,
			)
		}
	}
}

func TestRuntimeClaim_RejectsRuntimeDuringDiscard(
	t *testing.T,
) {
	cancelled := make(chan struct{})
	resource := &trackingResource{}

	rt := NewRuntime(
		1, "", nil, nil, false,
		func() {
			close(cancelled)
		},
		resource,
	)

	rt.AddWorker()

	var releaseOnce sync.Once

	releaseWorker := func() {
		releaseOnce.Do(rt.DoneWorker)
	}

	done := make(chan struct{})
	var discardErr error

	go func() {
		defer close(done)
		discardErr = rt.Discard()
	}()

	defer func() {
		releaseWorker()
		<-done
	}()

	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("discard did not begin")
	}

	if got := runtimeState(rt.state.Load()); got != runtimeDiscarding {
		t.Fatalf("expected discarding state, got %v", got)
	}

	owner, err := rt.Claim()

	if !errors.Is(err, ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable, got %v",
			err,
		)
	}

	if owner != nil {
		t.Fatal("discarding runtime returned ownership")
	}

	if got := resource.closeCalls.Load(); got != 0 {
		t.Fatalf("resources finalized before worker drain: %d", got)
	}

	releaseWorker()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("discard did not complete")
	}

	if discardErr != nil {
		t.Fatalf("discard failed: %v", discardErr)
	}

	if got := runtimeState(rt.state.Load()); got != runtimeDiscarded {
		t.Fatalf("expected discarded state, got %v", got)
	}

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf("expected one finalization, got %d", got)
	}
}

func TestRuntimeClaim_RejectsRuntimeDuringRetirement(
	t *testing.T,
) {
	cancelled := make(chan struct{})
	resource := &trackingResource{}

	rt := NewRuntime(
		1, "", nil, nil, false,
		func() {
			close(cancelled)
		},
		resource,
	)

	owner, err := rt.Claim()
	if err != nil {
		t.Fatalf("claim runtime: %v", err)
	}

	rt.AddWorker()

	var releaseOnce sync.Once

	releaseWorker := func() {
		releaseOnce.Do(rt.DoneWorker)
	}

	done := make(chan struct{})

	go func() {
		defer close(done)
		owner.Retire()
	}()

	defer func() {
		releaseWorker()
		<-done
	}()

	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("retirement did not begin")
	}

	if got := runtimeState(rt.state.Load()); got != runtimeRetiring {
		t.Fatalf("expected retiring state, got %v", got)
	}

	duplicate, err := rt.Claim()

	if !errors.Is(err, ErrRuntimeNotReusable) {
		t.Fatalf(
			"expected ErrRuntimeNotReusable, got %v",
			err,
		)
	}

	if duplicate != nil {
		t.Fatal("retiring runtime returned ownership")
	}

	if err := rt.Discard(); !errors.Is(err, ErrRuntimeOwned) {
		t.Fatalf("expected ErrRuntimeOwned, got %v", err)
	}

	if got := resource.closeCalls.Load(); got != 0 {
		t.Fatalf("resources finalized before worker drain: %d", got)
	}

	releaseWorker()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("retirement did not complete")
	}

	if got := runtimeState(rt.state.Load()); got != runtimeRetired {
		t.Fatalf("expected retired state, got %v", got)
	}

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf("expected one finalization, got %d", got)
	}
}

func TestRuntimeOwnership_ConcurrentCleanup(
	t *testing.T,
) {
	tests := []struct {
		name          string
		activeState   runtimeState
		terminalState runtimeState
		prepare       func(*Runtime) (func() error, error)
	}{
		{
			name:          "discard",
			activeState:   runtimeDiscarding,
			terminalState: runtimeDiscarded,
			prepare: func(rt *Runtime) (func() error, error) {
				return rt.Discard, nil
			},
		},
		{
			name:          "retire",
			activeState:   runtimeRetiring,
			terminalState: runtimeRetired,
			prepare: func(rt *Runtime) (func() error, error) {
				owner, err := rt.Claim()
				if err != nil {
					return nil, err
				}

				return func() error {
					owner.Retire()
					return nil
				}, nil
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const callers = 16

			var cancelCalls atomic.Int64

			resource := &blockingResource{
				started: make(chan struct{}),
				release: make(chan struct{}),
			}

			rt := NewRuntime(
				1, "", nil, nil, false,
				func() {
					cancelCalls.Add(1)
				},
				resource,
			)

			cleanup, err := tc.prepare(rt)
			if err != nil {
				t.Fatalf("prepare cleanup: %v", err)
			}

			var releaseOnce sync.Once

			releaseResource := func() {
				releaseOnce.Do(func() {
					close(resource.release)
				})
			}

			type cleanupResult struct {
				err        error
				finalized  bool
				finalState runtimeState
			}

			var wg sync.WaitGroup

			started := make(chan struct{}, callers)
			returned := make(chan cleanupResult, callers)

			defer func() {
				releaseResource()
				wg.Wait()
			}()

			startCaller := func() {
				wg.Add(1)

				go func() {
					defer wg.Done()

					started <- struct{}{}

					err := cleanup()

					finalized := false

					select {
					case <-resource.release:
						finalized = true
					default:
					}

					returned <- cleanupResult{
						err:        err,
						finalized:  finalized,
						finalState: runtimeState(rt.state.Load()),
					}
				}()
			}

			// Start one caller and wait until it enters
			// the blocking resource finalizer.
			startCaller()

			select {
			case <-resource.started:
			case <-time.After(3 * time.Second):
				t.Fatal("resource finalization did not begin")
			}

			if got := runtimeState(rt.state.Load()); got != tc.activeState {
				t.Fatalf(
					"expected active cleanup state %v, got %v",
					tc.activeState,
					got,
				)
			}

			// Start additional callers while finalization
			// remains deliberately blocked.
			for i := 1; i < callers; i++ {
				startCaller()
			}

			startTimer := time.NewTimer(3 * time.Second)
			defer startTimer.Stop()

			for i := 0; i < callers; i++ {
				select {
				case <-started:
				case <-startTimer.C:
					t.Fatal("not all cleanup callers started")
				}
			}

			observationTimer := time.NewTimer(
				20 * time.Millisecond,
			)
			defer observationTimer.Stop()

			select {
			case result := <-returned:
				t.Fatalf(
					"cleanup returned before finalization completed: %+v",
					result,
				)

			case <-observationTimer.C:
			}

			if got := cancelCalls.Load(); got != 1 {
				t.Fatalf("expected one cancellation, got %d", got)
			}

			if got := resource.closeCalls.Load(); got != 1 {
				t.Fatalf(
					"expected one finalization attempt, got %d",
					got,
				)
			}

			releaseResource()

			completionTimer := time.NewTimer(3 * time.Second)
			defer completionTimer.Stop()

			for i := 0; i < callers; i++ {
				select {
				case result := <-returned:
					if result.err != nil {
						t.Errorf(
							"cleanup caller returned error: %v",
							result.err,
						)
					}

					if !result.finalized {
						t.Error(
							"cleanup caller returned before resource release",
						)
					}

					if result.finalState != tc.terminalState {
						t.Errorf(
							"cleanup returned in state %v; expected %v",
							result.finalState,
							tc.terminalState,
						)
					}

				case <-completionTimer.C:
					t.Fatal("cleanup callers did not complete")
				}
			}

			wg.Wait()

			if got := cancelCalls.Load(); got != 1 {
				t.Fatalf("expected one cancellation, got %d", got)
			}

			if got := resource.closeCalls.Load(); got != 1 {
				t.Fatalf("expected one finalization, got %d", got)
			}

			if got := runtimeState(rt.state.Load()); got != tc.terminalState {
				t.Fatalf(
					"expected terminal state %v, got %v",
					tc.terminalState,
					got,
				)
			}
		})
	}
}
