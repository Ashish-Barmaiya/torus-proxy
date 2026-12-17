package runtime

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type trackingResource struct {
	closeCalls atomic.Int64
}

func (r *trackingResource) CloseIdleConnections() {
	r.closeCalls.Add(1)
}

type blockingResource struct {
	closeCalls atomic.Int64
	started    chan struct{}
	release    chan struct{}
}

func (r *blockingResource) CloseIdleConnections() {
	r.closeCalls.Add(1)
	close(r.started)
	<-r.release
}

func TestRuntimeDiscard_FinalizesOwnedResources(t *testing.T) {
	var cancelCalls atomic.Int64

	first := &trackingResource{}
	second := &trackingResource{}

	rt := NewRuntime(
		1,
		"",
		nil,
		nil,
		false,
		func() {
			cancelCalls.Add(1)
		},
		first,
		second,
	)

	if err := rt.Discard(); err != nil {
		t.Fatalf("discard runtime: %v", err)
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf(
			"expected one cancellation, got %d",
			got,
		)
	}

	if got := first.closeCalls.Load(); got != 1 {
		t.Fatalf(
			"expected first resource to close once, got %d",
			got,
		)
	}

	if got := second.closeCalls.Load(); got != 1 {
		t.Fatalf(
			"expected second resource to close once, got %d",
			got,
		)
	}
}

func TestRuntimeDiscard_RepeatedCallsFinalizeResourcesOnce(t *testing.T) {
	var cancelCalls atomic.Int64

	resource := &trackingResource{}

	rt := NewRuntime(
		1,
		"",
		nil,
		nil,
		false,
		func() {
			cancelCalls.Add(1)
		},
		resource,
	)

	for i := 0; i < 10; i++ {
		if err := rt.Discard(); err != nil {
			t.Fatalf("Discard call %d: %v", i+1, err)
		}
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf(
			"expected exactly one cancellation, got %d",
			got,
		)
	}

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf(
			"expected exactly one resource finalization, got %d",
			got,
		)
	}
}

func TestRuntimeRetire_WaitsForRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cancelled := make(chan struct{})
		retireDone := make(chan struct{})

		resource := &trackingResource{}

		rt := NewRuntime(
			1,
			"",
			nil,
			nil,
			false,
			func() {
				close(cancelled)
			},
			resource,
		)

		owner, err := rt.Claim()
		if err != nil {
			t.Fatalf("claim runtime: %v", err)
		}

		rt.AcquireRequest()

		var releaseOnce sync.Once

		releaseRequest := func() {
			releaseOnce.Do(rt.ReleaseRequest)
		}

		defer releaseRequest()

		go func() {
			owner.Retire()
			close(retireDone)
		}()

		synctest.Wait()

		select {
		case <-cancelled:
		default:
			t.Fatal("runtime cancellation did not occur")
		}

		if got := resource.closeCalls.Load(); got != 0 {
			t.Fatalf(
				"resource finalized with an active request: %d",
				got,
			)
		}

		select {
		case <-retireDone:
			t.Fatal("Retire returned with an active request")
		default:
		}

		releaseRequest()

		synctest.Wait()

		select {
		case <-retireDone:
		default:
			t.Fatal("Retire did not return after request completion")
		}

		if got := resource.closeCalls.Load(); got != 1 {
			t.Fatalf(
				"expected one resource finalization, got %d",
				got,
			)
		}
	})
}

func TestRuntimeRetire_WaitsForWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cancelled := make(chan struct{})
		retireDone := make(chan struct{})

		resource := &trackingResource{}

		rt := NewRuntime(
			1,
			"",
			nil,
			nil,
			false,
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

		defer releaseWorker()

		go func() {
			owner.Retire()
			close(retireDone)
		}()

		synctest.Wait()

		select {
		case <-cancelled:
		default:
			t.Fatal("runtime cancellation did not occur")
		}

		if got := resource.closeCalls.Load(); got != 0 {
			t.Fatalf(
				"resource finalized with an active worker: %d",
				got,
			)
		}

		select {
		case <-retireDone:
			t.Fatal("Retire returned with an active worker")
		default:
		}

		releaseWorker()

		synctest.Wait()

		select {
		case <-retireDone:
		default:
			t.Fatal("Retire did not return after worker completion")
		}

		if got := resource.closeCalls.Load(); got != 1 {
			t.Fatalf(
				"expected one resource finalization, got %d",
				got,
			)
		}
	})
}

func TestRuntimeRetire_ConcurrentCallersWaitForDraining(
	t *testing.T,
) {
	const callers = 16

	var cancelCalls atomic.Int64

	cancelled := make(chan struct{})
	started := make(chan struct{}, callers)
	returned := make(chan struct{}, callers)

	resource := &trackingResource{}

	rt := NewRuntime(
		1,
		"",
		nil,
		nil,
		false,
		func() {
			if cancelCalls.Add(1) == 1 {
				close(cancelled)
			}
		},
		resource,
	)

	owner, err := rt.Claim()
	if err != nil {
		t.Fatalf("claim runtime: %v", err)
	}

	rt.AcquireRequest()
	rt.AddWorker()

	var requestReleaseOnce sync.Once
	var workerReleaseOnce sync.Once

	releaseRequest := func() {
		requestReleaseOnce.Do(rt.ReleaseRequest)
	}

	releaseWorker := func() {
		workerReleaseOnce.Do(rt.DoneWorker)
	}

	var callersWG sync.WaitGroup

	// Ensure registered work is released even if an
	// assertion fails.
	defer func() {
		releaseRequest()
		releaseWorker()
		callersWG.Wait()
	}()

	startCaller := func() {
		callersWG.Add(1)

		go func() {
			defer callersWG.Done()

			started <- struct{}{}

			owner.Retire()

			returned <- struct{}{}
		}()
	}

	// Establish an active retirement operation before
	// introducing concurrent Retire callers.
	startCaller()

	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("runtime cancellation did not occur")
	}

	// The first caller is now executing retirement.
	// Its request and worker registrations remain active.
	for i := 1; i < callers; i++ {
		startCaller()
	}

	// Wait until every caller has reached the Retire
	// invocation boundary.
	startTimer := time.NewTimer(3 * time.Second)
	defer startTimer.Stop()

	for i := 0; i < callers; i++ {
		select {
		case <-started:
		case <-startTimer.C:
			t.Fatalf(
				"only %d of %d Retire callers started",
				i,
				callers,
			)
		}
	}

	assertBlocked := func(stage string) {
		t.Helper()

		timer := time.NewTimer(20 * time.Millisecond)
		defer timer.Stop()

		select {
		case <-returned:
			t.Fatalf(
				"Retire returned prematurely during %s",
				stage,
			)
		case <-timer.C:
		}

		if got := cancelCalls.Load(); got != 1 {
			t.Fatalf(
				"%s: expected one cancellation, got %d",
				stage,
				got,
			)
		}

		if got := resource.closeCalls.Load(); got != 0 {
			t.Fatalf(
				"%s: resource finalized prematurely: %d",
				stage,
				got,
			)
		}
	}

	// Both a request and a worker remain registered.
	assertBlocked("request and worker draining")

	// Completing requests alone must not permit retirement.
	releaseRequest()

	assertBlocked("worker draining")

	// All registered work has now completed.
	releaseWorker()

	completionTimer := time.NewTimer(3 * time.Second)
	defer completionTimer.Stop()

	for i := 0; i < callers; i++ {
		select {
		case <-returned:
		case <-completionTimer.C:
			t.Fatalf(
				"only %d of %d Retire callers completed",
				i,
				callers,
			)
		}
	}

	callersWG.Wait()

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf(
			"expected exactly one cancellation, got %d",
			got,
		)
	}

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf(
			"expected exactly one resource finalization, got %d",
			got,
		)
	}
}

func TestRuntimeRetire_ConcurrentCallersWaitForFinalization(
	t *testing.T,
) {
	const callers = 16

	var cancelCalls atomic.Int64

	started := make(chan struct{}, callers)
	returned := make(chan struct{}, callers)

	resource := &blockingResource{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}

	rt := NewRuntime(
		1,
		"",
		nil,
		nil,
		false,
		func() {
			cancelCalls.Add(1)
		},
		resource,
	)

	owner, err := rt.Claim()
	if err != nil {
		t.Fatalf("claim runtime: %v", err)
	}

	var releaseOnce sync.Once

	releaseResource := func() {
		releaseOnce.Do(func() {
			close(resource.release)
		})
	}

	var callersWG sync.WaitGroup

	defer func() {
		releaseResource()
		callersWG.Wait()
	}()

	startCaller := func() {
		callersWG.Add(1)

		go func() {
			defer callersWG.Done()

			started <- struct{}{}

			owner.Retire()

			returned <- struct{}{}
		}()
	}

	// Establish an active retirement operation and wait
	// until resource finalization has actually started.
	startCaller()

	select {
	case <-resource.started:
	case <-time.After(3 * time.Second):
		t.Fatal("resource finalization did not start")
	}

	// Resource finalization remains deliberately blocked.
	for i := 1; i < callers; i++ {
		startCaller()
	}

	startTimer := time.NewTimer(3 * time.Second)
	defer startTimer.Stop()

	for i := 0; i < callers; i++ {
		select {
		case <-started:
		case <-startTimer.C:
			t.Fatalf(
				"only %d of %d Retire callers started",
				i,
				callers,
			)
		}
	}

	// No Retire caller may return while resource
	// finalization is still in progress.
	observationTimer := time.NewTimer(
		20 * time.Millisecond,
	)
	defer observationTimer.Stop()

	select {
	case <-returned:
		t.Fatal("Retire returned during resource finalization")
	case <-observationTimer.C:
	}

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf(
			"expected one cancellation, got %d",
			got,
		)
	}

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf(
			"expected one finalization attempt, got %d",
			got,
		)
	}

	// Allow resource finalization to complete.
	releaseResource()

	completionTimer := time.NewTimer(3 * time.Second)
	defer completionTimer.Stop()

	for i := 0; i < callers; i++ {
		select {
		case <-returned:
		case <-completionTimer.C:
			t.Fatalf(
				"only %d of %d Retire callers completed",
				i,
				callers,
			)
		}
	}

	callersWG.Wait()

	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf(
			"expected exactly one cancellation, got %d",
			got,
		)
	}

	if got := resource.closeCalls.Load(); got != 1 {
		t.Fatalf(
			"expected exactly one finalization, got %d",
			got,
		)
	}
}

func TestNewRuntime_CopiesOwnedResourceRegistry(t *testing.T) {
	original := &trackingResource{}
	replacement := &trackingResource{}

	resources := []IdleConnectionCloser{
		original,
	}

	rt := NewRuntime(
		1,
		"",
		nil,
		nil,
		false,
		nil,
		resources...,
	)

	// Mutating the caller's slice must not modify runtime ownership.
	resources[0] = replacement

	if err := rt.Discard(); err != nil {
		t.Fatalf("discard runtime: %v", err)
	}

	if got := original.closeCalls.Load(); got != 1 {
		t.Fatalf(
			"expected original resource to close once, got %d",
			got,
		)
	}

	if got := replacement.closeCalls.Load(); got != 0 {
		t.Fatalf(
			"runtime finalized an unowned resource: %d",
			got,
		)
	}
}

func TestRuntimeDiscard_WithoutOwnedResources(t *testing.T) {
	rt := NewRuntime(
		1,
		"",
		nil,
		nil,
		false,
		nil,
	)

	for i := 0; i < 2; i++ {
		if err := rt.Discard(); err != nil {
			t.Fatalf("Discard call %d: %v", i+1, err)
		}
	}
}
