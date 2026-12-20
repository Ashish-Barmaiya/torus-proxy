package integration

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"torus-proxy/internal/config"
	runtimepkg "torus-proxy/internal/runtime"
)

func TestBackendHealthLifecycle(t *testing.T) {
	for _, scenario := range []string{"candidate", "rollback", "removed", "shared_url"} {
		t.Run(scenario, func(t *testing.T) {
			resetTestState(t)
			a := newBackend(t, "A")
			t.Cleanup(a.Close)
			b := newBackend(t, "B")
			t.Cleanup(b.Close)

			path := newTempConfig(t)
			// Keep periodic probes outside the test window.
			write := func(url string) {
				t.Helper()
				writeHealthConfig(t, path, "127.0.0.1:0", 60000, 1000, url)
			}
			write(a.URL)
			manager, server, _, base := startProxy(t, path)
			t.Cleanup(func() {
				if err := server.Shutdown(5 * time.Second); err != nil {
					t.Errorf("shutdown: %v", err)
				}
			})

			check := func(stage, url string) {
				t.Helper()
				want := fmt.Sprintf(`torus_backend_up{backend="%s"} 1`, url)
				var got []string
				for _, line := range strings.Split(httpGet(t, base+"/metrics"), "\n") {
					if strings.HasPrefix(line, "torus_backend_up{") {
						got = append(got, line)
					}
				}
				if len(got) != 1 || got[0] != want {
					t.Errorf("%s: got %q, want only %q", stage, got, want)
				}
			}
			check("initial", a.URL)

			if scenario != "shared_url" {
				write(b.URL)
			}
			cfg, err := config.LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			build := func() *runtimepkg.Runtime {
				t.Helper()
				rt, err := runtimepkg.BuildRuntime(cfg, logger)
				if err != nil {
					t.Fatal(err)
				}
				return rt
			}

			switch scenario {
			case "candidate":
				rt := build()
				defer func() {
					if err := rt.Discard(); err != nil {
						t.Errorf("discard: %v", err)
					}
					check("after discard", a.URL)
				}()
				check("before publication", a.URL)

			case "rollback":
				// Bypass loader validation so failure occurs after backend creation.
				cfg.Routes[0].Service = "missing"
				rt, err := runtimepkg.BuildRuntime(cfg, logger)
				if rt != nil {
					_ = rt.Discard()
					t.Fatal("unresolved route produced a runtime")
				}
				if err == nil || !strings.Contains(err.Error(), "routes[0].service") {
					t.Fatalf("expected route resolution failure, got %v", err)
				}
				check("after rollback", a.URL)

			case "removed":
				if err := manager.Reload(); err != nil {
					t.Fatal(err)
				}
				if got := httpGet(t, base+"/api"); got != "B" {
					t.Fatalf("reload served %q, want B", got)
				}
				check("after replacement", b.URL)

			case "shared_url":
				old := build()
				if err := server.Reload(old); err != nil {
					_ = old.Discard()
					t.Fatal(err)
				}
				_, svc := old.Router.Route("/api")
				if svc == nil {
					t.Fatal("missing /api service")
				}
				backend := svc.NextBackend()
				if backend == nil {
					t.Fatal("missing healthy backend")
				}
				next := build()
				// Model a registered worker whose callback outlives publication.
				old.AddWorker()
				done := make(chan error, 1)
				go func() { done <- server.Reload(next) }()
				defer func() {
					old.DoneWorker()
					if err := <-done; err != nil {
						_ = next.Discard()
						t.Errorf("reload: %v", err)
					}
					check("after retirement", a.URL)
				}()

				want := fmt.Sprintf("\ntorus_runtime_generation %d\n", next.Generation)
				deadline := time.Now().Add(5 * time.Second)
				for !strings.Contains(httpGet(t, base+"/metrics"), want) {
					if time.Now().After(deadline) {
						t.Fatalf("generation %d was never published", next.Generation)
					}
					time.Sleep(5 * time.Millisecond)
				}
				check("before old callback", a.URL)
				backend.SetHealthy(false)
				check("after old callback", a.URL)
			}
		})
	}
}
