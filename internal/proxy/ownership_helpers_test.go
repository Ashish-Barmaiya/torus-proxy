package proxy

import (
	"log/slog"
	"testing"
	"torus-proxy/internal/runtime"
)

// mustNewServer creates a server from a fresh test runtime.
//
// Tests exercising constructor rejection must call NewServer
// directly rather than using this helper.
func mustNewServer(
	t testing.TB,
	rt *runtime.Runtime,
	logger *slog.Logger,
) *Server {
	t.Helper()

	server, err := NewServer(rt, logger)
	if err != nil {
		t.Fatalf("create proxy server: %v", err)
	}

	return server
}

// activeRuntimeForTest returns the currently published runtime
// without exposing its retirement capability.
func activeRuntimeForTest(s *Server) *runtime.Runtime {
	publication := s.runtime.Load()
	if publication == nil {
		return nil
	}

	return publication.runtime
}
