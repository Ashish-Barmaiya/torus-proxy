package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProxyPeerHeaders(t *testing.T) {
	resetTestState(t)
	type observed struct {
		Host, URI string
		Header    http.Header
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/items" {
			_ = json.NewEncoder(w).Encode(observed{r.Host, r.RequestURI, r.Header})
		}
	}))
	t.Cleanup(up.Close)
	path := newTempConfig(t)
	writeHealthConfig(t, path, "127.0.0.1:0", 60000, 1000, up.URL)
	_, server, _, base := startProxy(t, path)
	t.Cleanup(func() {
		if err := server.Shutdown(5 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	const uri = "/api/items?q=a%2Fb&n=2"
	req, err := http.NewRequest(http.MethodGet, base+uri, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "edge.test:8080"
	req.Header.Add("X-Forwarded-For", "192.0.2.1, 192.0.2.2")
	req.Header.Add("X-Forwarded-For", "192.0.2.3")
	req.Header.Set("X-Real-IP", "192.0.2.4")
	req.Header.Set("Forwarded", "for=192.0.2.5")
	req.Header.Set("X-Forwarded-Host", "other.test")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Request-ID", "peer-test")
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	var got observed
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Host != req.Host || got.URI != uri {
		t.Errorf("upstream host=%q URI=%q, want %q %q", got.Host, got.URI, req.Host, uri)
	}
	for key, want := range map[string]string{
		"X-Forwarded-For":   "127.0.0.1",
		"X-Forwarded-Host":  req.Host,
		"X-Forwarded-Proto": "http",
		"X-Request-ID":      "peer-test",
	} {
		if values := got.Header.Values(key); len(values) != 1 || values[0] != want {
			t.Errorf("%s = %q, want only %q", key, values, want)
		}
	}
	for _, key := range []string{"Forwarded", "X-Real-IP"} {
		if values := got.Header.Values(key); len(values) != 0 {
			t.Errorf("%s = %q, want absent", key, values)
		}
	}
}
