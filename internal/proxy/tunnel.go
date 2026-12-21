package proxy

import (
	"bufio"
	"context"
	"net"
	"net/http"
)

// tunnelWriter is scoped to a single upgrade attempt. Ordinary HTTP
// responses (including rejected upgrades) stay under net/http ownership.
type tunnelWriter struct {
	http.ResponseWriter
	shutdown context.Context
	cancel   context.CancelFunc
	stop     func() bool
	done     chan struct{}
}

func (w *tunnelWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *tunnelWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}

	// AfterFunc also runs if shutdown won the race with Hijack. Cancel
	// the ReverseProxy backend and unblock client reads and writes.
	done := make(chan struct{})
	w.done = done
	w.stop = context.AfterFunc(w.shutdown, func() {
		defer close(done)
		w.cancel()
		_ = conn.Close()
	})
	return conn, rw, nil
}

// detach runs once when Forward returns, before the runtime request is
// released. Join an already-started callback or remove the registration.
func (w *tunnelWriter) detach() {
	if w.stop != nil && !w.stop() {
		<-w.done
	}
}
