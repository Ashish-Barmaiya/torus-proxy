package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"torus-proxy/internal/configwatcher"
	"torus-proxy/internal/observability"
	"torus-proxy/internal/proxy"
	"torus-proxy/internal/reload"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("torus", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", "torus.yaml", "Path to configuration file")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	logger := slog.New(slog.NewJSONHandler(stdout, nil))
	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	stop := sync.OnceFunc(stopSignals)
	defer stop()

	// Restore normal signal handling after the first shutdown request.
	unregister := context.AfterFunc(ctx, stop)
	defer unregister()

	report := &shutdownReport{logger: logger}
	ctx = context.WithValue(ctx, shutdownReportKey{}, report)
	err := withTracing(ctx, observability.InitializeTracing, func(ctx context.Context) error {
		return runApplication(ctx, *path, logger)
	})
	return report.finish(err)
}

func withTracing(
	ctx context.Context,
	initialize func(context.Context) (func(context.Context) error, error),
	application func(context.Context) error,
) (err error) {
	if ctx.Err() == context.Canceled {
		return nil
	}
	shutdown, err := initialize(ctx)
	if err != nil {
		// Only a bare cancellation with a cancelled process context
		// is treated as shutdown. Preserve joined errors and exporter failures.
		if err == context.Canceled && ctx.Err() == context.Canceled {
			return nil
		}
		return fmt.Errorf("initialize tracing: %w", err)
	}
	defer func() {
		report := reportFrom(ctx)
		started := time.Now()
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		flushErr := shutdown(flushCtx)
		if report != nil {
			report.flushMS = time.Since(started).Milliseconds()
			report.flushed = true
		}
		if flushErr != nil {
			err = errors.Join(err, fmt.Errorf("shutdown tracing: %w", flushErr))
		}
	}()
	if ctx.Err() == context.Canceled {
		return nil
	}
	return application(ctx)
}

func runApplication(ctx context.Context, path string, logger *slog.Logger) (err error) {
	if ctx.Err() != nil {
		return nil
	}
	manager := reload.NewManager(path, logger)
	// Register before the first config read. Events remain pending until
	// serveApplication observes successful server startup.
	watcher := configwatcher.New(path, logger, manager)
	reg, err := watcher.Register()
	if err != nil {
		return fmt.Errorf("register configuration watch: %w", err)
	}
	defer func() {
		if closeErr := reg.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close configuration watch: %w", closeErr))
		}
	}()
	if ctx.Err() != nil {
		return nil
	}

	rt, err := manager.BuildInitialRuntime()
	if err != nil {
		return fmt.Errorf("build initial runtime: %w", err)
	}
	if ctx.Err() != nil {
		return rt.Discard()
	}

	server, err := proxy.NewServer(rt, logger)
	if err != nil {
		return errors.Join(fmt.Errorf("create proxy server: %w", err), rt.Discard())
	}
	manager.SetServer(server)

	return serveApplication(ctx, server, rt.Addr, reg.Run)
}

// serveApplication takes responsibility for shutting down a newly created
// server, including when cancellation wins before Start runs.
func serveApplication(
	ctx context.Context,
	server *proxy.Server,
	addr string,
	watch func(context.Context) error,
) error {
	return supervise(ctx, func() error {
		return server.Start(addr)
	}, func(ctx context.Context) error {
		if _, err := server.WaitStarted(); err != nil {
			// Start reports the underlying error. Avoid reporting a watcher failure.
			<-ctx.Done()
			return nil
		}
		if ctx.Err() != nil {
			return nil
		}
		return watch(ctx)
	}, server.Shutdown)
}

// supervise owns termination. Each goroutine writes its result before closing
// its done channel. Read both results only after joining both goroutines.
func supervise(
	ctx context.Context,
	start func() error,
	watch func(context.Context) error,
	shutdown func(time.Duration) error,
) error {
	report := reportFrom(ctx)
	if ctx.Err() != nil {
		report.begin("signal")
		return shutdown(25 * time.Second)
	}
	serviceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var serveErr, watchErr error
	serverDone := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		serveErr = start()
		// Shutdown can win before the Start goroutine gets scheduled.
		if serviceCtx.Err() != nil {
			if serveErr == proxy.ErrServerStopped || serveErr == proxy.ErrServerShuttingDown {
				serveErr = nil
			}
		} else if serveErr == nil {
			serveErr = errors.New("server exited unexpectedly")
		}
	}()
	go func() {
		defer close(watcherDone)
		watchErr = watch(serviceCtx)
		if watchErr == nil && serviceCtx.Err() == nil {
			watchErr = errors.New("configuration watcher exited unexpectedly")
		}
	}()

	// Record what the supervisor observed. A signal may also have
	// released the watcher before select chose its completion channel.
	var trigger string
	select {
	case <-ctx.Done():
		trigger = "signal"
	case <-serverDone:
		trigger = "server_exit"
	case <-watcherDone:
		trigger = "watcher_exit"
		if watchErr == nil && ctx.Err() != nil {
			trigger = "signal"
		}
	}
	report.begin(trigger)

	// An active reload may be waiting for requests that only Shutdown can
	// cancel. Initiate the drain before waiting for the watcher to return.
	cancel()
	shutdownErr := shutdown(25 * time.Second)
	<-serverDone
	report.joinWatcher(watcherDone)

	if serveErr != nil {
		serveErr = fmt.Errorf("serve proxy: %w", serveErr)
	}
	if watchErr != nil {
		watchErr = fmt.Errorf("watch configuration: %w", watchErr)
	}
	if shutdownErr != nil {
		shutdownErr = fmt.Errorf("shutdown proxy: %w", shutdownErr)
	}
	return errors.Join(serveErr, watchErr, shutdownErr)
}
