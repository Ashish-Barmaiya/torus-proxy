package middleware

import (
	"bufio"
	"net"
	"net/http"
)

type statusRecorder struct {
	http.ResponseWriter
	status   int // Zero until the first final response.
	upgraded bool
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// NewStatusRecorder shares one status between logging and proxy instrumentation.
func NewStatusRecorder(w http.ResponseWriter) *statusRecorder {
	if rec, ok := w.(*statusRecorder); ok {
		return rec
	}
	return &statusRecorder{ResponseWriter: w}
}

func (r *statusRecorder) commit(code int) {
	if r.status == 0 {
		r.status = code
	}
}

func (r *statusRecorder) WriteHeader(code int) {
	r.ResponseWriter.WriteHeader(code)
	if code == http.StatusSwitchingProtocols || code >= 200 {
		r.commit(code)
	}
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	r.commit(http.StatusOK)
	return r.ResponseWriter.Write(p)
}

// FlushError preserves controller errors, including unsupported flushes.
func (r *statusRecorder) FlushError() error {
	err := http.NewResponseController(r.ResponseWriter).Flush()
	if err == nil {
		r.commit(http.StatusOK)
	}
	return err
}

// Status reports the first final response or the implicit success status.
func (r *statusRecorder) Status() int {
	if r.status != 0 {
		return r.status
	}
	if r.upgraded {
		return http.StatusSwitchingProtocols
	}
	return http.StatusOK
}

// ForReverseProxy scopes upgrade accounting to httputil.ReverseProxy.
// Other handlers can hijack for reasons unrelated to switching protocols.
func (r *statusRecorder) ForReverseProxy() http.ResponseWriter {
	return proxyWriter{r}
}

type proxyWriter struct {
	*statusRecorder
}

func (w proxyWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		// ReverseProxy writes 101 directly to rw. An explicit error from
		// its error handler still takes precedence if the handshake fails.
		w.upgraded = true
	}
	return conn, rw, err
}
