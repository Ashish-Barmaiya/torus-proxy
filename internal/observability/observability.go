package observability

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// metricMethod bounds Prometheus labels without changing the forwarded method.
// HTTP methods are case-sensitive.
func metricMethod(method string) string {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE":
		return method
	default:
		return "_OTHER"
	}
}

func normalizeRoute(route string) string {
	if route == "" {
		return "unmatched"
	}
	return route
}

// RecordHTTPRequest increments the total HTTP request counter
func RecordHTTPRequest(method, route string, status int) {
	method = metricMethod(method)
	if series := httpMetrics.owners.series(route); series != nil {
		key := counterKey{method, status}
		if cached, ok := series.counters.Load(key); ok {
			cached.(prometheus.Counter).Inc()
			return
		}
		// Concurrent first observations get the same child from the vector.
		counter := httpMetrics.requestsTotal.WithLabelValues(method, route, strconv.Itoa(status))
		series.counters.Store(key, counter)
		counter.Inc()
		return
	}
	httpMetrics.requestsTotal.WithLabelValues(method, normalizeRoute(route), strconv.Itoa(status)).Inc()
}

// ObserveHTTPRequestDuration records the end-to-end request latency
func ObserveHTTPRequestDuration(method, route string, duration time.Duration) {
	method = metricMethod(method)
	if series := httpMetrics.owners.series(route); series != nil {
		if cached, ok := series.durations.Load(method); ok {
			cached.(prometheus.Observer).Observe(duration.Seconds())
			return
		}
		observer := httpMetrics.requestDuration.WithLabelValues(method, route)
		series.durations.Store(method, observer)
		observer.Observe(duration.Seconds())
		return
	}
	httpMetrics.requestDuration.WithLabelValues(method, normalizeRoute(route)).Observe(duration.Seconds())
}

// TrackInflight increments the in-flight request gauge and returns
// a cleanup function that must be deferred by the caller
func TrackInflight() func() {
	httpMetrics.inflight.Inc()

	return func() {
		httpMetrics.inflight.Dec()
	}
}

// RecordBackendRequest increments the backend request counter
func RecordBackendRequest(backend string) {
	backendMetrics.requestsTotal.
		WithLabelValues(backend).
		Inc()
}

// ObserveBackendRequestDuration records backend latency
func ObserveBackendRequestDuration(
	backend string,
	duration time.Duration,
) {
	backendMetrics.requestDuration.
		WithLabelValues(backend).
		Observe(duration.Seconds())
}

// RecordBackendError increments the backend error counter
func RecordBackendError(backend string) {
	backendMetrics.errorsTotal.
		WithLabelValues(backend).
		Inc()
}

// RecordRuntimeReload records the result of a runtime reload
func RecordRuntimeReload(success bool) {
	result := "failure"
	if success {
		result = "success"
	}

	runtimeMetrics.reloadsTotal.
		WithLabelValues(result).
		Inc()
}

// SetRuntimeGeneration updates the current runtime generation
func SetRuntimeGeneration(generation uint64) {
	runtimeMetrics.generation.Set(float64(generation))
}

// ObserveRuntimeBuildDuration records the runtime build duration
func ObserveRuntimeBuildDuration(duration time.Duration) {
	runtimeMetrics.buildTime.Observe(duration.Seconds())
}
