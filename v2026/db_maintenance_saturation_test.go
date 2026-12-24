package server

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Short spikes over the bound are normal on a healthy primary, so the median of
// the samples decides, and a sample that fails is an error, not a quiet
// database.
func TestDbSaturationIsTheMedianOfItsSamples(t *testing.T) {
	limit := DefaultDbMaintenanceMaxRunningBackends
	failed := errors.New("no session")
	for _, c := range []struct {
		name      string
		running   []int
		fails     bool
		saturated bool
	}{
		{"quiet", []int{20, 26, 18, 31, 24}, false, false},
		{"two spikes", []int{limit + 4, 26, 18, limit + 7, 24}, false, false},
		{"mostly at the bound", []int{limit, 26, limit + 20, limit, 24}, false, true},
		{"all over it", []int{90, 90, 90, 90, 90}, false, true},
		{"a failed sample", []int{20, 26}, true, false},
	} {
		sampled := 0
		reason, err := dbSaturation(t.Context(), func(context.Context) (dbMaintenanceLoad, error) {
			if sampled == len(c.running) {
				return dbMaintenanceLoad{}, failed
			}
			sampled++
			return dbMaintenanceLoad{runningBackends: c.running[sampled-1]}, nil
		}, 0)
		if (reason != "") != c.saturated || errors.Is(err, failed) != c.fails || sampled != len(c.running) {
			t.Errorf("%s: %q, %v after %d samples", c.name, reason, err, sampled)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	if reason, err := dbSaturation(ctx, func(context.Context) (dbMaintenanceLoad, error) {
		cancel()
		return dbMaintenanceLoad{runningBackends: 90}, nil
	}, time.Hour); reason != "" || !errors.Is(err, context.Canceled) {
		t.Errorf("an ended context: %q, %v", reason, err)
	}
}
