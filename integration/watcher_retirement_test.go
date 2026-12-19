package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"torus-proxy/internal/configwatcher"
	"torus-proxy/internal/observability"
	"torus-proxy/internal/proxy"
	"torus-proxy/internal/reload"
)

// These two production log events follow registration and publication.
// Handler callbacks must never block the server or the watcher.
type retirementSignals struct {
	slog.Handler
	ready     chan struct{}
	published chan struct{}
}

func (s *retirementSignals) Handle(ctx context.Context, r slog.Record) error {
	var event chan struct{}
	switch r.Message {
	case "configuration watcher started":
		event = s.ready
	case "runtime reloaded":
		event = s.published
	}
	select {
	case event <- struct{}{}:
	default:
	}
	return s.Handler.Handle(ctx, r)
}

type observedManager struct {
	manager *reload.Manager
	started atomic.Int32
	done    atomic.Int32
	failed  atomic.Int32
}

func (m *observedManager) Reload() error {
	m.started.Add(1)
	defer m.done.Add(1)
	err := m.manager.Reload()
	if err != nil {
		m.failed.Add(1)
	}
	return err
}

// Compare deltas because the metrics are process-global. Keep these tests serial.
func watcherTotals(t *testing.T) [2]float64 {
	t.Helper()
	w := httptest.NewRecorder()
	observability.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", w.Code)
	}
	var totals [2]float64
	for _, line := range strings.Split(w.Body.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		for i, result := range []string{"success", "failure"} {
			if fields[0] == `torus_runtime_reloads_total{result="`+result+`"}` {
				value, err := strconv.ParseFloat(fields[1], 64)
				if err != nil {
					t.Fatal(err)
				}
				totals[i] = value
			}
		}
	}
	return totals
}

func TestWatcherRuntimeRetirement(t *testing.T) {
	for _, scenario := range []string{"followup", "graceful", "forced"} {
		t.Run(scenario, func(t *testing.T) {
			testWatcherRetirement(t, scenario)
		})
	}
}

func testWatcherRetirement(t *testing.T, scenario string) {
	const addr = "127.0.0.1:0"
	const limit = 5 * time.Second
	await := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(limit):
			t.Fatalf("timeout waiting for %s", what)
		}
	}

	entered := make(chan struct{})
	cancelled := make(chan struct{})
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	var oldCalls atomic.Int32
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/api" || oldCalls.Add(1) != 1 {
			http.Error(w, "unexpected request on A", http.StatusConflict)
			return
		}
		close(entered)
		select {
		case <-gate:
			_, _ = io.WriteString(w, "A")
		case <-r.Context().Done():
			close(cancelled)
		}
	}))
	defer old.Close()
	defer release()
	b := newBackend(t, "B")
	defer b.Close()
	c := newBackend(t, "C")
	defer c.Close()

	path := filepath.Join(t.TempDir(), "torus.yaml")
	replace := func(target string) {
		t.Helper()
		writeConfig(t, path+".tmp", addr, target)
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	replace(old.URL)
	signals := &retirementSignals{
		Handler:   slog.NewTextHandler(io.Discard, nil),
		ready:     make(chan struct{}, 1),
		published: make(chan struct{}, 4),
	}
	logger := slog.New(signals)
	manager := reload.NewManager(path, logger)
	rt, err := manager.BuildInitialRuntime()
	if err != nil {
		t.Fatal(err)
	}
	server, err := proxy.NewServer(rt, logger)
	if err != nil {
		_ = rt.Discard()
		t.Fatal(err)
	}
	manager.SetServer(server)
	ctx, cancel := context.WithCancel(context.Background())
	watched := &observedManager{manager: manager}
	watcher := configwatcher.New(path, logger, watched)
	serveDone := make(chan struct{})
	watchDone := make(chan struct{})
	stopDone := make(chan struct{})
	var serveErr, watchErr, stopErr error
	var beginStop sync.Once
	shutdown := func(timeout time.Duration) {
		beginStop.Do(func() {
			go func() {
				defer close(stopDone)
				stopErr = server.Shutdown(timeout)
			}()
		})
	}
	watching := false
	defer func() {
		cancel()
		release()
		shutdown(time.Second)
		await(stopDone, "server shutdown during cleanup")
		if watching {
			await(watchDone, "watcher cleanup")
		}
		await(serveDone, "server exit")
	}()

	go func() {
		defer close(serveDone)
		serveErr = server.Start(addr)
	}()
	type startup struct {
		addr string
		err  error
	}
	start := make(chan startup, 1)
	go func() {
		a, err := server.WaitStarted()
		start <- startup{a, err}
	}()
	var url string
	select {
	case s := <-start:
		if s.err != nil {
			t.Fatal(s.err)
		}
		url = "http://" + s.addr + "/api"
	case <-time.After(limit):
		t.Fatal("server startup timed out")
	}
	watching = true
	go func() {
		defer close(watchDone)
		watchErr = watcher.Start(ctx)
	}()
	await(signals.ready, "watch registration")
	before := watcherTotals(t)
	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	defer client.CloseIdleConnections()
	get := func(want string) error {
		resp, err := client.Get(url)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK || string(body) != want {
			return fmt.Errorf("status=%d body=%q, want 200 %q", resp.StatusCode, body, want)
		}
		return nil
	}

	first := make(chan error, 1)
	go func() { first <- get("A") }()
	await(entered, "request on A")
	replace(b.URL)
	await(signals.published, "publication of B")
	if err := get("B"); err != nil {
		t.Fatal(err)
	}
	if watched.started.Load() != 1 || watched.done.Load() != 0 {
		t.Fatal("expected first reload to remain blocked retiring A")
	}

	want := int32(1)
	switch scenario {
	case "followup":
		replace(c.URL)
		release()
		await(signals.published, "publication of C")
		if err := get("C"); err != nil {
			t.Fatal(err)
		}
		want = 2
		cancel()
		shutdown(limit)
	case "graceful":
		cancel()
		shutdown(limit)
		// Serve returns when shutdown closes the listener. A is still active.
		await(serveDone, "listener closure")
		select {
		case <-watchDone:
			t.Fatal("watcher exited while retiring A")
		case <-stopDone:
			t.Fatal("shutdown completed before A drained")
		default:
		}
		release()
	case "forced":
		cancel()
		shutdown(100 * time.Millisecond)
		await(cancelled, "forced cancellation at A")
	}

	select {
	case err := <-first:
		if scenario != "forced" && err != nil {
			t.Fatal(err)
		}
		if scenario == "forced" && err == nil {
			t.Fatal("cancelled request unexpectedly returned 200 A")
		}
	case <-time.After(limit):
		t.Fatal("first client request did not terminate")
	}
	await(stopDone, "shutdown")
	await(watchDone, "watcher termination")
	await(serveDone, "server exit")
	if watchErr != nil || serveErr != nil || stopErr != nil {
		t.Fatalf("watcher=%v server=%v shutdown=%v", watchErr, serveErr, stopErr)
	}
	if watched.started.Load() != want || watched.done.Load() != want || watched.failed.Load() != 0 {
		t.Fatalf("started=%d completed=%d failed=%d, want %d successful reloads",
			watched.started.Load(), watched.done.Load(), watched.failed.Load(), want)
	}
	after := watcherTotals(t)
	if after[0]-before[0] != float64(want) || after[1] != before[1] {
		t.Fatalf("reload totals went from %v to %v, want %d successes and no failures", before, after, want)
	}
}
