// The providers' part of compute_reconcile, bound once a process (DESIGN-COMPUTE §10.7, §14.5): each closed day's
// charges at cost against the provider's bill and what we paid it, a gap over 1% opening the provider's review, and the
// two gauges the monitor's compute-reconcile-gap and compute-margin-low read, set in every taskworker. The providers
// are those compute_gamma.yml lists and those charged for, so one that opens later is compared from its first charge.
//
// It reads Postgres alone: it holds no provider's credentials, calls none and moves no money. After it, the same day,
// comes the review of web search's volume, which counts the networks new to paying that reached their search cap day
// after day into the monitor's compute-search-volume-review; `sidecarctl compute search-review` names them. Web
// search's day against the signer's totals is the broker's, which alone holds the signer's client.
package taskworker

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecarhost"
)

// Gives deps the run, and sets its gauges until ctx ends, where this binary links the ledger's and the providers'
// tables. One that does not build leaves the job failing and waiting, as a job without its logic does.
func installComputeReconcileRun(ctx context.Context, lifetime *sync.WaitGroup, deps *work.ComputeJobDeps, linked func(string) bool) {
	if !linked(work.ComputeJobGroupLedger) || !linked(work.ComputeJobGroupProviders) {
		return
	}
	run, err := newComputeReconcileRun(operator.GlobalEnv(), deps.Settings, sidecarhost.NewMetrics())
	if err != nil {
		glog.Errorf("[computejobs]the providers' reconciliation did not build: %v\n", err)
		return
	}
	review, err := computeservice.NewComputeSearchVolumeReview(&computeservice.ComputeSearchVolumeReviewArgs{
		Env: operator.GlobalEnv(), Metrics: sidecarhost.NewMetrics(),
	})
	if err != nil {
		glog.Errorf("[computejobs]the review of web search's volume did not build: %v\n", err)
		return
	}
	deps.ReconcileRun = computeReconcileThenReview(run.Run, review.Run)
	lifetime.Go(func() { run.Watch(ctx) })
}

// reconcile, then review, whose flags its own alarm counts. A review is run after a reconciliation that failed too.
func computeReconcileThenReview(
	reconcile work.ComputeReconcileStep,
	review func(ctx context.Context) ([]*computeservice.ComputeSearchVolumeFlag, error),
) work.ComputeReconcileStep {
	return func(ctx context.Context, day time.Time) error {
		reconcileErr := reconcile(ctx, day)
		_, err := review(ctx)
		return errors.Join(reconcileErr, err)
	}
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
