package health_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"torus-proxy/internal/health"
)

func TestHTTPChecker_DrainReusesConnection(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "health details")
			}))
			defer srv.Close()

			client := srv.Client()
			defer client.CloseIdleConnections()
			checker := &health.HTTPChecker{URL: srv.URL, Client: client, Path: "/health"}
			for i := 0; i < 2; i++ {
				var reused atomic.Bool
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
				})
				err := checker.Check(ctx)
				cancel()
				if status == http.StatusOK && err != nil {
					t.Fatalf("probe %d: %v", i+1, err)
				}
				if status != http.StatusOK && (err == nil || err.Error() != "health check returned 503") {
					t.Fatalf("probe %d: expected HTTP 503, got %v", i+1, err)
				}
				if i == 1 && !reused.Load() {
					t.Fatal("second probe did not reuse the HTTP/1 connection")
				}
			}
		})
	}
}

type probeTransport func(*http.Request) (*http.Response, error)

func (f probeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type probeBody struct {
	reader io.Reader
	bytes  int
	closes int
}

func (b *probeBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.bytes += n
	return n, err
}

func (b *probeBody) Close() error {
	b.closes++
	return nil
}

func TestHTTPChecker_DrainBounds(t *testing.T) {
	const limit = 8 << 10
	for _, tc := range []struct {
		name    string
		length  int64
		size    int
		want    int
		bounded bool
	}{
		{"small", 12, 12, 12, true},
		{"unknown_small", -1, 12, 12, true},
		{"at_limit", -1, limit, limit, true},
		{"oversized_unknown", -1, limit * 2, limit + 1, true},
		{"oversized_known", limit * 2, limit * 2, 0, true},
		{"no_deadline", -1, 12, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &probeBody{reader: strings.NewReader(strings.Repeat("x", tc.size))}
			client := &http.Client{Transport: probeTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: tc.length,
					Body:          body,
					Request:       r,
				}, nil
			})}
			ctx := context.Background()
			if tc.bounded {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
			}
			checker := &health.HTTPChecker{URL: "http://probe.test", Client: client}
			if err := checker.Check(ctx); err != nil {
				t.Fatal(err)
			}
			if body.bytes != tc.want || body.closes != 1 {
				t.Fatalf("read %d bytes, closed %d times, want %d bytes and one close", body.bytes, body.closes, tc.want)
			}
		})
	}
}

type blockingProbeReader struct {
	ctx     context.Context
	entered chan struct{}
}

func (b blockingProbeReader) Read([]byte) (int, error) {
	close(b.entered)
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func TestHTTPChecker_DrainCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{})
	body := &probeBody{}
	client := &http.Client{Transport: probeTransport(func(r *http.Request) (*http.Response, error) {
		body.reader = blockingProbeReader{r.Context(), entered}
		return &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Body: body, Request: r}, nil
	})}
	checker := &health.HTTPChecker{URL: "http://probe.test", Client: client}
	done := make(chan error, 1)
	go func() { done <- checker.Check(ctx) }()

	select {
	case <-entered:
		cancel()
	case err := <-done:
		t.Fatalf("check returned before reading the body: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("body read never started")
	}

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || body.closes != 1 {
			t.Fatalf("error = %v, closes = %d, want context.Canceled and one close", err, body.closes)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not unblock body read")
	}
}
