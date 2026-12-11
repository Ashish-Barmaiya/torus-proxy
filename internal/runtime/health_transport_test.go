package runtime

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"testing"
	"time"
)

func TestNewHealthTransport_CreatesIndependentTransports(
	t *testing.T,
) {
	first := newHealthTransport()
	second := newHealthTransport()

	t.Cleanup(first.CloseIdleConnections)
	t.Cleanup(second.CloseIdleConnections)

	if first == second {
		t.Fatal("health transports must be independent")
	}

	if http.RoundTripper(first) == http.DefaultTransport {
		t.Fatal("first transport uses the global default transport")
	}

	if http.RoundTripper(second) == http.DefaultTransport {
		t.Fatal("second transport uses the global default transport")
	}
}

func TestNewHealthTransport_IdleConnectionPoolIsolation(
	t *testing.T,
) {
	idleConnections := make(chan net.Conn, 16)
	closedConnections := make(chan net.Conn, 16)

	server := httptest.NewUnstartedServer(
		http.HandlerFunc(func(
			w http.ResponseWriter,
			r *http.Request,
		) {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		}),
	)

	server.Config.ConnState = func(
		conn net.Conn,
		state http.ConnState,
	) {
		switch state {
		case http.StateIdle:
			idleConnections <- conn

		case http.StateClosed:
			closedConnections <- conn
		}
	}

	server.Start()
	t.Cleanup(server.Close)

	firstTransport := newHealthTransport()
	secondTransport := newHealthTransport()

	t.Cleanup(firstTransport.CloseIdleConnections)
	t.Cleanup(secondTransport.CloseIdleConnections)

	firstClient := &http.Client{
		Transport: firstTransport,
	}

	secondClient := &http.Client{
		Transport: secondTransport,
	}

	doRequest := func(
		client *http.Client,
	) httptrace.GotConnInfo {
		t.Helper()

		ctx, cancel := context.WithTimeout(
			context.Background(),
			3*time.Second,
		)
		defer cancel()

		var mu sync.Mutex
		var connInfo httptrace.GotConnInfo
		var gotConnection bool

		trace := &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				mu.Lock()
				defer mu.Unlock()

				connInfo = info
				gotConnection = true
			},
		}

		ctx = httptrace.WithClientTrace(ctx, trace)

		req, err := http.NewRequestWithContext(
			ctx,
			http.MethodGet,
			server.URL,
			nil,
		)
		if err != nil {
			t.Fatalf("create request: %v", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("execute request: %v", err)
		}

		body, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()

		if readErr != nil {
			t.Fatalf("read response: %v", readErr)
		}

		if closeErr != nil {
			t.Fatalf("close response: %v", closeErr)
		}

		if resp.StatusCode != http.StatusOK {
			t.Fatalf(
				"expected status 200, got %d",
				resp.StatusCode,
			)
		}

		if string(body) != "ok" {
			t.Fatalf(
				"unexpected response body: %q",
				body,
			)
		}

		mu.Lock()
		defer mu.Unlock()

		if !gotConnection {
			t.Fatal("GotConn callback was not invoked")
		}

		return connInfo
	}

	waitForIdle := func() net.Conn {
		t.Helper()

		select {
		case conn := <-idleConnections:
			return conn

		case <-time.After(3 * time.Second):
			t.Fatal("connection did not become idle")
			return nil
		}
	}

	waitForClosed := func() net.Conn {
		t.Helper()

		select {
		case conn := <-closedConnections:
			return conn

		case <-time.After(3 * time.Second):
			t.Fatal("idle connection was not closed")
			return nil
		}
	}

	// Establish the first transport's connection.
	firstInfo := doRequest(firstClient)
	firstServerConn := waitForIdle()

	if firstInfo.Reused {
		t.Fatal("first request unexpectedly reused a connection")
	}

	// Establish the second transport's connection.
	secondInfo := doRequest(secondClient)
	secondServerConn := waitForIdle()

	if secondInfo.Reused {
		t.Fatal("second transport unexpectedly reused a connection")
	}

	if firstInfo.Conn == secondInfo.Conn {
		t.Fatal("health transports share a client connection")
	}

	if firstServerConn == secondServerConn {
		t.Fatal("health transports share a server connection")
	}

	// Retire only the first transport's idle pool.
	firstTransport.CloseIdleConnections()

	closedConn := waitForClosed()

	if closedConn != firstServerConn {
		t.Fatal("first transport closed an unexpected connection")
	}

	// The second transport must retain its original connection.
	reusedInfo := doRequest(secondClient)
	reusedServerConn := waitForIdle()

	if !reusedInfo.Reused {
		t.Fatal(
			"second transport lost its idle connection " +
				"after first transport cleanup",
		)
	}

	if reusedInfo.Conn != secondInfo.Conn {
		t.Fatal("second transport did not reuse its original connection")
	}

	if reusedServerConn != secondServerConn {
		t.Fatal("server observed an unexpected replacement connection")
	}

	// Verify that the second transport can independently
	// release its own connection.
	secondTransport.CloseIdleConnections()

	closedConn = waitForClosed()

	if closedConn != secondServerConn {
		t.Fatal("second transport closed an unexpected connection")
	}
}
