package observability

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var backendUp = prometheus.NewDesc(
	"torus_backend_up",
	"Current backend health status (1 = healthy, 0 = unhealthy).",
	[]string{"backend"}, nil,
)

type backendHealth map[string][]func() bool

func (backendHealth) Describe(ch chan<- *prometheus.Desc) {
	ch <- backendUp
}

func (health backendHealth) Collect(ch chan<- prometheus.Metric) {
	for url, checks := range health {
		// One URL can appear in multiple services. Report any unhealthy copy.
		value := 1.0
		for _, healthy := range checks {
			if !healthy() {
				value = 0
				break
			}
		}
		ch <- prometheus.MustNewConstMetric(backendUp, prometheus.GaugeValue, value, url)
	}
}

// HandlerWithHealth takes ownership of an immutable inventory of health readers.
// Only the admitted runtime contributes health samples to a scrape.
func HandlerWithHealth(readers map[string][]func() bool) http.Handler {
	local := prometheus.NewRegistry()
	local.MustRegister(backendHealth(readers))
	return promhttp.HandlerFor(
		prometheus.Gatherers{registry, local},
		promhttp.HandlerOpts{EnableOpenMetrics: true},
	)
}
