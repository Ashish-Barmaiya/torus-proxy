package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestConfigValidate_HealthDurationBounds(t *testing.T) {
	// Use int64 variables so these tests also compile on 32-bit targets.
	maxMS := int64(9_223_372_036_854)
	if strconv.IntSize == 32 {
		maxMS = 1<<31 - 1
	}
	for _, ms := range []int64{1, maxMS - 1, maxMS} {
		cfg := validConfig()
		cfg.HealthCheck.IntervalMs = int(ms)
		cfg.HealthCheck.TimeoutMs = int(ms)
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid duration %d ms: %v", ms, err)
		}
		h := cfg.HealthCheck
		if h.Interval().Milliseconds() != ms || h.Timeout().Milliseconds() != ms {
			t.Fatalf("%d ms converted to interval=%v timeout=%v", ms, h.Interval(), h.Timeout())
		}
	}
	if strconv.IntSize == 32 {
		return
	}
	for _, tc := range []struct {
		name              string
		interval, timeout int64
		field             string
	}{
		{"first_overflow", maxMS + 1, 1, "health.interval_ms"},
		{"positive_wrap", 18_446_744_073_710, 1, "health.interval_ms"},
		{"max_int", 1<<63 - 1, 1, "health.interval_ms"},
		{"timeout_overflow", maxMS, maxMS + 1, "health.timeout_ms"},
		{"both_overflow", maxMS + 1, maxMS + 1, "health.interval_ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.HealthCheck.IntervalMs = int(tc.interval)
			cfg.HealthCheck.TimeoutMs = int(tc.timeout)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.field) ||
				!strings.Contains(err.Error(), "9223372036854") {
				t.Fatalf("want %s range error with limit, got %v", tc.field, err)
			}
		})
	}
}

func TestLoadConfig_HealthDurationOverflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "torus.yaml")
	data := strings.Replace(strictConfigYAML, "interval_ms: 5000", "interval_ms: 9223372036855", 1)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err == nil || cfg != nil {
		t.Fatalf("overflowing interval accepted: config present=%t, err=%v", cfg != nil, err)
	}
	if strconv.IntSize == 64 && !strings.Contains(err.Error(), "health.interval_ms") {
		t.Fatalf("unexpected validation error: %v", err)
	}
}
