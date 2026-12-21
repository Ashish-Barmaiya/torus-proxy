package integration

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func startWriterProxy(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	resetTestState(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api", handler)
	up := httptest.NewServer(mux)
	t.Cleanup(up.Close)
	path := newTempConfig(t)
	writeHealthConfig(t, path, "127.0.0.1:0", 60000, 1000, up.URL)
	_, server, addr, _ := startProxy(t, path)
	t.Cleanup(func() {
		if err := server.Shutdown(5 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	return addr
}

func TestProxyStreamingFlush(t *testing.T) {
	for _, contentType := range []string{"text/event-stream", "text/plain"} {
		t.Run(contentType, func(t *testing.T) {
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			flushed := make(chan error, 1)
			addr := startWriterProxy(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", contentType)
				_, err := io.WriteString(w, "data: first\n\n")
				if err == nil {
					err = http.NewResponseController(w).Flush()
				}
				flushed <- err
				if err != nil {
					return
				}
				select {
				case <-gate:
					_, _ = io.WriteString(w, "data: last\n\n")
				case <-r.Context().Done():
				}
			})
			defer release()

			client := &http.Client{Timeout: 3 * time.Second}
			resp, err := client.Get("http://" + addr + "/api")
			if err != nil {
				select {
				case upstreamErr := <-flushed:
					t.Fatalf("client GET: %v (upstream flush error: %v)", err, upstreamErr)
				default:
					t.Fatalf("GET before upstream flush confirmation: %v", err)
				}
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET status %d", resp.StatusCode)
			}
			first := make([]byte, len("data: first\n\n"))
			if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "data: first\n\n" {
				t.Fatalf("first event while upstream blocked: %q, %v", first, err)
			}
			if err := <-flushed; err != nil {
				t.Fatal(err)
			}
			release()
			last, err := io.ReadAll(resp.Body)
			if err != nil || string(last) != "data: last\n\n" {
				t.Fatalf("final event: %q, %v", last, err)
			}
		})
	}
}

// Exercise HTTP/1.1 switching and both tunnel directions without a WebSocket dependency.
func TestProxyProtocolUpgrade(t *testing.T) {
	exerciseWriterUpgrade(t)
}

func exerciseWriterUpgrade(t *testing.T) string {
	t.Helper()
	addr := startWriterProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "torus-test" {
			http.Error(w, "missing upgrade", http.StatusBadRequest)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: torus-test\r\n\r\n")
		if err := rw.Flush(); err != nil {
			return
		}
		if line, err := rw.ReadString('\n'); err == nil && line == "ping\n" {
			_, _ = rw.WriteString("pong\n")
			_ = rw.Flush()
		}
	})

	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "GET /api HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: torus-test\r\n\r\n", addr); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Upgrade") != "torus-test" {
		t.Fatalf("expected 101 torus-test, got %s upgrade=%q", resp.Status, resp.Header.Get("Upgrade"))
	}
	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := reader.ReadString('\n'); err != nil || line != "pong\n" {
		t.Fatalf("upgraded exchange: %q, %v", line, err)
	}
	return addr
}

// Request accounting runs when the tunnel handler returns. Wait for its
// counter to appear, then compare with the actual 101 observed by the client.
func TestProxyUpgradeStatus(t *testing.T) {
	addr := exerciseWriterUpgrade(t)
	const prefix = `torus_http_requests_total{method="GET",route="/api",status="`
	const want = prefix + `101"} 1`
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err := client.Get("http://" + addr + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("scrape: status=%d err=%v", resp.StatusCode, err)
		}
		var samples []string
		for _, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(line, prefix) {
				samples = append(samples, line)
			}
		}
		if len(samples) != 0 {
			if len(samples) != 1 || samples[0] != want {
				t.Fatalf("client received 101, metrics=%q, want %q", samples, want)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no completed /api request metric after tunnel closure")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
