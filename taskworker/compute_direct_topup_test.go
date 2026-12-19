// A synthetic worker schedules only the configured balance read.
package taskworker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"
)

// A nonzero transfer, a provider address or any other payload cannot be injected
// into a balance tick. No configured account means no hourly schedule.
func TestComputeDirectTopUpTask(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	job := work.RegisteredJob(work.ComputeJobDirectTopUp)
	if job == nil {
		t.Fatal("compute_direct_topup is not bound")
	}
	taskName := work.ComputeJobTaskName(job.Name)
	if taskName != "compute.direct_topup" {
		t.Fatal(taskName)
	}
	if _, err := job.Run(ctx, nil); !errors.Is(err, work.ErrComputeJobDepsNotInstalled) {
		t.Fatalf("unconfigured tick: %v", err)
	}
	if _, err := job.Run(ctx, []byte("pay")); !errors.Is(err, work.ErrComputeJobArgs) {
		t.Fatalf("tick with data: %v", err)
	}
	for _, installed := range []bool{false, true} {
		runtime, tasks := newTestComputeJobRuntime(clock, func(group string) bool { return group == work.ComputeJobGroupProviders }, map[string]*work.Job{job.Name: job})
		deps := &work.ComputeJobDeps{Settings: runtime.settings}
		calls := 0
		if installed {
			settings := computeservice.DefaultComputeDirectUsdSettings()
			settings.Provider = computeservice.ComputeProviderIdReference
			settings.AccountId = "fixture"
			balance, err := computeservice.NewComputeDirectUsdTopUpJob(&computeservice.ComputeDirectUsdTopUpJobArgs{Settings: settings, Clock: clock, Metrics: sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil).Metrics})
			if err != nil {
				t.Fatal(err)
			}
			InstallComputeDirectTopUp(balance)
			defer InstallComputeDirectTopUp(nil)
		}
		installComputeDirectTopUpRun(deps)
		if installed != (deps.DirectTopUpRun != nil) {
			t.Fatal("unexpected installation")
		}
		if installed {
			// Exercise scheduling separately from the installed read, whose
			// payment, store and adapter are covered on the private stack.
			deps.DirectTopUpRun = func(context.Context) error { calls++; return nil }
		}
		remove := work.InstallComputeJobDeps(deps)
		defer remove()
		runtime.register()
		var lifetime sync.WaitGroup
		runtime.start(ctx, &lifetime)
		nameCount := 0
		for _, queued := range tasks.queued() {
			if queued.Name == taskName {
				nameCount++
				if queued.OnceKey != taskName || !queued.RunAt.Equal(clock.Now()) {
					t.Fatalf("first tick: %+v", queued)
				}
			}
		}
		if !installed {
			if nameCount != 0 {
				t.Fatal("scheduled on a disabled worker")
			}
			remove()
			continue
		}
		if nameCount != 1 {
			t.Fatalf("%d top-up chains", nameCount)
		}
		if err := tasks.function(taskName)(ctx, nil); err != nil || calls != 1 {
			t.Fatalf("tick: %v calls %d", err, calls)
		}
		queued := tasks.queued()
		next := queued[len(queued)-1]
		if next.Name != taskName || next.OnceKey != taskName || !next.RunAt.Equal(clock.Now().Add(time.Hour)) {
			t.Fatalf("next tick: %+v", next)
		}
		cancel()
		lifetime.Wait()
	}
}

// A fallback-only worker reaches the read-only K-112 job on the existing tick. A missing
// verifier makes the run fail and cannot become a payment or an automatic switch.
func TestComputeDirectTopUpTaskUsdcFallback(t *testing.T) {
	deps := &work.ComputeJobDeps{Settings: work.DefaultComputeJobSettings()}
	InstallComputeChutesUsdcTopUp(&computeservice.ComputeChutesUsdcTopUpJob{})
	defer InstallComputeChutesUsdcTopUp(nil)
	installComputeDirectTopUpRun(deps)
	if deps.DirectTopUpRun == nil || deps.DirectTopUpRun(t.Context()) == nil {
		t.Fatal("worker did not reach the fallback's approval check")
	}
}
