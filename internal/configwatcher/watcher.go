package configwatcher

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

type ReloadManager interface {
	Reload() error
}

type Watcher struct {
	configPath string
	logger     *slog.Logger
	manager    ReloadManager
}

func New(configPath string, logger *slog.Logger, manager ReloadManager) *Watcher {
	return &Watcher{
		configPath: configPath,
		logger:     logger,
		manager:    manager,
	}
}

// Registration owns a directory watch. Call Close even if startup fails
// before Run. Run may be called once, after the reload manager is ready.
type Registration struct {
	watcher *Watcher
	path    string
	source  *fsnotify.Watcher
}

// Register establishes the watch synchronously without dispatching reloads.
func (w *Watcher) Register() (*Registration, error) {
	path, err := filepath.Abs(w.configPath)
	if err != nil {
		return nil, err
	}
	source, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := source.Add(dir); err != nil {
		return nil, errors.Join(err, source.Close())
	}
	w.logger.Info("configuration watcher started", "directory", dir)
	return &Registration{watcher: w, path: path, source: source}, nil
}

func (r *Registration) Close() error {
	return r.source.Close()
}

func (r *Registration) Run(ctx context.Context) error {
	return r.watcher.run(ctx, r.path, r.source.Events, r.source.Errors)
}

func (w *Watcher) Start(ctx context.Context) error {
	if ctx.Err() != nil {
		return nil
	}
	reg, err := w.Register()
	if err != nil {
		return err
	}
	defer reg.Close()
	return reg.Run(ctx)
}

func (w *Watcher) run(
	ctx context.Context,
	configPath string,
	events <-chan fsnotify.Event,
	watchErrors <-chan error,
) error {
	// Only this loop owns the debounce state. A nil dispatch disables
	// the send case. An unbuffered handoff keeps reloads serialized.
	jobs := make(chan struct{})
	var dispatch chan<- struct{}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		for range jobs {
			w.dispatchReload(ctx)
		}
	}()

	var debounce *time.Timer
	var debounceC <-chan time.Time
	schedule := func() {
		// A newer change supersedes even a due reload that has
		// not yet been accepted by the busy worker.
		dispatch = nil
		if debounce != nil {
			debounce.Stop()
		}
		debounce = time.NewTimer(250 * time.Millisecond)
		debounceC = debounce.C
	}
	defer func() {
		if debounce != nil {
			debounce.Stop()
		}
		// Discard pending work and let any admitted reload finish.
		close(jobs)
		<-workerDone
	}()

	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return nil

		case event, ok := <-events:
			if !ok {
				return nil
			}

			eventPath, err := filepath.Abs(event.Name)
			if err != nil {
				continue
			}

			if eventPath != configPath {
				continue
			}

			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
				continue
			}

			schedule()

		case <-debounceC:
			debounceC = nil
			dispatch = jobs

		case dispatch <- struct{}{}:
			dispatch = nil

		case err, ok := <-watchErrors:
			if !ok {
				return nil
			}

			// An overflow can hide a config replacement during startup.
			// Re-read the file through the same serialized debounce path.
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				schedule()
			}
			w.logger.Error(
				"configuration watcher error",
				"error", err,
			)
		}
	}
	return nil
}

func (w *Watcher) dispatchReload(ctx context.Context) {
	// Cancellation can race with the handoff to the worker.
	if ctx.Err() != nil {
		return
	}
	if err := w.manager.Reload(); err != nil {
		w.logger.Error("failed to reload configuration", "error", err)
	}
}
