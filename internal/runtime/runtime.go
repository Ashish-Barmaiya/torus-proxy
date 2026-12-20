package runtime

import (
	"context"
	"crypto/tls"
	"net/http"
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

	metrics        http.Handler
	backendURLs    map[string]struct{}
	routePaths     map[string]struct{}
	releaseMetrics func()

	cancel context.CancelFunc

	requestWG sync.WaitGroup
	workerWG  sync.WaitGroup

	// Resources exclusively owned by this runtime generation.
	// The resource registry must not be modified after publication.
	ownedResources []IdleConnectionCloser

	// Tracks the irreversible publication and retirement lifecycle.
	// The zero value represents a freshly constructed runtime.
	state atomic.Uint32

	// Serializes resource finalization and ensures that concurrent
	// authorized cleanup callers wait for the same operation.
	stopOnce sync.Once
}

// NewRuntime constructs a runtime generation.
//
// Ownership of the supplied resources transfers to the runtime.
// Resources must not be shared with other runtime generations,
// registered more than once, or contain nil values.
//
// The caller must ensure that the runtime is fully constructed
// before claiming or publishing it.
//
// A Runtime must not be copied after construction.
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

// finalize cancels runtime workers, drains registered requests and
// workers, and releases all owned resources.
//
// The authorized caller must prevent new request admission and
// independent worker registration before invoking finalize.
//
// Existing workers may transfer their registration to replacement
// workers, provided the worker count cannot reach zero during
// that transfer.
//
// Cancellation and resource finalization execute exactly once.
// Concurrent callers wait for the same finalization operation.
func (r *Runtime) finalize() {
	r.stopOnce.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}

		r.requestWG.Wait()
		r.workerWG.Wait()
		if r.releaseMetrics != nil {
			r.releaseMetrics()
		}

		for _, resource := range r.ownedResources {
			resource.CloseIdleConnections()
		}
	})
}
