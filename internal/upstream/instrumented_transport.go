package upstream

import (
	"net/http"
	"time"
	"torus-proxy/internal/observability"

	"go.opentelemetry.io/otel/trace"
)

type instrumentedTransport struct {
	base    http.RoundTripper
	enabled bool
	backend string
}

func newInstrumentedTransport(base http.RoundTripper, enabled bool, backend string) http.RoundTripper {
	return &instrumentedTransport{
		base:    base,
		enabled: enabled,
		backend: backend,
	}
}

func (t *instrumentedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()

	var clientSpan trace.Span
	if t.enabled {
		req, clientSpan = observability.StartHTTPClientSpan(req, t.backend)
	}

	resp, err := t.base.RoundTrip(req)

	if t.enabled {
		observability.FinishHTTPClientSpan(clientSpan, resp, err)
		observability.RecordBackendRequest(t.backend)
		observability.ObserveBackendRequestDuration(
			t.backend,
			time.Since(start),
		)
	}

	if err != nil && t.enabled {
		observability.RecordBackendError(t.backend)
	}

	return resp, err
}

// CloseIdleConnections forwards idle connection cleanup to the
// underlying transport when it supports that operation.
//
// It does not interrupt active requests.
func (t *instrumentedTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface {
		CloseIdleConnections()
	}); ok {
		closer.CloseIdleConnections()
	}
}
