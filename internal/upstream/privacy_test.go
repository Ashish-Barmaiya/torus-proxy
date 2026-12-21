package upstream

import (
	"bytes"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRewriteRequestIDPrivacy(t *testing.T) {
	b, err := NewBackend("http://backend.test:9000", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.CloseIdleConnections)
	for _, id := range []string{"a,b", "a/b", "a:b", "café", "a=b", strings.Repeat("z", 129)} {
		in := httptest.NewRequest(http.MethodGet, "/api", nil)
		in.Header.Set("X-Request-ID", id)
		out := in.Clone(in.Context())
		b.Proxy.Rewrite(&httputil.ProxyRequest{In: in, Out: out})
		got := out.Header.Get("X-Request-ID")
		if parsed, err := uuid.Parse(got); err != nil || parsed.Version() != 4 {
			t.Errorf("invalid %d-byte ID was not replaced with UUIDv4", len(id))
		}
		if in.Header.Get("X-Request-ID") != id {
			t.Error("rewrite changed the inbound header")
		}
	}
}

func TestProxyErrorLogPrivacy(t *testing.T) {
	b, err := NewBackend("http://backend.test:9000", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.CloseIdleConnections)

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/path-marker?q=query-marker", nil)
	b.Proxy.ErrorHandler(w, req, errors.New("transport-marker"))
	if w.Code != http.StatusBadGateway || buf.Len() == 0 {
		t.Fatal("expected HTTP 502 and a diagnostic log record")
	}
	for _, marker := range []string{"transport-marker", "path-marker", "query-marker"} {
		if strings.Contains(buf.String(), marker) || strings.Contains(w.Body.String(), marker) {
			t.Errorf("proxy error exposed %s", marker)
		}
	}
}
