package taskworker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/computeservice"
)

// The review of web search's volume runs after each day's reconciliation, a failed one's too, and its failure fails
// the job, so the job runs again.
func TestComputeReconcileThenReviewRunsBoth(t *testing.T) {
	day := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	reconcileErr, reviewErr := errors.New("reconcile"), errors.New("review")
	for _, c := range [][2]error{{nil, nil}, {reconcileErr, nil}, {nil, reviewErr}, {reconcileErr, reviewErr}} {
		steps := ""
		err := computeReconcileThenReview(
			func(ctx context.Context, asked time.Time) error {
				if asked.Equal(day) {
					steps += "reconcile "
				}
				return c[0]
			},
			func(ctx context.Context) ([]*computeservice.ComputeSearchVolumeFlag, error) {
				steps += "review"
				return nil, c[1]
			},
		)(t.Context(), day)
		if steps != "reconcile review" || errors.Is(err, reconcileErr) != (c[0] != nil) || errors.Is(err, reviewErr) != (c[1] != nil) || (err == nil) != (c[0] == nil && c[1] == nil) {
			t.Errorf("%v: ran %q, answered %v", c, steps, err)
		}
	}
}
