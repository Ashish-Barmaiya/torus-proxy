package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

func TestApplicationShutdownReport(t *testing.T) {
	for _, trigger := range []string{"signal", "server_exit", "watcher_exit"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				r := &shutdownReport{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx = context.WithValue(ctx, shutdownReportKey{}, r)
				failure := errors.New("component failed")
				drained := make(chan struct{})
				initTracing := func(context.Context) (func(context.Context) error, error) {
					return func(context.Context) error {
						time.Sleep(2 * time.Second)
						return nil
					}, nil
				}
				err := withTracing(ctx, initTracing, func(ctx context.Context) error {
					time.Sleep(time.Hour)
					return supervise(ctx, func() error {
						if trigger == "server_exit" {
							return failure
						}
						<-drained
						return nil
					}, func(watchCtx context.Context) error {
						switch trigger {
						case "watcher_exit":
							return failure
						case "signal":
							cancel()
							<-drained
							time.Sleep(8 * time.Second)
						}
						<-watchCtx.Done()
						return nil
					}, func(time.Duration) error {
						time.Sleep(3 * time.Second)
						close(drained)
						return nil
					})
				})
				code := r.finish(err)
				wantCode, wantWait, wantWarnings := 1, 0, 0
				if trigger == "signal" {
					wantCode, wantWait, wantWarnings = 0, 8000, 1
				}
				if code != wantCode || errors.Is(err, failure) != (wantCode == 1) {
					t.Fatalf("exit=%d err=%v", code, err)
				}

				// Only the coordinator logs. Read after it has joined both workers.
				starts, warnings, results := 0, 0, 0
				dec := json.NewDecoder(&logs)
				for dec.More() {
					var event struct {
						Msg     string `json:"msg"`
						Trigger string `json:"trigger"`
						Total   int    `json:"shutdown_ms"`
						Wait    int    `json:"watcher_wait_ms"`
						Flush   int    `json:"tracing_shutdown_ms"`
						Elapsed int    `json:"elapsed_ms"`
					}
					if err := dec.Decode(&event); err != nil {
						t.Fatal(err)
					}
					switch event.Msg {
					case "application shutdown started":
						starts++
						if event.Trigger != trigger {
							t.Errorf("trigger = %q, want %q", event.Trigger, trigger)
						}
					case "watcher join delayed":
						warnings++
						if event.Elapsed != 5000 {
							t.Errorf("warning after %d ms", event.Elapsed)
						}
					case "Torus shutdown complete", "Torus failed":
						results++
						if event.Trigger != trigger || event.Total != 5000+wantWait ||
							event.Wait != wantWait || event.Flush != 2000 {
							t.Errorf("incorrect summary: %+v", event)
						}
					}
				}
				if starts != 1 || warnings != wantWarnings || results != 1 {
					t.Fatalf("starts=%d warnings=%d results=%d", starts, warnings, results)
				}
			})
		})
	}
}

func TestApplicationEarlyFailureReport(t *testing.T) {
	var logs bytes.Buffer
	r := &shutdownReport{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	if r.finish(errors.New("startup failed")) != 1 {
		t.Fatal("expected failure status")
	}
	var result map[string]any
	if err := json.Unmarshal(logs.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"trigger", "shutdown_ms", "watcher_wait_ms", "tracing_shutdown_ms"} {
		if _, ok := result[key]; ok {
			t.Errorf("unexpected field %s before supervision", key)
		}
	}
}
