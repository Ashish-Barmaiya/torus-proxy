package observability

import "testing"

func TestMetricMethod(t *testing.T) {
	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE"} {
		if got := metricMethod(method); got != method {
			t.Errorf("metricMethod(%q) = %q, want original method", method, got)
		}
	}
	for _, method := range []string{"", "get", "Get", "PROPFIND", "CUSTOM1", "CUSTOM2"} {
		if got := metricMethod(method); got != "_OTHER" {
			t.Errorf("metricMethod(%q) = %q, want _OTHER", method, got)
		}
	}
}
