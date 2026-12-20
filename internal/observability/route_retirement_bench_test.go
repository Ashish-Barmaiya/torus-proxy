package observability

import (
	"fmt"
	"strconv"
	"testing"
	"time"
)

// BenchmarkRouteMetricRetirement measures only the outgoing owner's release.
// Run with a fixed iteration count (-benchtime=1x -count=5). Setup includes
// an isolated registry and can be much more expensive than an unchanged release.
func BenchmarkRouteMetricRetirement(b *testing.B) {
	for _, size := range []int{10, 100, 500, 1000, 5000} {
		for _, percent := range []int{0, 50, 100} {
			b.Run(fmt.Sprintf("routes=%d/replace=%d", size, percent), func(b *testing.B) {
				b.StopTimer()
				b.Cleanup(ResetForTesting)
				removed := size * percent / 100
				old := make(map[string]struct{}, size)
				next := make(map[string]struct{}, size)
				for i := 0; i < size; i++ {
					path := "/old/" + strconv.Itoa(i)
					old[path] = struct{}{}
					if i < removed {
						path = "/new/" + strconv.Itoa(i)
					}
					next[path] = struct{}{}
				}

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					// The replacement has claimed its routes but has received
					// no traffic. Every case starts with size populated paths.
					ResetForTesting()
					release := RetainRouteMetrics(old)
					for path := range old {
						RecordHTTPRequest("GET", path, 200)
						ObserveHTTPRequestDuration("GET", path, time.Millisecond)
					}
					// Keep the new generation alive through release. The next
					// registry reset drops it without a second retirement scan.
					_ = RetainRouteMetrics(next)

					b.StartTimer()
					release()
					b.StopTimer()

					if got := len(httpMetrics.owners.refs); got != size {
						b.Fatalf("remaining owned paths = %d, want %d", got, size)
					}
					for path := range next {
						if httpMetrics.owners.refs[path] != 1 {
							b.Fatalf("expected one remaining owner for %q", path)
						}
					}
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(size), "ns/route")
			})
		}
	}
}
