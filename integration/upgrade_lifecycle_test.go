package integration

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The upgraded upstream stays open until the proxy closes its side. Its
// deadline is a cleanup safeguard, well beyond the shutdown assertion.
func TestProxyUpgradeLifecycle(t *testing.T) {
	for _, scenario := range []string{"reload_client_close", "shutdown_active", "shutdown_previous"} {
		t.Run(scenario, func(t *testing.T) {
			resetTestState(t)
			peerDone := make(chan error, 1)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Upgrade") != "torus-test" {
					_, _ = io.WriteString(w, "old")
					return
				}
				c, rw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					peerDone <- err
					return
				}
				defer c.Close()
				if err := c.SetDeadline(time.Now().Add(12 * time.Second)); err != nil {
					peerDone <- err
					return
				}
				_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: torus-test\r\n\r\n")
				if err := rw.Flush(); err != nil {
					peerDone <- err
					return
				}
				for {
					line, err := rw.ReadString('\n')
					if err != nil {
						peerDone <- err
						return
					}
					if line != "ping\n" {
						peerDone <- fmt.Errorf("unexpected tunnel data %q", line)
						return
					}
					_, _ = rw.WriteString("pong\n")
					if err := rw.Flush(); err != nil {
						peerDone <- err
						return
					}
				}
			}))
			t.Cleanup(up.Close)
			replacement := newBackend(t, "new")
			t.Cleanup(replacement.Close)
			path := newTempConfig(t)
			writeHealthConfig(t, path, "127.0.0.1:0", 60000, 1000, up.URL)
			manager, server, addr, base := startProxy(t, path)
			var reloadDone chan struct{}
			var reloadErr error
			t.Cleanup(func() {
				// The deferred client close runs before cleanup even on failure.
				if err := server.Shutdown(time.Second); err != nil {
					t.Errorf("cleanup shutdown: %v", err)
				}
				if reloadDone != nil {
					<-reloadDone
					if reloadErr != nil {
						t.Errorf("reload: %v", reloadErr)
					}
				}
			})

			conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(conn, "GET /api HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: torus-test\r\n\r\n", addr); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusSwitchingProtocols {
				t.Fatalf("upgrade: %s", resp.Status)
			}
			ping := func() {
				t.Helper()
				if _, err := io.WriteString(conn, "ping\n"); err != nil {
					t.Fatal(err)
				}
				if line, err := reader.ReadString('\n'); err != nil || line != "pong\n" {
					t.Fatalf("tunnel exchange: %q, %v", line, err)
				}
			}
			ping()
			if scenario != "shutdown_active" {
				writeHealthConfig(t, path, "127.0.0.1:0", 60000, 1000, replacement.URL)
				reloadDone = make(chan struct{})
				go func() {
					reloadErr = manager.Reload()
					close(reloadDone)
				}()
				client := &http.Client{Timeout: time.Second}
				until := time.Now().Add(2 * time.Second)
				for {
					res, err := client.Get(base + "/api")
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(res.Body)
					res.Body.Close()
					if err != nil || res.StatusCode != 200 {
						t.Fatalf("probe: %d %v", res.StatusCode, err)
					}
					if string(body) == "new" {
						break
					}
					if time.Now().After(until) {
						t.Fatal("replacement never published")
					}
					time.Sleep(5 * time.Millisecond)
				}
				ping() // New HTTP traffic switched; the old tunnel must still work.
				select {
				case <-reloadDone:
					t.Fatalf("retirement returned with tunnel open: %v", reloadErr)
				default:
				}
			}

			if scenario == "reload_client_close" {
				conn.Close()
				select {
				case <-reloadDone:
				case <-time.After(2 * time.Second):
					t.Fatal("client close did not unblock retirement")
				}
			} else {
				done := make(chan error, 1)
				go func() { done <- server.Shutdown(100 * time.Millisecond) }()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("shutdown: %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("shutdown still blocked by an idle tunnel after 2s; closing test client")
				}
				if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				if _, err := reader.ReadByte(); err != io.EOF {
					t.Fatalf("client expected tunnel EOF, got %v", err)
				}
			}
			select {
			case err := <-peerDone:
				if err != io.EOF {
					t.Fatalf("upstream expected tunnel EOF, got %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("upstream connection remained open")
			}
		})
	}
}
