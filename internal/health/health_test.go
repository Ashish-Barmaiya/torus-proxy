package health_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"torus-proxy/internal/health"
)

var testLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestHTTPChecker_Healthy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	checker := &health.HTTPChecker{
		URL:    srv.URL,
		Client: srv.Client(),
		Path:   "/health",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := checker.Check(ctx)
	if err != nil {
		t.Fatalf("expected healthy, got error: %v", err)
	}
}

func TestHTTPChecker_Unhealthy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	checker := &health.HTTPChecker{
		URL:    srv.URL,
		Client: srv.Client(),
		Path:   "/health",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := checker.Check(ctx)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

type probeFunc func(context.Context) error

func (f probeFunc) Check(ctx context.Context) error { return f(ctx) }
func (probeFunc) Target() string                    { return "test-backend" }

type workerCounts struct {
	added atomic.Int32
	done  atomic.Int32
}

func (w *workerCounts) AddWorker()  { w.added.Add(1) }
func (w *workerCounts) DoneWorker() { w.done.Add(1) }

const (
	probeInterval = 10 * time.Second
	probeTimeout  = time.Second
)

// All callers run inside synctest.Test. Wait for the worker to install its
// ticker before advancing virtual time, then join it on every test exit.
func startTestProber(
	t *testing.T,
	check probeFunc,
	healthy, unhealthy func(),
	logger *slog.Logger,
) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := new(workerCounts)
	stop := func() {
		t.Helper()
		cancel()
		synctest.Wait()
		if added, done := w.added.Load(), w.done.Load(); added != 1 || done != 1 {
			t.Errorf("worker registrations = %d, completions = %d, want 1 each", added, done)
		}
	}
	health.StartProber(ctx, w, check, probeInterval, probeTimeout, healthy, unhealthy, logger)
	synctest.Wait()
	return stop
}

func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func TestStartProber_Lifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checks int
		var mu sync.Mutex
		var results string
		record := func(event string) {
			mu.Lock()
			results += event
			mu.Unlock()
		}

		stop := startTestProber(t, func(context.Context) error {
			checks++
			if checks == 2 {
				return errors.New("connection refused")
			}
			return nil
		}, func() { record("H") }, func() { record("U") }, testLogger)
		defer stop()

		for _, want := range []string{"H", "HU", "HUH"} {
			advance(probeInterval)
			mu.Lock()
			got := results
			mu.Unlock()
			if got != want {
				t.Fatalf("callback history = %q, want %q", got, want)
			}
		}
	})
}

func TestStartProber_CancelBeforeFirstTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		stop := startTestProber(t, func(context.Context) error {
			calls++
			return nil
		}, func() {}, func() {}, testLogger)
		stop()
		advance(2 * probeInterval)
		if calls != 0 {
			t.Fatalf("checks after cancellation = %d", calls)
		}
	})
}

func TestStartProber_CancelDuringCheck(t *testing.T) {
	for _, result := range []string{"error", "success"} {
		t.Run(result, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var checks, callbacks int
				record := func() { callbacks++ }
				stop := startTestProber(t, func(ctx context.Context) error {
					checks++
					<-ctx.Done()
					if result == "success" {
						return nil
					}
					return ctx.Err()
				}, record, record, testLogger)

				advance(probeInterval)
				stop()
				if checks != 1 || callbacks != 0 {
					t.Fatalf("checks = %d, callbacks = %d, want 1 and 0", checks, callbacks)
				}
			})
		})
	}
}

func TestStartProber_ProbeDeadlineCountsAsFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var healthy, unhealthy int
		stop := startTestProber(t, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}, func() { healthy++ }, func() { unhealthy++ }, testLogger)
		defer stop()
		advance(probeInterval + probeTimeout)
		if healthy != 0 || unhealthy != 1 {
			t.Fatalf("healthy = %d, unhealthy = %d, want 0 and 1", healthy, unhealthy)
		}
	})
}

func TestStartProber_CancelDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		var probe context.Context
		stop := startTestProber(t, func(ctx context.Context) error {
			calls++
			probe = ctx
			panic("checker failure")
		}, func() {}, func() {}, testLogger)
		advance(probeInterval)
		// Inspect before parent cancellation or the probe's own deadline.
		if probe == nil || probe.Err() != context.Canceled {
			t.Error("panic did not immediately cancel the probe context")
		}
		stop()
		advance(3 * probeInterval)
		if calls != 1 {
			t.Fatalf("probe count = %d, want 1", calls)
		}
	})
}

// Only error-level panic reports fail. Ordinary health logging still works.
type failingRecoveryHandler struct {
	slog.Handler
	faults atomic.Int32
}

func (h *failingRecoveryHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		h.faults.Add(1)
		panic("logging failed during recovery")
	}
	return h.Handler.Handle(ctx, r)
}

func TestStartProber_Recovery(t *testing.T) {
	for _, source := range []string{"checker", "healthy", "unhealthy", "recovery_log"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logger := testLogger
				handler := &failingRecoveryHandler{Handler: testLogger.Handler()}
				if source == "recovery_log" {
					logger = slog.New(handler)
				}

				var attempts, panics, successes atomic.Int32
				fail := func() {
					panics.Add(1)
					panic(source)
				}
				stop := startTestProber(t, func(context.Context) error {
					if attempts.Add(1) <= 2 {
						switch source {
						case "checker", "recovery_log":
							fail()
						case "unhealthy":
							return errors.New("probe failed")
						}
					}
					return nil
				}, func() {
					if source == "healthy" && attempts.Load() <= 2 {
						fail()
					}
					successes.Add(1)
				}, fail, logger)
				defer stop()

				advance(probeInterval)
				for i := int32(1); i <= 2; i++ {
					a, p, completed := attempts.Load(), panics.Load(), successes.Load()
					if a != i || p != i || completed != 0 {
						t.Fatalf("attempts=%d panics=%d successes=%d at failure %d", a, p, completed, i)
					}
					advance(2 * time.Second)
					if attempts.Load() != i {
						t.Fatal("probe ran during restart delay")
					}
					advance(probeInterval)
				}
				a, completed := attempts.Load(), successes.Load()
				if a != 3 || completed != 1 {
					t.Fatalf("attempts = %d, successes = %d, want 3 and 1", a, completed)
				}
				if source == "recovery_log" && handler.faults.Load() != 2 {
					t.Fatalf("recovery logging panics = %d, want 2", handler.faults.Load())
				}
			})
		})
	}
}
