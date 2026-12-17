package reload

import (
	"fmt"
	"log/slog"
	"torus-proxy/internal/config"
	"torus-proxy/internal/observability"
	"torus-proxy/internal/proxy"
	"torus-proxy/internal/runtime"
)

type Manager struct {
	configPath string
	logger     *slog.Logger
	server     *proxy.Server
}

func NewManager(configPath string, logger *slog.Logger) *Manager {
	return &Manager{
		configPath: configPath,
		logger:     logger,
	}
}

func (m *Manager) SetServer(server *proxy.Server) {
	m.server = server
}

// Helper
func (m *Manager) buildRuntime() (*runtime.Runtime, error) {
	cfg, err := config.LoadConfig(m.configPath)
	if err != nil {
		return nil, err
	}

	return runtime.BuildRuntime(cfg, m.logger)
}

func (m *Manager) BuildInitialRuntime() (*runtime.Runtime, error) {
	rt, err := m.buildRuntime()
	if err != nil {
		return nil, err
	}

	observability.SetRuntimeGeneration(rt.Generation)

	return rt, nil
}

// Reload builds a new runtime and attempts to transfer its
// ownership to the proxy server.
//
// If publication fails, the rejected candidate is discarded
// provided it remains unclaimed.
func (m *Manager) Reload() error {
	return m.reload(m.buildRuntime)
}

// reload implements the runtime construction, publication,
// and rejected-candidate cleanup sequence using the supplied
// runtime builder.
func (m *Manager) reload(
	buildRuntime func() (*runtime.Runtime, error),
) error {
	if m.server == nil {
		return fmt.Errorf("reload manager has no server")
	}

	rt, err := buildRuntime()
	if err != nil {
		observability.RecordRuntimeReload(false)
		return err
	}

	if err := m.server.Reload(rt); err != nil {
		// Publication failed. Dispose of the candidate only
		// if it remains unclaimed.
		if discardErr := rt.Discard(); discardErr != nil {
			m.logger.Error(
				"failed to discard rejected runtime",
				"generation", rt.Generation,
				"error", discardErr,
			)
		}

		observability.RecordRuntimeReload(false)

		return err
	}

	return nil
}
