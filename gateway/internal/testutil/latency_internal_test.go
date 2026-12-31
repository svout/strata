package testutil

import (
	"testing"
	"time"
)

// The percentile at both ends and in between, and a single sample.
func TestNearestRank(t *testing.T) {
	t.Parallel()
	hundred := make([]time.Duration, 100)
	for i := range hundred {
		hundred[i] = time.Duration(i + 1)
	}
	cases := []struct {
		sorted []time.Duration
		p      float64
		want   time.Duration
	}{
		{hundred, 0.50, 50},
		{hundred, 0.99, 99},
		{hundred, 1, 100},
		{hundred, 0, 1},
		{[]time.Duration{7}, 0.99, 7},
		{[]time.Duration{1, 2, 3}, 0.50, 2},
	}
	for _, c := range cases {
		if got := nearestRank(c.sorted, c.p); got != c.want {
			t.Errorf("nearestRank(len %d, %v) = %d, want %d", len(c.sorted), c.p, got, c.want)
		}
	}
}
