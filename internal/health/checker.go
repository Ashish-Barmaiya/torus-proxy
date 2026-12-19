package health

import (
	"context"
	"log/slog"
	"time"
)

type Checker interface {
	Check(ctx context.Context) error
	Target() string
}

type WorkerGroup interface {
	AddWorker()
	DoneWorker()
}

const restartDelay = 2 * time.Second

// StartProber registers one worker for the lifetime of the prober.
// A panic restarts the probe loop inside the same worker.
func StartProber(
	ctx context.Context,
	workers WorkerGroup,
	checker Checker,
	interval time.Duration,
	timeout time.Duration,
	onHealthy func(),
	onUnhealthy func(),
	logger *slog.Logger,
) {
	if logger == nil {
		logger = slog.Default()
	}

	workers.AddWorker()
	go func() {
		defer workers.DoneWorker()

		for ctx.Err() == nil {
			fault := runProbeLoop(ctx, checker, interval, timeout, onHealthy, onUnhealthy, logger)
			if fault == nil || ctx.Err() != nil {
				return
			}

			reportProbePanic(logger, fault)
			timer := time.NewTimer(restartDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

// runProbeLoop returns nil on cancellation and the recovered value on panic.
// Each restart creates a fresh ticker, preserving the initial probe delay.
func runProbeLoop(
	ctx context.Context,
	checker Checker,
	interval time.Duration,
	timeout time.Duration,
	onHealthy func(),
	onUnhealthy func(),
	logger *slog.Logger,
) (fault any) {
	defer func() {
		fault = recover()
	}()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if ctx.Err() != nil {
				return nil
			}

			err := checkWithTimeout(ctx, checker, timeout)
			// A retiring runtime must ignore the result of an interrupted check.
			// An individual probe deadline still counts as a failure.
			if ctx.Err() != nil {
				return nil
			}

			if err != nil {
				onUnhealthy()
				logger.Warn("health check failed", "checker", checker.Target(), "error", err)
				continue
			}

			onHealthy()
			logger.Debug("health check passed", "checker", checker)
		}
	}
}

func checkWithTimeout(ctx context.Context, checker Checker, timeout time.Duration) error {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return checker.Check(probeCtx)
}

// A faulty logging handler must not take down the worker during recovery.
func reportProbePanic(logger *slog.Logger, fault any) {
	defer func() { _ = recover() }()
	logger.Error("health worker panicked", "panic", fault, "restart_delay", restartDelay)
}
