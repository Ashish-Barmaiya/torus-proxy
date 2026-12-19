package configwatcher

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
)

type startupReload struct {
	path   string
	cancel context.CancelFunc
	calls  int
	body   []byte
	err    error
}

func (m *startupReload) Reload() error {
	m.calls++
	m.body, m.err = os.ReadFile(m.path)
	m.cancel()
	return m.err
}

func TestRegistrationStartupChanges(t *testing.T) {
	for _, scenario := range []string{"write", "replace", "cancel", "abort"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "torus.yaml")
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(name, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(path, "A")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			m := &startupReload{path: path, cancel: cancel}
			reg, err := newLoopWatcher(path, m).Register()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := reg.Close(); err != nil {
					t.Errorf("close registration: %v", err)
				}
			}()

			initial, err := os.ReadFile(path)
			if err != nil || string(initial) != "A" {
				t.Fatalf("initial read = %q, err = %v", initial, err)
			}
			// Change the file before starting the event loop. No subsequent
			// write may be required to trigger a reload.
			if scenario == "replace" {
				write(path+".tmp", "B")
				if err := os.Rename(path+".tmp", path); err != nil {
					t.Fatal(err)
				}
			} else {
				write(path, "B")
			}
			if scenario == "abort" {
				return // Startup failed before Run. Deferred Close must finish.
			}
			if scenario == "cancel" {
				cancel()
			}
			if err := reg.Run(ctx); err != nil {
				t.Fatal(err)
			}
			if scenario == "cancel" {
				if m.calls != 0 {
					t.Fatal("reload after cancellation")
				}
				return
			}
			if m.calls != 1 || m.err != nil || string(m.body) != "B" {
				t.Fatalf("calls=%d body=%q err=%v context=%v", m.calls, m.body, m.err, ctx.Err())
			}
		})
	}
}

func TestRegistrationOverflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "torus.yaml")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		manager := new(reloadCounter)
		w := newLoopWatcher(path, manager)
		events := make(chan fsnotify.Event)
		watchErrors := make(chan error)
		done := make(chan error, 1)
		go func() { done <- w.run(ctx, path, events, watchErrors) }()
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		if got := manager.count.Load(); got != 0 {
			t.Fatalf("unsolicited startup reloads = %d", got)
		}
		watchErrors <- fsnotify.ErrEventOverflow
		watchErrors <- fsnotify.ErrEventOverflow
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		if got := manager.count.Load(); got != 1 {
			t.Fatalf("reloads after overflow burst = %d, want 1", got)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
