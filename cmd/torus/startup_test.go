package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"

	"torus-proxy/internal/proxy"
	"torus-proxy/internal/routing"
	"torus-proxy/internal/runtime"
)

func TestWithTracingStartupCancellation(t *testing.T) {
	failure := errors.New("exporter failure")
	for _, tc := range []struct {
		name       string
		before     bool
		cancelInit bool
		initErr    error
		flushErr   error
		wantCancel bool
		wantFail   bool
	}{
		{name: "before", before: true},
		{name: "during", cancelInit: true, initErr: context.Canceled},
		{name: "after_success", cancelInit: true},
		{name: "flush_failure", cancelInit: true, flushErr: failure, wantFail: true},
		{name: "independent_cancel", initErr: context.Canceled, wantCancel: true},
		{
			name:       "concurrent_failure",
			cancelInit: true,
			initErr:    errors.Join(context.Canceled, failure),
			wantCancel: true,
			wantFail:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.before {
				cancel()
			}
			initialized, flushed := 0, 0
			err := withTracing(ctx, func(context.Context) (func(context.Context) error, error) {
				initialized++
				if tc.cancelInit {
					cancel()
				}
				if tc.initErr != nil {
					return nil, tc.initErr
				}
				return func(flushCtx context.Context) error {
					flushed++
					if flushCtx.Err() != nil {
						t.Error("cleanup inherited startup cancellation")
					}
					return tc.flushErr
				}, nil
			}, func(context.Context) error {
				t.Fatal("application started after cancellation or initialization failure")
				return nil
			})
			if errors.Is(err, context.Canceled) != tc.wantCancel ||
				errors.Is(err, failure) != tc.wantFail ||
				(err != nil) != (tc.wantCancel || tc.wantFail) {
				t.Fatalf("unexpected startup result: %v", err)
			}
			wantInit, wantFlush := 1, 0
			if tc.before {
				wantInit = 0
			} else if tc.initErr == nil {
				wantFlush = 1
			}
			if initialized != wantInit || flushed != wantFlush {
				t.Fatalf("initialize/flush = %d/%d, want %d/%d", initialized, flushed, wantInit, wantFlush)
			}
		})
	}
}

func TestServeApplicationStartup(t *testing.T) {
	for _, scenario := range []string{"cancel_before_start", "listen_failure", "ready", "watch_failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			addr := "127.0.0.1:0"
			if scenario == "listen_failure" {
				addr = "127.0.0.1:65536"
			}
			var retired atomic.Int32
			rt := runtime.NewRuntime(1, addr, routing.NewRouter(), nil, false, func() {
				retired.Add(1)
			})
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			server, err := proxy.NewServer(rt, logger)
			if err != nil {
				t.Fatal(errors.Join(err, rt.Discard()))
			}
			if scenario == "cancel_before_start" {
				cancel()
			}

			watchFailure := errors.New("watch registration failed")
			var watches atomic.Int32
			err = serveApplication(ctx, server, addr, func(watchCtx context.Context) error {
				watches.Add(1)
				if scenario == "watch_failure" {
					return watchFailure
				}
				cancel()
				<-watchCtx.Done()
				return nil
			})

			bound, startupErr := server.WaitStarted()
			wantWatches := int32(0)
			switch scenario {
			case "cancel_before_start":
				if err != nil || !errors.Is(startupErr, proxy.ErrServerStopped) {
					t.Fatalf("early shutdown: result=%v startup=%v", err, startupErr)
				}
			case "listen_failure":
				if startupErr == nil || !errors.Is(err, startupErr) {
					t.Fatalf("listener failure lost: result=%v startup=%v", err, startupErr)
				}
			default:
				wantWatches = 1
				_, port, splitErr := net.SplitHostPort(bound)
				if startupErr != nil || splitErr != nil || port == "" || port == "0" {
					t.Fatalf("invalid startup result: addr=%q err=%v", bound, startupErr)
				}
				if scenario == "ready" && err != nil {
					t.Fatalf("shutdown after startup: %v", err)
				}
				if scenario == "watch_failure" && !errors.Is(err, watchFailure) {
					t.Fatalf("watcher failure lost: %v", err)
				}
			}
			if got := watches.Load(); got != wantWatches {
				t.Fatalf("watch calls = %d, want %d", got, wantWatches)
			}
			if got := retired.Load(); got != 1 {
				t.Fatalf("runtime cancellation calls = %d, want 1", got)
			}
		})
	}
}
