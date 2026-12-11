package runtime

import (
	"context"
	"crypto/tls"
	"sync"
	"sync/atomic"
	"torus-proxy/internal/routing"
)

var nextGeneration atomic.Uint64

func ResetGenerationForTesting() {
	nextGeneration.Store(0)
}

// IdleConnectionCloser represents an owned resource whose idle
// network connections can be released during runtime retirement.
type IdleConnectionCloser interface {
	CloseIdleConnections()
}

type Runtime struct {
	Generation           uint64
	Addr                 string
	Router               *routing.Router
	TLSConfig            *tls.Config
	ObservabilityEnabled bool

	cancel context.CancelFunc

	requestWG sync.WaitGroup
	workerWG  sync.WaitGroup

	// Resources exclusively owned by this runtime generation.
	// The resource registry must not be modified after publication.
	ownedResources []IdleConnectionCloser

	// Serializes retirement and ensures that concurrent Stop callers
	// wait for the same retirement operation to complete.
	stopOnce sync.Once
}

// NewRuntime constructs a runtime generation.
//
// Ownership of the supplied resources transfers to the runtime.
// Resources must not be shared with other runtime generations,
// registered more than once, or contain nil values.
//
// The caller must ensure that the runtime is fully constructed
// before publishing it.
func NewRuntime(
	generation uint64,
	addr string,
	router *routing.Router,
	tlsConfig *tls.Config,
	observabilityEnabled bool,
	cancel context.CancelFunc,
	resources ...IdleConnectionCloser,
) *Runtime {
	return &Runtime{
		Generation:           generation,
		Addr:                 addr,
		Router:               router,
		TLSConfig:            tlsConfig,
		ObservabilityEnabled: observabilityEnabled,
		cancel:               cancel,
		ownedResources: append(
			[]IdleConnectionCloser(nil),
			resources...,
		),
	}
}

func (r *Runtime) AcquireRequest() {
	r.requestWG.Add(1)
}

func (r *Runtime) ReleaseRequest() {
	r.requestWG.Done()
}

func (r *Runtime) AddWorker() {
	r.workerWG.Add(1)
}

func (r *Runtime) DoneWorker() {
	r.workerWG.Done()
}

// Stop retires the runtime and releases its owned resources.
//
// Before calling Stop, the owner must prevent new request admission
// and independent worker registration.
//
// Existing workers may transfer their registration to replacement
// workers, provided the worker count cannot reach zero during
// that transfer.
//
// Concurrent callers wait for the same retirement operation.
// Cancellation and resource finalization execute exactly once.
func (r *Runtime) Stop() {
	r.stopOnce.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}

		r.requestWG.Wait()
		r.workerWG.Wait()

		for _, resource := range r.ownedResources {
			resource.CloseIdleConnections()
		}
	})
}
