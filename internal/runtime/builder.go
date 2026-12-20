package runtime

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"
	"torus-proxy/internal/config"
	"torus-proxy/internal/health"
	"torus-proxy/internal/observability"
	"torus-proxy/internal/routing"
	"torus-proxy/internal/service"
	"torus-proxy/internal/upstream"
)

// runtimeBuildDeps defines the operations required to construct
// backends and activate their health workers.
type runtimeBuildDeps struct {
	newBackend func(
		targetURL string,
		observabilityEnabled bool,
	) (*upstream.Backend, error)

	startProber func(
		ctx context.Context,
		workers health.WorkerGroup,
		checker health.Checker,
		interval time.Duration,
		timeout time.Duration,
		onHealthy func(),
		onUnhealthy func(),
		logger *slog.Logger,
	)
}

// BuildRuntime constructs a complete runtime generation.
//
// Resources allocated during construction are released if the
// build fails. Health workers are activated only after the
// complete routing graph has been constructed.
func BuildRuntime(
	cfg *config.Config,
	logger *slog.Logger,
) (*Runtime, error) {
	return buildRuntime(
		cfg,
		logger,
		runtimeBuildDeps{
			newBackend:  upstream.NewBackend,
			startProber: health.StartProber,
		},
	)
}

func buildRuntime(
	cfg *config.Config,
	logger *slog.Logger,
	deps runtimeBuildDeps,
) (*Runtime, error) {
	start := time.Now()

	// Direct callers may have bypassed the configuration loader.
	if err := cfg.HealthCheck.ValidateDurations(); err != nil {
		return nil, err
	}

	// Load TLS configuration before allocating runtime resources.
	tlsCfg, err := cfg.Tls.LoadTlsConfig()
	if err != nil {
		return nil, fmt.Errorf(
			"load TLS config: %w",
			err,
		)
	}

	logger.Info(
		"TLS config loaded",
		"enabled",
		tlsCfg != nil,
	)

	generation := nextGeneration.Add(1)
	observabilityEnabled := cfg.Observability.EnabledValue()

	router := routing.NewRouter()

	ctx, cancel := context.WithCancel(context.Background())

	// Each runtime owns a dedicated health-check connection pool.
	healthTransport := newHealthTransport()

	healthClient := &http.Client{
		Transport: healthTransport,
	}

	// Resources remain builder-owned until they are transferred
	// to the completed runtime.
	resources := []IdleConnectionCloser{
		healthTransport,
	}

	var rt *Runtime
	committed := false

	// Roll back partially constructed resources on failure.
	//
	// Before ownership transfer, the builder performs cleanup.
	// Once resources are transferred to the runtime,
	// cleanup is governed by its ownership state.
	defer func() {
		if committed {
			return
		}

		if rt != nil {
			if err := rt.Discard(); err != nil {
				logger.Error(
					"failed to discard runtime during build rollback",
					"generation", rt.Generation,
					"error", err,
				)
			}

			return
		}

		cancel()

		for _, resource := range resources {
			resource.CloseIdleConnections()
		}
	}()

	services := make(
		map[string]*service.Service,
		len(cfg.Services),
	)

	// Retain the constructed backends for health worker activation
	// after the entire routing graph is complete.
	var allBackends []*upstream.Backend

	// Stage 1: Construct services and backend pools.
	for _, serviceConfig := range cfg.Services {
		backends := make(
			[]*upstream.Backend,
			0,
			len(serviceConfig.Upstreams),
		)

		for _, upstreamURL := range serviceConfig.Upstreams {
			backend, err := deps.newBackend(
				upstreamURL,
				observabilityEnabled,
			)
			if err != nil {
				return nil, fmt.Errorf(
					"create backend %q for service %q: %w",
					upstreamURL,
					serviceConfig.Name,
					err,
				)
			}

			// Register ownership immediately after successful
			// backend construction.
			resources = append(resources, backend)

			backends = append(backends, backend)
			allBackends = append(allBackends, backend)
		}

		services[serviceConfig.Name] = service.NewService(
			backends,
		)
	}

	// Complete the routing graph before activating workers.
	routePaths := make(map[string]struct{}, len(cfg.Routes))
	for i, routeConfig := range cfg.Routes {
		svc, ok := services[routeConfig.Service]
		if !ok || svc == nil {
			return nil, fmt.Errorf("routes[%d].service %q does not exist", i, routeConfig.Service)
		}

		routePaths[routeConfig.Path] = struct{}{}
		router.AddRoute(
			routeConfig.Path,
			svc,
		)
	}

	// Transfer ownership of all constructed resources to
	// the runtime. NewRuntime copies the resource registry.
	rt = NewRuntime(
		generation,
		cfg.Server.Addr,
		router,
		tlsCfg,
		observabilityEnabled,
		cancel,
		resources...,
	)

	// Keep series across observability toggles while the URL remains configured.
	rt.routePaths = routePaths
	rt.backendURLs = make(map[string]struct{}, len(allBackends))
	for _, backend := range allBackends {
		rt.backendURLs[backend.URL] = struct{}{}
	}
	if observabilityEnabled {
		health := make(map[string][]func() bool)
		for _, backend := range allBackends {
			health[backend.URL] = append(health[backend.URL], backend.IsHealthy)
		}
		rt.metrics = observability.HandlerWithHealth(health)
	}

	// Stage 2: Activate health workers only after successful
	// construction of the complete runtime graph.
	for _, backend := range allBackends {
		checker := &health.HTTPChecker{
			URL:    backend.URL,
			Client: healthClient,
			Path:   cfg.HealthCheck.Path,
		}

		backendRef := backend

		deps.startProber(
			ctx,
			rt,
			checker,
			cfg.HealthCheck.Interval(),
			cfg.HealthCheck.Timeout(),
			func() {
				backendRef.SetHealthy(true)
			},
			func() {
				backendRef.SetHealthy(false)
			},
			logger,
		)
	}

	observability.ObserveRuntimeBuildDuration(
		time.Since(start),
	)

	committed = true

	return rt, nil
}

// MetricsHandler returns the scrape handler bound to this runtime.
// Manually constructed runtimes without a backend inventory use fallback.
func (r *Runtime) MetricsHandler(fallback http.Handler) http.Handler {
	if r.metrics != nil {
		return r.metrics
	}
	return fallback
}
