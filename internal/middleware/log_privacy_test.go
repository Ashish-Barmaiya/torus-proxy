package middleware

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestAccessLogPrivacy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ids      []string
		preserve bool
	}{
		{"missing", nil, false},
		{"valid", []string{"id-marker.1_a"}, true},
		{"limit", []string{"id-marker" + strings.Repeat("a", 119)}, true},
		{"oversized", []string{"id-marker" + strings.Repeat("a", 120)}, false},
		{"spaces", []string{"id-marker extra"}, false},
		{"multiple", []string{"id-marker", "second"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, nil))
			const target = "/api/path-marker?q=query-marker"
			r := httptest.NewRequest(http.MethodGet, target, nil)
			for _, id := range tc.ids {
				r.Header.Add("X-Request-ID", id)
			}
			next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.RequestURI() != target {
					t.Error("middleware changed request target")
				}
				ids := req.Header.Values("X-Request-ID")
				if len(ids) != 1 || req.Context().Value(RequestIDKey) != ids[0] {
					t.Error("expected one request ID matching the context")
				} else if tc.preserve {
					if ids[0] != tc.ids[0] {
						t.Error("valid request ID changed")
					}
				} else if id, err := uuid.Parse(ids[0]); err != nil || id.Version() != 4 {
					t.Error("expected a generated UUIDv4")
				}
				w.WriteHeader(http.StatusCreated)
			})
			LoggingMiddleware(logger)(next).ServeHTTP(httptest.NewRecorder(), r)
			var fields map[string]any
			if err := json.Unmarshal(buf.Bytes(), &fields); err != nil {
				t.Fatal(err)
			}
			if fields["status"] != float64(201) || fields["method"] != "GET" || fields["duration_ms"] == nil {
				t.Error("missing request diagnostics")
			}
			for _, marker := range []string{"path-marker", "query-marker", "id-marker"} {
				if strings.Contains(buf.String(), marker) {
					t.Errorf("access log contains %s", marker)
				}
			}
		})
	}
}
