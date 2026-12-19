package configwatcher_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"torus-proxy/internal/configwatcher"
	"torus-proxy/internal/observability"
	"torus-proxy/internal/proxy"
	"torus-proxy/internal/reload"
	"torus-proxy/internal/runtime"
)

// Signal only after the watcher has successfully registered its directory.
type readyLog struct {
	slog.Handler
	ready chan struct{}
	once  sync.Once
}

func (h *readyLog) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "configuration watcher started" {
		h.once.Do(func() { close(h.ready) })
	}
	return h.Handler.Handle(ctx, r)
}

// The watcher calls Reload synchronously. Read these fields only after it exits.
type countedManager struct {
	manager *reload.Manager
	cancel  context.CancelFunc
	calls   int
	err     error
}

func (m *countedManager) Reload() error {
	m.calls++
	m.err = m.manager.Reload()
	m.cancel()
	return m.err
}

func failureCount(t *testing.T) float64 {
	t.Helper()
	w := httptest.NewRecorder()
	observability.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("metrics returned %d: %s", w.Code, w.Body.String())
	}
	const metric = `torus_runtime_reloads_total{result="failure"}`
	for _, line := range strings.Split(w.Body.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == metric {
			n, err := strconv.ParseFloat(fields[1], 64)
			if err != nil {
				t.Fatalf("parse %q: %v", line, err)
			}
			return n
		}
	}
	// A CounterVec can omit a label until its first use.
	return 0
}

func TestWatcherFailedReloadCountedOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "torus.yaml")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}

	logs := &readyLog{Handler: slog.NewTextHandler(io.Discard, nil), ready: make(chan struct{})}
	logger := slog.New(logs)
	rt := runtime.NewRuntime(1, "", nil, nil, false, nil)
	server, err := proxy.NewServer(rt, logger)
	if err != nil {
		_ = rt.Discard()
		t.Fatal(err)
	}
	defer func() {
		if err := server.Shutdown(time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	}()

	manager := reload.NewManager(path, logger)
	manager.SetServer(server)
	before := failureCount(t)
	ctx, cancel := context.WithCancel(context.Background())
	counted := &countedManager{manager: manager, cancel: cancel}
	watcher := configwatcher.New(path, logger, counted)
	done := make(chan struct{})
	var watchErr error
	go func() {
		defer close(done)
		watchErr = watcher.Start(ctx)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("watcher did not exit during cleanup")
		}
	}()

	select {
	case <-logs.ready:
	case <-done:
		t.Fatalf("watcher exited before registration: %v", watchErr)
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not report registration")
	}

	// Invalid YAML makes the real manager fail before building a runtime.
	if err := os.WriteFile(path, []byte("server: [\n"), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not finish the failed reload")
	}
	if watchErr != nil {
		t.Fatalf("watcher returned %v", watchErr)
	}
	if counted.calls != 1 || counted.err == nil {
		t.Fatalf("reload calls = %d, error = %v, want one failed call", counted.calls, counted.err)
	}
	if delta := failureCount(t) - before; delta != 1 {
		t.Fatalf("failure counter delta = %g, want 1 for one failed reload", delta)
	}
}
