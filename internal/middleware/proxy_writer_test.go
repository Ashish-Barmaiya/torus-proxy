package middleware

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

type upgradeProbe struct {
	http.ResponseWriter
	err error
}

func (p upgradeProbe) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if p.err != nil {
		return nil, nil, p.err
	}
	c, peer := net.Pipe()
	peer.Close()
	return c, bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c)), nil
}

func TestProxyWriterStatus(t *testing.T) {
	failure := errors.New("hijack failed")
	for _, tc := range []struct {
		name  string
		proxy bool
		err   error
		want  int
	}{
		{"generic", false, nil, 200},
		{"upgrade", true, nil, 101},
		{"failed", true, failure, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := NewStatusRecorder(upgradeProbe{httptest.NewRecorder(), tc.err})
			var w http.ResponseWriter = rec
			if tc.proxy {
				w = rec.ForReverseProxy()
			}
			conn, _, err := http.NewResponseController(w).Hijack()
			if conn != nil {
				conn.Close()
			}
			if err != tc.err || rec.Status() != tc.want {
				t.Fatalf("err=%v status=%d, want %v and %d", err, rec.Status(), tc.err, tc.want)
			}
			if tc.proxy {
				w.WriteHeader(http.StatusBadGateway)
				if rec.Status() != http.StatusBadGateway {
					t.Fatalf("handshake error recorded as %d", rec.Status())
				}
			}
		})
	}
}

func TestWriterUnsupportedFlush(t *testing.T) {
	base := struct{ http.ResponseWriter }{httptest.NewRecorder()}
	rec := NewStatusRecorder(base)
	err := http.NewResponseController(rec.ForReverseProxy()).Flush()
	if !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("flush: %v", err)
	}
	rec.WriteHeader(http.StatusCreated)
	if rec.Status() != http.StatusCreated {
		t.Fatalf("unsupported flush committed status %d", rec.Status())
	}
}
