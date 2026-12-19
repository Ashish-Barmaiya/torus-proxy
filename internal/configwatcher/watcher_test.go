package configwatcher_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"torus-proxy/internal/configwatcher"
)

type fileReloadProbe struct {
	path string
	data string
	err  error
	stop context.CancelFunc
}

func (m *fileReloadProbe) Reload() error {
	data, err := os.ReadFile(m.path)
	m.data, m.err = string(data), err
	m.stop()
	return err
}

func TestWatcherFilesystemChanges(t *testing.T) {
	for _, change := range []string{"write", "replace", "recreate"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "torus.yaml")
			write := func(name, data string) {
				t.Helper()
				if err := os.WriteFile(name, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(path, "initial")
			logs := &readyLog{Handler: slog.NewTextHandler(io.Discard, nil), ready: make(chan struct{})}
			ctx, cancel := context.WithCancel(context.Background())
			manager := &fileReloadProbe{path: path, stop: cancel}
			w := configwatcher.New(path, slog.New(logs), manager)
			done := make(chan struct{})
			var watchErr error
			go func() {
				defer close(done)
				watchErr = w.Start(ctx)
			}()
			defer func() {
				cancel()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Error("watcher did not exit")
				}
			}()

			select {
			case <-logs.ready:
			case <-done:
				t.Fatalf("watcher exited before registration: %v", watchErr)
			case <-time.After(3 * time.Second):
				t.Fatal("watcher registration timed out")
			}

			switch change {
			case "write":
				write(path, change)
			case "replace":
				tmp := filepath.Join(dir, "new.yaml")
				write(tmp, change)
				if err := os.Rename(tmp, path); err != nil {
					t.Fatal(err)
				}
			case "recreate":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				write(path, change)
			}

			select {
			case <-done:
				if watchErr != nil || manager.err != nil || manager.data != change {
					t.Fatalf("watcher=%v read=%v content=%q, want %q", watchErr, manager.err, manager.data, change)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("configuration change did not trigger reload")
			}
		})
	}
}
