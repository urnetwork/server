package taskworker

import (
	"context"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"
)

// While no provider that is called directly is enabled, the worker neither schedules the direct settlement nor the
// top-up of a provider's balance, so neither fails; a worker that installed the settlement's run starts its chain.
func TestTheDirectJobsWaitForAProvider(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	everyGroup := func(group string) bool { return true }
	queuedNames := func() map[string]int {
		runtime, tasks := newTestComputeJobRuntime(clock, everyGroup, map[string]*work.Job{})
		deps := &work.ComputeJobDeps{Settings: runtime.settings}
		installComputeDirectTopUpRun(deps)
		remove := work.InstallComputeJobDeps(deps)
		defer remove()
		ctx, cancel := context.WithCancel(t.Context())
		var lifetime sync.WaitGroup
		runtime.start(ctx, &lifetime)
		cancel()
		lifetime.Wait()
		names := map[string]int{}
		for _, request := range tasks.queued() {
			names[request.Name] += 1
		}
		return names
	}

	for _, env := range []string{"local", "canary", "main"} {
		providers := computeservice.DefaultComputeProviderSettings()
		providers.Environment = env
		ctx, cancel := context.WithCancel(t.Context())
		var lifetime sync.WaitGroup
		installComputeDirectSettleRun(ctx, &lifetime, providers, everyGroup)
		names := queuedNames()
		cancel()
		lifetime.Wait()
		if names[work.ComputeJobTaskName(work.ComputeJobDirectSettle)] != 0 || names[work.ComputeJobTaskName(work.ComputeJobDirectTopUp)] != 0 {
			t.Fatalf("in %s a direct job started with no provider open: %v", env, names)
		}
		if names[work.ComputeJobTaskName(work.ComputeJobOpRecover)] != 1 {
			t.Fatalf("in %s compute_op_recover, which releases holds left open, did not start: %v", env, names)
		}
	}

	remove := work.InstallComputeDirectSettle(func(context.Context) error { return nil })
	defer remove()
	if names := queuedNames(); names[work.ComputeJobTaskName(work.ComputeJobDirectSettle)] != 1 {
		t.Fatalf("an installed settlement did not start: %v", names)
	}
}
