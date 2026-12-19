package main

import (
	"context"
	"log/slog"
	"time"
)

type shutdownReportKey struct{}

// The application coordinator alone updates the report, then tracing cleanup
// adds its duration before run emits the final record. No worker writes it.
type shutdownReport struct {
	logger        *slog.Logger
	started       time.Time
	trigger       string
	watcherWaitMS int64
	flushMS       int64
	flushed       bool
}

func reportFrom(ctx context.Context) *shutdownReport {
	report, _ := ctx.Value(shutdownReportKey{}).(*shutdownReport)
	return report
}

func (r *shutdownReport) begin(trigger string) {
	if r == nil {
		return
	}
	r.started = time.Now()
	r.trigger = trigger
	r.logger.Info("application shutdown started", "trigger", trigger)
}

// Measure only the extra wait after the server has returned. An active
// reload can overlap the HTTP drain, so this is not total reload time.
func (r *shutdownReport) joinWatcher(done <-chan struct{}) {
	if r == nil {
		<-done
		return
	}
	started := time.Now()
	select {
	case <-done:
		return
	default:
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		r.logger.Warn("watcher join delayed", "elapsed_ms", time.Since(started).Milliseconds())
		<-done
	}
	r.watcherWaitMS = time.Since(started).Milliseconds()
}

func (r *shutdownReport) finish(err error) int {
	logger := r.logger
	// Startup can fail before the supervisor runs. Do not invent a
	// shutdown trigger or elapsed duration for that case.
	if !r.started.IsZero() {
		logger = logger.With("trigger", r.trigger,
			"shutdown_ms", time.Since(r.started).Milliseconds(),
			"watcher_wait_ms", r.watcherWaitMS)
	}
	if r.flushed {
		logger = logger.With("tracing_shutdown_ms", r.flushMS)
	}
	if err != nil {
		logger.Error("Torus failed", "error", err)
		return 1
	}
	logger.Info("Torus shutdown complete")
	return 0
}
