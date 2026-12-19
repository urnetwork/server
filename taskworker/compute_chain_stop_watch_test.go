// A linked worker runs the hourly wallet control. An unlinked worker accepts no requests to pay.
package taskworker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/work"
)

// Execute the registered name and verify the worker's schedule without a real chain or a real payment.
func TestComputeChainWatchJob(t *testing.T) {
	deps := &work.ComputeJobDeps{}
	installComputeChainStopWatchRun(deps, func(string) bool { return false })
	if deps.ChainStopWatchRun != nil {
		t.Fatal("unlinked worker installed the wallet check")
	}
	installComputeChainStopWatchRun(deps, func(group string) bool { return group == work.ComputeJobGroupProviders })
	if deps.ChainStopWatchRun == nil {
		t.Fatal("linked worker has no check")
	}
	calls := 0
	deps.ChainStopWatchRun = func(ctx context.Context) error { calls++; return nil }
	remove := work.InstallComputeJobDeps(deps)
	defer remove()
	for _, design := range work.ComputeJobDesign(nil) {
		if design.Name != work.ComputeJobChainStopWatch {
			continue
		}
		if design.Cadence != work.ComputeJobCadenceEvery || design.Interval != time.Hour {
			t.Fatalf("unexpected watch schedule %+v", design)
		}
		job := work.RegisteredJob(design.Name)
		if _, err := job.Run(t.Context(), []byte("transfer")); !errors.Is(err, work.ErrComputeJobArgs) {
			t.Fatal("wallet watch took arguments")
		}
		if _, err := job.Run(t.Context(), nil); err != nil || calls != 1 {
			t.Fatalf("calls %d err %v", calls, err)
		}
		return
	}
	t.Fatal("wallet watch missing")
}
