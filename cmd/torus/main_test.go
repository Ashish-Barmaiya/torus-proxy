package main

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"torus-proxy/internal/proxy"
)

func TestRunFlags(t *testing.T) {
	if got := run([]string{"-help"}, io.Discard, io.Discard); got != 0 {
		t.Fatalf("help exit code = %d, want 0", got)
	}
	if got := run([]string{"-unknown"}, io.Discard, io.Discard); got != 2 {
		t.Fatalf("invalid flag exit code = %d, want 2", got)
	}
}

func TestWithTracingInitializationFailure(t *testing.T) {
	failure := errors.New("exporter failed")
	err := withTracing(context.Background(), func(context.Context) (func(context.Context) error, error) {
		return nil, failure
	}, func(context.Context) error {
		t.Fatal("application started after tracing initialization failed")
		return nil
	})
	if !errors.Is(err, failure) {
		t.Fatalf("lost initialization error: %v", err)
	}
}

func TestWithTracingCleanup(t *testing.T) {
	appFailure := errors.New("application failed")
	flushFailure := errors.New("exporter shutdown failed")
	for _, tc := range []struct {
		name  string
		app   error
		flush error
	}{
		{"clean", nil, nil},
		{"application", appFailure, nil},
		{"tracing", nil, flushFailure},
		{"both", appFailure, flushFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			initialize := func(context.Context) (func(context.Context) error, error) {
				return func(flushCtx context.Context) error {
					calls++
					if ctx.Err() == nil || flushCtx.Err() != nil {
						t.Error("expected cancelled application and live flush context")
					}
					if deadline, ok := flushCtx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
						t.Error("missing or excessive flush deadline")
					}
					return tc.flush
				}, nil
			}
			err := withTracing(ctx, initialize, func(context.Context) error {
				cancel()
				return tc.app
			})
			if calls != 1 || (err == nil) != (tc.app == nil && tc.flush == nil) ||
				errors.Is(err, appFailure) != (tc.app != nil) ||
				errors.Is(err, flushFailure) != (tc.flush != nil) {
				t.Fatalf("shutdown calls = %d, result = %v", calls, err)
			}
		})
	}
}

func TestSuperviseActiveReload(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	drain := make(chan struct{})
	release := make(chan struct{})
	joined := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- supervise(ctx, func() error {
			<-drain
			return nil
		}, func(ctx context.Context) error {
			cancel()
			<-ctx.Done()
			<-drain
			<-release
			close(joined)
			return nil
		}, func(timeout time.Duration) error {
			if timeout != 25*time.Second {
				t.Errorf("shutdown timeout = %v", timeout)
			}
			close(drain)
			return nil
		})
	}()
	select {
	case <-drain:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown blocked behind active reload")
	}
	select {
	case <-done:
		t.Fatal("returned before watcher finished")
	default:
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-joined:
		default:
			t.Fatal("watcher still running")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not return")
	}
}

func TestSupervisePreservesFailures(t *testing.T) {
	serveErr := errors.New("listener failed")
	watchErr := errors.New("watch failed")
	shutdownErr := errors.New("close failed")
	for _, first := range []string{"server", "watcher", "signal"} {
		t.Run(first, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			drain := make(chan struct{})
			err := supervise(ctx, func() error {
				if first == "signal" {
					cancel()
				}
				if first != "server" {
					<-drain
				}
				return serveErr
			}, func(ctx context.Context) error {
				if first != "watcher" {
					<-ctx.Done()
				}
				return watchErr
			}, func(time.Duration) error {
				close(drain)
				return shutdownErr
			})
			for _, want := range []error{serveErr, watchErr, shutdownErr} {
				if !errors.Is(err, want) {
					t.Fatalf("missing %v in %v", want, err)
				}
			}
		})
	}
}

func TestSuperviseUnexpectedExit(t *testing.T) {
	for _, first := range []string{"server", "watcher"} {
		t.Run(first, func(t *testing.T) {
			drain := make(chan struct{})
			err := supervise(context.Background(), func() error {
				if first != "server" {
					<-drain
				}
				return nil
			}, func(ctx context.Context) error {
				if first != "watcher" {
					<-ctx.Done()
				}
				return nil
			}, func(time.Duration) error {
				close(drain)
				return nil
			})
			if err == nil {
				t.Fatalf("unexpected %s exit went unreported", first)
			}
		})
	}
}

func TestSuperviseShutdownBeforeStart(t *testing.T) {
	for _, startErr := range []error{proxy.ErrServerStopped, proxy.ErrServerShuttingDown} {
		ctx, cancel := context.WithCancel(context.Background())
		drain := make(chan struct{})
		err := supervise(ctx, func() error {
			<-drain
			return startErr
		}, func(ctx context.Context) error {
			cancel()
			<-ctx.Done()
			return nil
		}, func(time.Duration) error {
			close(drain)
			return nil
		})
		cancel()
		if err != nil {
			t.Fatalf("shutdown racing startup: %v", err)
		}
	}
}
