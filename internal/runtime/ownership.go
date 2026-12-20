package runtime

import (
	"errors"

	"torus-proxy/internal/observability"
)

type runtimeState uint32

const (
	runtimeFresh runtimeState = iota
	runtimePublished
	runtimeDiscarding
	runtimeDiscarded
	runtimeRetiring
	runtimeRetired
)

var (
	ErrNilRuntime = errors.New(
		"runtime must not be nil",
	)

	ErrRuntimeAlreadyClaimed = errors.New(
		"runtime ownership has already been claimed",
	)

	ErrRuntimeNotReusable = errors.New(
		"runtime is undergoing or has completed cleanup",
	)

	ErrRuntimeOwned = errors.New(
		"runtime is exclusively owned by its publisher",
	)
)

// Ownership represents exclusive retirement authority over a
// claimed runtime.
//
// A capability is issued only by a successful Runtime.Claim.
// Holding a Runtime pointer does not grant retirement authority.
//
// Multiple references to the same capability may retire the
// runtime concurrently. Cleanup remains exactly-once.
type Ownership struct {
	runtime *Runtime
}

// Claim transfers exclusive ownership of a freshly constructed
// runtime to its publisher.
//
// A runtime may be claimed at most once. Claim rejects runtimes
// that are already claimed, undergoing cleanup, or retired.
//
// Claim and Discard compete atomically for the transition out of
// the fresh state. Exactly one operation can succeed.
//
// After a successful claim, the caller is responsible for
// publishing and eventually retiring the runtime.
func (r *Runtime) Claim() (*Ownership, error) {
	if r == nil {
		return nil, ErrNilRuntime
	}

	if r.state.CompareAndSwap(
		uint32(runtimeFresh),
		uint32(runtimePublished),
	) {
		if len(r.backendURLs) != 0 || len(r.routePaths) != 0 {
			releaseBackends := observability.RetainBackendMetrics(r.backendURLs)
			releaseRoutes := observability.RetainRouteMetrics(r.routePaths)
			r.releaseMetrics = func() {
				releaseRoutes()
				releaseBackends()
			}
		}
		return &Ownership{
			runtime: r,
		}, nil
	}

	switch runtimeState(r.state.Load()) {
	case runtimePublished:
		return nil, ErrRuntimeAlreadyClaimed

	default:
		return nil, ErrRuntimeNotReusable
	}
}

// Discard releases a runtime that has never been claimed.
//
// The caller must prevent new request admission and independent
// worker registration before discarding the runtime.
//
// Concurrent Discard callers wait for the same cleanup operation.
// Repeated calls after successful disposal return nil.
//
// A claimed runtime cannot be discarded, including while it is
// retiring or after retirement has completed.
func (r *Runtime) Discard() error {
	if r == nil {
		return ErrNilRuntime
	}

	for {
		switch runtimeState(r.state.Load()) {
		case runtimeFresh:
			if !r.state.CompareAndSwap(
				uint32(runtimeFresh),
				uint32(runtimeDiscarding),
			) {
				continue
			}

			r.finalize()

			r.state.Store(uint32(runtimeDiscarded))

			return nil

		case runtimeDiscarding:
			// Join the existing finalization operation.
			r.finalize()

			r.state.Store(uint32(runtimeDiscarded))

			return nil

		case runtimeDiscarded:
			return nil

		case runtimePublished,
			runtimeRetiring,
			runtimeRetired:

			return ErrRuntimeOwned

		default:
			return ErrRuntimeNotReusable
		}
	}
}

// Retire releases a claimed runtime through its ownership
// capability.
//
// The publisher must prevent new request admission and
// independent worker registration before invoking Retire.
//
// Concurrent callers wait for the same cleanup operation.
// Repeated calls after retirement are harmless.
func (o *Ownership) Retire() {
	if o == nil || o.runtime == nil {
		return
	}

	r := o.runtime

	for {
		switch runtimeState(r.state.Load()) {
		case runtimePublished:
			if !r.state.CompareAndSwap(
				uint32(runtimePublished),
				uint32(runtimeRetiring),
			) {
				continue
			}

			r.finalize()

			r.state.Store(uint32(runtimeRetired))

			return

		case runtimeRetiring:
			// Join the existing finalization operation.
			r.finalize()

			r.state.Store(uint32(runtimeRetired))

			return

		case runtimeRetired:
			return

		default:
			// A valid ownership capability cannot refer to
			// an unpublished or discarded runtime.
			return
		}
	}
}
