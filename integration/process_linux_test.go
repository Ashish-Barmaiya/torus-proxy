package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestTorusProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the Torus executable")
	}
	bin := filepath.Join(t.TempDir(), "torus")
	buildCtx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	args := []string{"build", "-o", bin}
	// The parent test's -race flag does not propagate to go build.
	if os.Getenv("TORUS_TEST_RACE") == "1" {
		args = append(args, "-race")
	}
	build := exec.CommandContext(buildCtx, "go", append(args, "../cmd/torus")...)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Torus: %v\n%s", err, output)
	}

	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			testProcessDrain(t, bin, sig)
		})
	}

	t.Run("missing_config", func(t *testing.T) {
		cmd := torusCommand(t, bin, "-config", newTempConfig(t))
		out, err := cmd.Output()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			t.Fatalf("missing config: want exit 1, got %v\n%s", err, out)
		}
		lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
		var last processLog
		if err := json.Unmarshal(lines[len(lines)-1], &last); err != nil ||
			last.Message != "Torus failed" || !strings.Contains(last.Error, "build initial runtime") ||
			last.Trigger != "" || last.ShutdownMS != nil {
			t.Fatalf("unexpected startup report: %v\n%s", err, out)
		}
	})

	t.Run("invalid_flag", func(t *testing.T) {
		out, err := torusCommand(t, bin, "-unknown-torus-flag").CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || !bytes.Contains(out, []byte("unknown-torus-flag")) {
			t.Fatalf("invalid flag: want exit 2 and flag diagnostic, got %v\n%s", err, out)
		}
	})
}

func torusCommand(t *testing.T, bin string, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, args...)
	// Keep host exporter settings and proxy variables out of the child.
	cmd.Env = []string{"GORACE=atexit_sleep_ms=0"}
	return cmd
}

type processLog struct {
	Message    string `json:"msg"`
	Addr       string `json:"addr"`
	Trigger    string `json:"trigger"`
	Error      string `json:"error"`
	Attempt    int    `json:"attempt"`
	ShutdownMS *int64 `json:"shutdown_ms"`
	WatcherMS  *int64 `json:"watcher_wait_ms"`
	TracingMS  *int64 `json:"tracing_shutdown_ms"`
}

func testProcessDrain(t *testing.T, bin string, sig syscall.Signal) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
			_, _ = io.WriteString(w, "drained")
		case <-r.Context().Done():
		}
	})
	backend := httptest.NewServer(mux)
	t.Cleanup(backend.Close)
	path := newTempConfig(t)
	writeConfig(t, path, "127.0.0.1:0", backend.URL)

	cmd := torusCommand(t, bin, "-config", path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if t.Failed() {
			t.Logf("Torus stderr: %s", stderr.String())
		}
	})

	// Read stdout through EOF before Wait. The command deadline bounds
	// scanner reads even if the child stops emitting logs.
	scanner := bufio.NewScanner(stdout)
	next := func(want string) processLog {
		t.Helper()
		for scanner.Scan() {
			t.Log(scanner.Text())
			var record processLog
			if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			if record.Message == want {
				return record
			}
			if record.Message == "Torus failed" || record.Message == "Torus shutdown complete" {
				break
			}
		}
		t.Fatalf("missing %q, scanner error: %v", want, scanner.Err())
		return processLog{}
	}

	addr := next("Torus listening").Addr
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" || port == "" || port == "0" {
		t.Fatalf("invalid listening address %q", addr)
	}
	base := "http://" + addr
	waitUntilReady(t, base)

	result := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 15 * time.Second}
		resp, err := client.Get(base + "/api")
		if err != nil {
			result <- err
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err == nil && (resp.StatusCode != http.StatusOK || string(body) != "drained") {
			err = fmt.Errorf("status=%d body=%q", resp.StatusCode, body)
		}
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("request ended before backend entry: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("request never reached backend")
	}
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	if got := next("application shutdown started").Trigger; got != "signal" {
		t.Fatalf("trigger = %q, want signal", got)
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("in-flight request: %v", err)
	}
	if got := next("HTTP drain complete").Attempt; got != 1 {
		t.Fatalf("drain attempt = %d, want 1", got)
	}
	next("runtime retirement complete")
	last := next("Torus shutdown complete")
	if last.Trigger != "signal" || last.ShutdownMS == nil || last.WatcherMS == nil ||
		last.TracingMS == nil || *last.ShutdownMS < 0 || *last.WatcherMS < 0 || *last.TracingMS < 0 {
		t.Fatalf("invalid final report: %s", scanner.Text())
	}
	if scanner.Scan() {
		t.Fatalf("output after terminal record: %s", scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		t.Fatalf("want exit 0, got %v", err)
	}
}
