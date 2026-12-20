package observability

import (
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHealthHandlerSharedURL(t *testing.T) {
	var first, second atomic.Bool
	h := HandlerWithHealth(map[string][]func() bool{
		"shared": {first.Load, second.Load},
	})
	for _, tc := range []struct {
		a, b bool
		want string
	}{
		{true, false, "0"},
		{false, true, "0"},
		{true, true, "1"},
		{false, false, "0"},
	} {
		first.Store(tc.a)
		second.Store(tc.b)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		key := `torus_backend_up{backend="shared"} `
		body := w.Body.String()
		if w.Code != 200 || strings.Count(body, key) != 1 || !strings.Contains(body, key+tc.want+"\n") {
			t.Fatalf("health (%t, %t): expected one sample with value %s, got %d: %s", tc.a, tc.b, tc.want, w.Code, body)
		}
	}
}
