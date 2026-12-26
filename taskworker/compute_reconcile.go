// The providers' part of compute_reconcile, bound once a process (DESIGN-COMPUTE §10.7, §14.5): each closed day's
// charges at cost against the provider's bill and what we paid it, a gap over 1% opening the provider's review, and the
// two gauges the monitor's compute-reconcile-gap and compute-margin-low read, set in every taskworker. The providers
// are those compute_gamma.yml lists and those charged for, so one that opens later is compared from its first charge.
//
// It reads Postgres alone: it holds no provider's credentials, calls none and moves no money. Web search's day isn't
// among its steps yet, since this service holds no client of the search signer.
package taskworker

import (
	"context"
	"sync"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecarhost"
)

// Installs the run and sets its gauges where this binary links the ledger's and the providers' tables, until ctx ends.
// One that does not build leaves the job failing and waiting, as a job without its logic does.
func installComputeReconcileRun(ctx context.Context, lifetime *sync.WaitGroup, settings *work.ComputeJobSettings, linked func(string) bool) {
	if !linked(work.ComputeJobGroupLedger) || !linked(work.ComputeJobGroupProviders) {
		return
	}
	run, err := newComputeReconcileRun(operator.GlobalEnv(), settings, sidecarhost.NewMetrics())
	if err != nil {
		glog.Errorf("[computejobs]the providers' reconciliation did not build: %v\n", err)
		return
	}
	remove := work.InstallComputeReconcile(run.Run)
	lifetime.Go(func() { run.Watch(ctx) })
	lifetime.Go(func() {
		<-ctx.Done()
		remove()
	})
}

// The run over env, its day closing at the job's own time.
func newComputeReconcileRun(env operator.Env, settings *work.ComputeJobSettings, metrics sidecar.Metrics) (*computeservice.ComputeReconcileRun, error) {
	// a file that does not read leaves the providers charged for, which are compared regardless
	treasury, err := controller.ReadComputeTreasuryConfig(nil)
	if err != nil {
		glog.Errorf("[computejobs]%s did not read, so only providers with charges or payments are reconciled: %v\n",
			computeservice.GammaTreasuryConfigFileName, err)
	}
	reconcile := computeservice.DefaultGammaReconcileSettings()
	reconcile.TimeOfDay = settings.ReconcileTimeOfDay
	return computeservice.NewComputeReconcileRun(&computeservice.ComputeReconcileRunArgs{
		Env: env, Config: treasury, Metrics: metrics, Settings: reconcile, Log: evsBudgetLogger{},
	})
}
