package integration

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestStrictYAMLReload(t *testing.T) {
	// Reload metrics are process-global. Compare deltas and keep this serial.
	resetTestState(t)
	a := newBackend(t, "A")
	t.Cleanup(a.Close)
	b := newBackend(t, "B")
	t.Cleanup(b.Close)

	const addr = "127.0.0.1:0"
	path := newTempConfig(t)
	writeConfig(t, path, addr, a.URL)
	manager, server, _, base := startProxy(t, path)
	t.Cleanup(func() {
		if err := server.Shutdown(5 * time.Second); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	check := func(want string) {
		t.Helper()
		if got := httpGet(t, base+"/readyz"); got != "ready" {
			t.Fatalf("readiness = %q, want ready", got)
		}
		if got := httpGet(t, base+"/api"); got != want {
			t.Fatalf("backend = %q, want %q", got, want)
		}
	}
	check("A")
	before := watcherTotals(t)

	// Change the upstream too, so publishing an invalid candidate is visible.
	writeConfig(t, path, addr, b.URL)
	valid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		suffix string
		want   string
	}{
		{"\nobservability:\n  enabeld: false\n", "enabeld"},
		{"\n---\napiVersion: v2\n", "document"},
	} {
		if err := os.WriteFile(path, append(valid, tc.suffix...), 0600); err != nil {
			t.Fatal(err)
		}
		err := manager.Reload()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("reload %d: want error containing %q, got %v", i+1, tc.want, err)
		}
		check("A")
		want := [2]float64{before[0], before[1] + float64(i+1)}
		if got := watcherTotals(t); got != want {
			t.Fatalf("after rejection %d: [success failure] = %v, want %v", i+1, got, want)
		}
	}

	if err := os.WriteFile(path, valid, 0600); err != nil {
		t.Fatal(err)
	}
	if err := manager.Reload(); err != nil {
		t.Fatalf("reload corrected config: %v", err)
	}
	check("B")
	want := [2]float64{before[0] + 1, before[1] + 2}
	if got := watcherTotals(t); got != want {
		t.Fatalf("after recovery: [success failure] = %v, want %v", got, want)
	}
}
