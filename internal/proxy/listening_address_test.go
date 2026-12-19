package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"torus-proxy/internal/routing"
	"torus-proxy/internal/runtime"
)

func TestServerStart_LogsBoundAddress(t *testing.T) {
	const requested = "127.0.0.1:0"
	sink := &listeningAddressSink{listening: make(chan string, 1)}
	logger := slog.New(slog.NewJSONHandler(sink, nil))
	rt := runtime.NewRuntime(1, requested, routing.NewRouter(), nil, false, nil)
	server, err := NewServer(rt, logger)
	if err != nil {
		t.Fatal(errors.Join(err, rt.Discard()))
	}

	done := make(chan error, 1)
	go func() { done <- server.Start(requested) }()
	t.Cleanup(func() {
		if err := server.Shutdown(2 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Start: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Start did not return")
		}
	})

	addr, err := server.WaitStarted()
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" || port == "" || port == "0" {
		t.Fatalf("invalid bound address %q", addr)
	}

	// WaitStarted can return before the listening record is emitted.
	// The writer signals only after receiving a complete JSON record.
	select {
	case logged := <-sink.listening:
		if logged != addr {
			t.Fatalf("logged address = %q, WaitStarted = %q", logged, addr)
		}
		client := &http.Client{
			Timeout:   2 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		}
		resp, err := client.Get("http://" + logged + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || string(body) != "ready" {
			t.Fatalf("readiness: status=%d body=%q err=%v", resp.StatusCode, body, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing Torus listening record")
	}
}

type listeningAddressSink struct {
	listening chan string
}

func (s *listeningAddressSink) Write(p []byte) (int, error) {
	var event struct {
		Message string `json:"msg"`
		Addr    string `json:"addr"`
	}
	if err := json.Unmarshal(p, &event); err != nil {
		return 0, err
	}
	if event.Message == "Torus listening" {
		select {
		case s.listening <- event.Addr:
		default:
		}
	}
	return len(p), nil
}
