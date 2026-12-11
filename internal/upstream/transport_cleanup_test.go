package upstream

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// cleanupTrackingTransport implements http.RoundTripper and
// exposes the optional idle connection cleanup capability.
type cleanupTrackingTransport struct {
	closeCalls atomic.Int64
}

func (t *cleanupTrackingTransport) RoundTrip(
	req *http.Request,
) (*http.Response, error) {
	return nil, nil
}

func (t *cleanupTrackingTransport) CloseIdleConnections() {
	t.closeCalls.Add(1)
}

// roundTripOnlyTransport deliberately does not implement
// CloseIdleConnections.
type roundTripOnlyTransport struct{}

func (t *roundTripOnlyTransport) RoundTrip(
	req *http.Request,
) (*http.Response, error) {
	return nil, nil
}

func TestInstrumentedTransport_CloseIdleConnections(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
	}{
		{
			name:    "observability_disabled",
			enabled: false,
		},
		{
			name:    "observability_enabled",
			enabled: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &cleanupTrackingTransport{}

			wrapped := newInstrumentedTransport(
				base,
				tc.enabled,
				"http://127.0.0.1:8080",
			)

			closer, ok := wrapped.(interface {
				CloseIdleConnections()
			})
			if !ok {
				t.Fatal(
					"instrumented transport does not expose CloseIdleConnections",
				)
			}

			closer.CloseIdleConnections()

			if got := base.closeCalls.Load(); got != 1 {
				t.Fatalf(
					"underlying cleanup calls = %d, want 1",
					got,
				)
			}
		})
	}
}

func TestInstrumentedTransport_CloseIdleConnectionsUnsupported(t *testing.T) {
	wrapped := newInstrumentedTransport(
		&roundTripOnlyTransport{},
		false,
		"http://127.0.0.1:8080",
	)

	closer, ok := wrapped.(interface {
		CloseIdleConnections()
	})
	if !ok {
		t.Fatal(
			"instrumented transport does not expose CloseIdleConnections",
		)
	}

	// Must be a safe no-op when the underlying transport
	// does not implement the optional cleanup capability.
	closer.CloseIdleConnections()
}

func TestBackend_CloseIdleConnections(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
	}{
		{
			name:    "observability_disabled",
			enabled: false,
		},
		{
			name:    "observability_enabled",
			enabled: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connectionIdle := make(chan struct{})
			connectionClosed := make(chan struct{})

			var idleOnce sync.Once
			var closedOnce sync.Once

			target := httptest.NewUnstartedServer(
				http.HandlerFunc(func(
					w http.ResponseWriter,
					r *http.Request,
				) {
					_, _ = io.WriteString(w, "ok")
				}),
			)

			target.Config.ConnState = func(
				conn net.Conn,
				state http.ConnState,
			) {
				switch state {
				case http.StateIdle:
					idleOnce.Do(func() {
						close(connectionIdle)
					})

				case http.StateClosed:
					closedOnce.Do(func() {
						close(connectionClosed)
					})
				}
			}

			target.Start()
			t.Cleanup(target.Close)

			backend, err := NewBackend(
				target.URL,
				tc.enabled,
			)
			if err != nil {
				t.Fatalf("NewBackend failed: %v", err)
			}

			t.Cleanup(backend.CloseIdleConnections)

			ctx, cancel := context.WithTimeout(
				context.Background(),
				5*time.Second,
			)
			defer cancel()

			req, err := http.NewRequestWithContext(
				ctx,
				http.MethodGet,
				target.URL,
				nil,
			)
			if err != nil {
				t.Fatalf("create request: %v", err)
			}

			// Use the actual transport constructed by NewBackend,
			// including the instrumentation wrapper.
			resp, err := backend.Proxy.Transport.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip failed: %v", err)
			}

			body, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()

			if readErr != nil {
				t.Fatalf("read response body: %v", readErr)
			}

			if closeErr != nil {
				t.Fatalf("close response body: %v", closeErr)
			}

			if resp.StatusCode != http.StatusOK {
				t.Fatalf(
					"response status = %d, want %d",
					resp.StatusCode,
					http.StatusOK,
				)
			}

			if string(body) != "ok" {
				t.Fatalf(
					"response body = %q, want %q",
					string(body),
					"ok",
				)
			}

			// Confirm that a reusable connection exists before
			// testing the cleanup operation.
			select {
			case <-connectionIdle:
			case <-time.After(3 * time.Second):
				t.Fatal("backend connection did not become idle")
			}

			select {
			case <-connectionClosed:
				t.Fatal(
					"connection closed before explicit cleanup",
				)
			default:
			}

			backend.CloseIdleConnections()

			// The upstream server must observe actual socket
			// closure, not merely a cleanup method invocation.
			select {
			case <-connectionClosed:
			case <-time.After(3 * time.Second):
				t.Fatal(
					"idle connection remained open after cleanup",
				)
			}
		})
	}
}
