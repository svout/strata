package testutil

import (
	"math"
	"slices"
	"testing"
	"time"
)

// ReportLatency reports the nearest-rank p50, p99 and max of lat in
// milliseconds, with prefix on the unit (e.g. "batch-p50-ms"). Budgets are
// p99 figures (root CLAUDE.md), so a benchmark that evidences one reports
// this, not only ns/op. It sorts lat in place.
//
// Moved here from payments and mandate at SPEC-003 5a, when a third package
// needed it (Registry, Test fixtures).
func ReportLatency(b *testing.B, prefix string, lat []time.Duration) {
	b.Helper()
	if len(lat) == 0 {
		b.Fatal("testutil: ReportLatency with no samples")
	}
	slices.Sort(lat)
	ms := func(p float64) float64 { return float64(nearestRank(lat, p)) / float64(time.Millisecond) }
	b.ReportMetric(ms(0.50), prefix+"p50-ms")
	b.ReportMetric(ms(0.99), prefix+"p99-ms")
	b.ReportMetric(ms(1), prefix+"max-ms")
}

// nearestRank is the p-th percentile of sorted by the nearest-rank method:
// the smallest value with at least p of the samples at or below it.
func nearestRank(sorted []time.Duration, p float64) time.Duration {
	i := max(int(math.Ceil(p*float64(len(sorted))))-1, 0)
	return sorted[i]
}
