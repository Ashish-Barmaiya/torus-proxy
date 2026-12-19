package configwatcher

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
)

type reloadCounter struct{ count atomic.Int32 }

func (m *reloadCounter) Reload() error {
	m.count.Add(1)
	return nil
}

func newLoopWatcher(path string, manager ReloadManager) *Watcher {
	return New(path, slog.New(slog.NewTextHandler(io.Discard, nil)), manager)
}

func TestWatcherCancelledBeforeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A cancelled Start must skip even the directory registration.
	path := filepath.Join(t.TempDir(), "missing", "torus.yaml")
	if err := newLoopWatcher(path, &reloadCounter{}).Start(ctx); err != nil {
		t.Fatalf("cancelled Start returned %v", err)
	}
}

func TestWatcherCancelledAtDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	manager := new(reloadCounter)
	w := newLoopWatcher("torus.yaml", manager)
	cancel()
	// Exercise the timer branch after select has chosen it despite cancellation.
	w.dispatchReload(ctx)
	if got := manager.count.Load(); got != 0 {
		t.Fatalf("reloads after cancellation = %d, want 0", got)
	}
}

func TestWatcherDebounce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "torus.yaml")
	for _, scenario := range []string{"burst", "cancel", "events_closed", "errors_closed", "ignored"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				manager := new(reloadCounter)
				w := newLoopWatcher(path, manager)
				events := make(chan fsnotify.Event)
				errs := make(chan error)
				done := make(chan error, 1)
				go func() { done <- w.run(ctx, path, events, errs) }()

				send := func(name string, op fsnotify.Op) {
					t.Helper()
					select {
					case events <- fsnotify.Event{Name: name, Op: op}:
						synctest.Wait()
					case err := <-done:
						t.Fatalf("watcher exited early: %v", err)
					case <-time.After(time.Second):
						t.Fatal("watcher did not receive event")
					}
				}
				advance := func(d time.Duration, want int32) {
					t.Helper()
					time.Sleep(d)
					synctest.Wait()
					if got := manager.count.Load(); got != want {
						t.Fatalf("reload count = %d, want %d", got, want)
					}
				}

				if scenario == "ignored" {
					send(path+".tmp", fsnotify.Write)
					send(path, fsnotify.Chmod)
					advance(time.Second, 0)
					cancel()
				} else {
					send(path, fsnotify.Write)
					advance(200*time.Millisecond, 0)
					switch scenario {
					case "burst":
						send(path, fsnotify.Create)
						advance(200*time.Millisecond, 0)
						send(path, fsnotify.Rename)
						advance(249*time.Millisecond, 0)
						advance(time.Millisecond, 1)
						advance(time.Second, 1)
						send(path, fsnotify.Write)
						advance(250*time.Millisecond, 2)
						cancel()
					case "cancel":
						cancel()
					case "events_closed":
						close(events)
					case "errors_closed":
						close(errs)
					}
				}

				synctest.Wait()
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				default:
					t.Fatal("watcher did not exit promptly")
				}
				if scenario != "burst" {
					advance(time.Second, 0)
				}
			})
		})
	}
}
