package proxy

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

type tunnelProbeWriter struct {
	http.ResponseWriter
	conn net.Conn
}

func (w tunnelProbeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func TestTunnelShutdownRegistration(t *testing.T) {
	for _, scenario := range []string{"before", "after", "detached", "unsupported"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				shutdown, stop := context.WithCancel(context.Background())
				defer stop()
				req, cancel := context.WithCancel(context.Background())
				defer cancel()
				conn, peer := net.Pipe()
				defer conn.Close()
				defer peer.Close()
				w := &tunnelWriter{
					ResponseWriter: tunnelProbeWriter{httptest.NewRecorder(), conn},
					shutdown:       shutdown,
					cancel:         cancel,
				}
				if scenario == "unsupported" {
					w.ResponseWriter = httptest.NewRecorder()
				}
				if scenario == "before" {
					stop()
				}
				_, _, err := http.NewResponseController(w).Hijack()
				if scenario == "unsupported" {
					if !errors.Is(err, http.ErrNotSupported) {
						t.Fatalf("unsupported hijack: %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if scenario == "detached" {
					w.detach()
				}
				stop()
				if scenario != "detached" {
					w.detach()
				}
				wantClosed := scenario == "before" || scenario == "after"
				if (req.Err() != nil) != wantClosed {
					t.Fatalf("request error = %v, want cancellation %t", req.Err(), wantClosed)
				}
				synctest.Wait()
				if closed := conn.SetDeadline(time.Time{}) != nil; closed != wantClosed {
					t.Fatalf("connection closed = %t, want %t", closed, wantClosed)
				}
			})
		})
	}
}
