package upstream

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"testing"
)

func TestRewritePeerHeaders(t *testing.T) {
	b, err := NewBackend("http://backend.test:9000", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.CloseIdleConnections)

	for _, tc := range []struct {
		name, remote, scheme, want string
	}{
		{"ipv4", "192.0.2.4:50123", "http", "192.0.2.4"},
		{"ipv6_tls", "[2001:db8::4]:50123", "https", "2001:db8::4"},
		{"missing_port", "192.0.2.4", "http", ""},
		{"invalid_ip", "peer.test:1234", "http", ""},
		{"invalid_port", "192.0.2.4:bad", "http", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := httptest.NewRequest(http.MethodGet, tc.scheme+"://edge.test:8443/api", nil)
			in.RemoteAddr = tc.remote
			in.Header.Add("X-Forwarded-For", "198.51.100.1, 198.51.100.2")
			in.Header.Add("X-Forwarded-For", "198.51.100.3")
			in.Header.Set("Forwarded", "for=198.51.100.1")
			in.Header.Set("X-Real-IP", "198.51.100.1")
			out := in.Clone(in.Context())
			b.Proxy.Rewrite(&httputil.ProxyRequest{In: in, Out: out})

			got := out.Header.Values("X-Forwarded-For")
			if tc.want == "" {
				if len(got) != 0 {
					t.Errorf("invalid peer produced X-Forwarded-For %q", got)
				}
			} else if len(got) != 1 || got[0] != tc.want {
				t.Errorf("X-Forwarded-For = %q, want only %q", got, tc.want)
			}
			for _, key := range []string{"Forwarded", "X-Real-IP"} {
				if values := out.Header.Values(key); len(values) != 0 {
					t.Errorf("%s = %q, want absent", key, values)
				}
			}
			if out.Header.Get("X-Forwarded-Proto") != tc.scheme || out.Header.Get("X-Forwarded-Host") != in.Host {
				t.Errorf("incorrect forwarding metadata: %v", out.Header)
			}
			if len(in.Header.Values("X-Forwarded-For")) != 2 || in.Header.Get("X-Real-IP") == "" {
				t.Error("rewrite modified inbound headers")
			}
		})
	}
}
