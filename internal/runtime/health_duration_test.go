package runtime

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"torus-proxy/internal/upstream"
)

func TestBuildRuntime_RejectsHealthDurationOverflow(t *testing.T) {
	if strconv.IntSize == 32 {
		t.Skip("all positive int millisecond values fit in time.Duration")
	}
	// Bypass LoadConfig. The value wraps to a positive duration, so
	// checking the converted duration for a negative sign is insufficient.
	ms := int64(18_446_744_073_710)
	cfg := newBuilderTestConfig()
	cfg.HealthCheck.IntervalMs = int(ms)
	allocated := false
	rt, err := buildRuntime(cfg, newBuilderTestLogger(), runtimeBuildDeps{
		newBackend: func(string, bool) (*upstream.Backend, error) {
			allocated = true
			return nil, errors.New("unexpected backend construction")
		},
	})
	if rt != nil {
		if discardErr := rt.Discard(); discardErr != nil {
			t.Errorf("discard unexpected runtime: %v", discardErr)
		}
		t.Fatal("returned runtime for overflowing health interval")
	}
	if allocated || err == nil || !strings.Contains(err.Error(), "health.interval_ms") {
		t.Fatalf("want interval error before backend construction, allocated=%t err=%v", allocated, err)
	}
}
