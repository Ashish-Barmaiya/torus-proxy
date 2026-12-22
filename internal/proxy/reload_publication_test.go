package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"torus-proxy/internal/routing"
	"torus-proxy/internal/runtime"
)

// Hold the first retirement across the complete second reload. Releasing
// the oldest generation last must leave the newer publication visible.
func TestServerReload_OverlappingPublication(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown=%t", shutdown), func(t *testing.T) {
			first, retiring, release := buildRuntimeBlockedOnRetirement(t, 1)
			s := mustNewServer(t, first, testLogger)
			addr, exited := startLifecycleServer(t, s, s.Start)
			defer release()
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			check := func(rt *runtime.Runtime) {
				t.Helper()
				resp, err := client.Get("http://" + addr + "/metrics")
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				want := fmt.Sprintf("\ntorus_runtime_generation %d\n", rt.Generation)
				if activeRuntimeForTest(s) != rt || resp.StatusCode != 200 || !strings.Contains(string(body), want) {
					t.Fatalf("runtime and generation gauge must agree on %d", rt.Generation)
				}
			}
			// Publication order need not match construction order.
			second := runtime.NewRuntime(30, "", routing.NewRouter(), nil, true, nil)
			thirdRetiring := make(chan struct{})
			third := runtime.NewRuntime(20, "", routing.NewRouter(), nil, true, func() { close(thirdRetiring) })
			reloaded := make(chan error, 1)
			go func() { reloaded <- s.Reload(second) }()
			awaitLifecycleEvent(t, retiring, "first retirement")
			check(second)
			if err := s.Reload(third); err != nil {
				t.Fatal(err)
			}
			check(third)
			select {
			case err := <-reloaded:
				t.Fatalf("first reload returned before worker release: %v", err)
			default:
			}
			stopped := make(chan error, 1)
			if shutdown {
				go func() { stopped <- s.Shutdown(5 * time.Second) }()
				awaitLifecycleEvent(t, exited, "listener closure")
				awaitLifecycleEvent(t, thirdRetiring, "active retirement")
				select {
				case err := <-stopped:
					t.Fatalf("shutdown skipped previous runtime: %v", err)
				default:
				}
			}
			release()
			if err := awaitLifecycleEvent(t, reloaded, "first reload"); err != nil {
				t.Fatal(err)
			}
			if shutdown {
				if err := awaitLifecycleEvent(t, stopped, "shutdown"); err != nil {
					t.Fatal(err)
				}
			} else {
				check(third)
			}
		})
	}
}
