package observability

import (
	"strconv"
	"testing"
	"time"
)

// One operation records a counter and a histogram observation. All labels
// are warm, so this measures the steady-state recording path only.
func BenchmarkRouteMetricRecord(b *testing.B) {
	for _, n := range []int{1, 1024} {
		b.Run("routes="+strconv.Itoa(n), func(b *testing.B) {
			ResetForTesting()
			b.Cleanup(ResetForTesting)
			paths := make(map[string]struct{}, n)
			routes := make([]string, n)
			for i := range routes {
				routes[i] = "/api/" + strconv.Itoa(i)
				paths[routes[i]] = struct{}{}
			}
			release := RetainRouteMetrics(paths)
			b.Cleanup(release)
			record := func(route string) {
				RecordHTTPRequest("GET", route, 200)
				ObserveHTTPRequestDuration("GET", route, time.Millisecond)
			}
			for _, route := range routes {
				record(route)
			}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					record(routes[i&(n-1)])
					i++
				}
			})
			b.StopTimer()
		})
	}
}

// Includes ownership acquisition and first observations for 1,000 paths.
// Use a fixed iteration count to keep registry setup outside the timed work.
func BenchmarkRouteMetricPopulate(b *testing.B) {
	b.StopTimer()
	b.Cleanup(ResetForTesting)
	paths := make(map[string]struct{}, 1000)
	for i := 0; i < 1000; i++ {
		paths["/api/"+strconv.Itoa(i)] = struct{}{}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ResetForTesting()
		b.StartTimer()
		_ = RetainRouteMetrics(paths)
		for path := range paths {
			RecordHTTPRequest("GET", path, 200)
			ObserveHTTPRequestDuration("GET", path, time.Millisecond)
		}
		b.StopTimer()
	}
}
