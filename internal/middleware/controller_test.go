package middleware

import (
	"bufio"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

type controllerProbe struct {
	*httptest.ResponseRecorder
	hijackErr error
}

func (p *controllerProbe) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, p.hijackErr
}

func TestWriterController(t *testing.T) {
	for _, mode := range []string{"logging", "recorder", "nested"} {
		t.Run(mode, func(t *testing.T) {
			probe := &controllerProbe{httptest.NewRecorder(), errors.New("reached underlying hijacker")}
			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if mode != "logging" {
					w = NewStatusRecorder(w)
				}
				rc := http.NewResponseController(w)
				if err := rc.Flush(); err != nil || !probe.Flushed {
					t.Errorf("Flush: err=%v, underlying flushed=%t", err, probe.Flushed)
				}
				if _, _, err := rc.Hijack(); !errors.Is(err, probe.hijackErr) {
					t.Errorf("Hijack: got %v, want %v", err, probe.hijackErr)
				}
			})
			if mode != "recorder" {
				handler = LoggingMiddleware(slog.New(slog.NewTextHandler(io.Discard, nil)))(handler)
			}
			handler.ServeHTTP(probe, httptest.NewRequest("GET", "/api", nil))
		})
	}
}
