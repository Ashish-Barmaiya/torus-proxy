package configwatcher

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Block the first call as if an old runtime were still retiring.
type blockedReloadManager struct {
	release  chan struct{}
	calls    atomic.Int32
	active   atomic.Int32
	overlap  atomic.Bool
	firstErr error
}

func (m *blockedReloadManager) Reload() error {
	if m.active.Add(1) != 1 {
		m.overlap.Store(true)
	}
	defer m.active.Add(-1)
	if m.calls.Add(1) == 1 {
		<-m.release
		return m.firstErr
	}
	return nil
}

func TestWatcherActiveReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "torus.yaml")
	for _, scenario := range []string{
		"coalesce", "failure", "reset_due", "cancel", "events_closed", "errors_closed",
	} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				m := &blockedReloadManager{release: make(chan struct{})}
				if scenario == "failure" {
					m.firstErr = errors.New("first reload failed")
				}
				release := sync.OnceFunc(func() { close(m.release) })
				w := newLoopWatcher(path, m)
				events := make(chan fsnotify.Event, 4)
				errs := make(chan error, 1)
				done := make(chan error, 1)
				go func() { done <- w.run(ctx, path, events, errs) }()
				defer func() {
					cancel()
					release()
					synctest.Wait()
				}()

				change := func() {
					t.Helper()
					events <- fsnotify.Event{Name: path, Op: fsnotify.Write}
					synctest.Wait()
					if len(events) != 0 {
						t.Fatal("watcher did not consume the configuration event")
					}
				}
				check := func(want int32) {
					t.Helper()
					synctest.Wait()
					if got := m.calls.Load(); got != want || m.overlap.Load() {
						t.Fatalf("calls=%d want=%d overlap=%v", got, want, m.overlap.Load())
					}
				}
				change()
				time.Sleep(250 * time.Millisecond)
				check(1)
				if m.active.Load() != 1 {
					t.Fatal("first reload is not blocked")
				}

				// Multiple complete debounce windows pass during one reload.
				for range 3 {
					change()
					time.Sleep(300 * time.Millisecond)
					check(1)
				}
				errs <- errors.New("filesystem error during reload")
				synctest.Wait()
				if len(errs) != 0 {
					t.Fatal("watcher stopped consuming filesystem errors")
				}

				switch scenario {
				case "coalesce", "failure":
					release()
					check(2)
					time.Sleep(time.Second)
					check(2)
					cancel()

				case "reset_due":
					change()
					release()
					check(1)
					time.Sleep(249 * time.Millisecond)
					check(1)
					time.Sleep(time.Millisecond)
					check(2)
					cancel()

				case "cancel", "events_closed", "errors_closed":
					switch scenario {
					case "cancel":
						cancel()
					case "events_closed":
						close(events)
					case "errors_closed":
						close(errs)
					}
					synctest.Wait()
					select {
					case err := <-done:
						t.Fatalf("watcher returned before active reload finished: %v", err)
					default:
					}
					release()
					check(1)
				}

				synctest.Wait()
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				default:
					t.Fatal("watcher did not exit after the active reload finished")
				}
				if m.active.Load() != 0 {
					t.Fatal("watcher left a reload running")
				}
			})
		})
	}
}
