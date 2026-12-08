package service

import (
	"math"
	"testing"
)

// fits must not overflow on extreme values.
func TestRetentionFitsSaturates(t *testing.T) {
	r := &Retention{threshold: 90, minFree: 10}
	tests := []struct {
		u     DiskUsage
		extra int64
		want  bool
	}{
		{DiskUsage{UsedBytes: 10, AvailableBytes: 990}, 100, true},
		{DiskUsage{UsedBytes: 10, AvailableBytes: 990}, math.MaxInt64, false},
		{DiskUsage{UsedBytes: math.MaxInt64 - 1, AvailableBytes: 0}, math.MaxInt64, false},
		{DiskUsage{UsedBytes: 0, AvailableBytes: math.MaxInt64}, 1, true},
		{DiskUsage{UsedBytes: 0, AvailableBytes: math.MinInt64 + 1}, math.MaxInt64, false},
	}
	for _, tt := range tests {
		if got := r.fits(tt.u, tt.extra); got != tt.want {
			t.Errorf("fits(%+v, %d) = %v, want %v", tt.u, tt.extra, got, tt.want)
		}
	}
	if !r.tooLarge(DiskUsage{UsedBytes: 0, AvailableBytes: 1000}, math.MaxInt64) {
		t.Error("tooLarge(MaxInt64) = false")
	}
}
