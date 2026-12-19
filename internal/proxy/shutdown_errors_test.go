package proxy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"torus-proxy/internal/runtime"
)

func TestServerShutdown_PreservesDrainErrors(t *testing.T) {
	listenerErr := errors.New("listener close failed")
	retryErr := errors.New("second drain failed")
	closeErr := errors.New("forced close failed")
	for _, tc := range []struct {
		name  string
		first error
		retry error
		close error
		want  []error
	}{
		{"timeout_recovered", context.DeadlineExceeded, nil, nil, nil},
		{"listener_recovered", listenerErr, nil, nil, []error{listenerErr}},
		{"combined_recovered", errors.Join(context.DeadlineExceeded, listenerErr), nil, nil,
			[]error{context.DeadlineExceeded, listenerErr}},
		{"both_drains_failed", listenerErr, retryErr, nil, []error{listenerErr, retryErr}},
		{"all_failed", listenerErr, retryErr, closeErr, []error{listenerErr, retryErr, closeErr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retired := 0
			rt := runtime.NewRuntime(1, "", nil, nil, false, func() { retired++ })
			server, err := NewServer(rt, testLogger)
			if err != nil {
				t.Fatal(errors.Join(err, rt.Discard()))
			}
			server.srv = &http.Server{}
			cancellations := 0
			server.forceCancel = func() { cancellations++ }
			server.state.Store(uint32(serverRunning))
			server.ready.Store(true)

			attempts, closes := 0, 0
			deps := serverShutdownDeps{
				gracefulShutdown: func(*http.Server, context.Context) error {
					attempts++
					if attempts == 1 {
						return tc.first
					}
					return tc.retry
				},
				close: func(*http.Server) error {
					closes++
					return tc.close
				},
			}
			first := server.shutdown(time.Second, deps)
			again := server.Shutdown(time.Second)
			for _, got := range []error{first, again} {
				if len(tc.want) == 0 && got != nil {
					t.Errorf("recovered timeout returned %v", got)
				}
				for _, want := range tc.want {
					if !errors.Is(got, want) {
						t.Errorf("shutdown result %v lost %v", got, want)
					}
				}
			}
			wantCloses := 0
			if tc.retry != nil {
				wantCloses = 1
			}
			if attempts != 2 || cancellations != 1 || closes != wantCloses || retired != 1 {
				t.Fatalf("drains=%d cancellations=%d closes=%d retirements=%d",
					attempts, cancellations, closes, retired)
			}
			if server.ready.Load() || serverState(server.state.Load()) != serverStopped {
				t.Fatal("shutdown did not leave the server stopped and unready")
			}
		})
	}
}
