package observability

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestHTTPSpanPrivacy(t *testing.T) {
	// This test owns the global provider for its duration.
	prev := otel.GetTracerProvider()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		if err := tp.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})

	for _, tc := range []struct {
		name, route, id string
		status          int
	}{
		{"matched", "/api", "id-marker", http.StatusOK},
		{"unmatched", "", "id-marker" + strings.Repeat("x", 1024), http.StatusNotFound},
		{"transport_error", "/api", "id-marker", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := len(rec.Ended())
			target := tc.route + "/path-marker?q=query-marker"
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("X-Request-ID", tc.id)
			req, server := StartHTTPServerSpan(req, 7)
			SetHTTPServerRoute(server, req.Method, tc.route)
			want := 1
			if tc.route != "" {
				want++
				out := req.Clone(req.Context())
				out.URL.Scheme = "http"
				out.URL.Host = "backend.test"
				out, client := StartHTTPClientSpan(out, "http://user:secret@backend.test/path-marker?q=query-marker")
				if out.URL.RequestURI() != target {
					t.Error("tracing changed the outbound request target")
				}
				if tc.status == http.StatusBadGateway {
					FinishHTTPClientSpan(client, nil, errors.New("transport-marker"))
				} else {
					FinishHTTPClientSpan(client, &http.Response{StatusCode: tc.status}, nil)
				}
			}
			FinishHTTPServerSpan(server, tc.status)
			spans := rec.Ended()[start:]
			if len(spans) != want {
				t.Fatalf("got %d spans, want %d", len(spans), want)
			}
			for _, s := range spans {
				checkHTTPSpanPrivacy(t, s)
				switch s.SpanKind() {
				case trace.SpanKindServer:
					if tc.route != "" && !hasPrivacyAttr(s, "http.route", tc.route) {
						t.Error("missing configured route")
					}
				case trace.SpanKindClient:
					if !hasPrivacyAttr(s, "torus.backend", "http://backend.test") {
						t.Error("backend attribute must contain only the upstream origin")
					}
					if tc.status == http.StatusBadGateway && (s.Status().Code != codes.Error ||
						!hasPrivacyAttr(s, "error.type", "transport_error")) {
						t.Error("lost transport error classification")
					}
				default:
					t.Errorf("unexpected span kind %v", s.SpanKind())
				}
			}
		})
	}
}

func hasPrivacyAttr(s sdktrace.ReadOnlySpan, key, value string) bool {
	for _, a := range s.Attributes() {
		if string(a.Key) == key && a.Value.AsString() == value {
			return true
		}
	}
	return false
}

func checkHTTPSpanPrivacy(t *testing.T, s sdktrace.ReadOnlySpan) {
	t.Helper()
	check := func(field, value string) {
		for _, marker := range []string{"path-marker", "query-marker", "id-marker", "transport-marker"} {
			if strings.Contains(value, marker) {
				t.Errorf("%v %s contains %s", s.SpanKind(), field, marker)
			}
		}
	}
	attrs := func(values []attribute.KeyValue) {
		for _, a := range values {
			key := string(a.Key)
			switch key {
			case "url.path", "url.full", "url.query", "http.target":
				t.Errorf("%v contains raw URL field %s", s.SpanKind(), key)
			}
			check(key, a.Value.Emit())
		}
	}
	check("name", s.Name())
	check("status", s.Status().Description)
	attrs(s.Attributes())
	for _, event := range s.Events() {
		check("event", event.Name)
		attrs(event.Attributes)
	}
}
