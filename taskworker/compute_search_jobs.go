// Web search's minute, five-minute and hourly runs, bound once a process (DESIGN-COMPUTE §14.5, §21.5, §21.8): the
// holds of searches no report reached released within the hour, each search's rows deleted before they are 72 hours
// old, and each closed hour of outcomes counted. They read Postgres and the main Redis alone, order nothing and hold
// no provider's credentials, so they run whether or not search is sold: rows an earlier sale left still go in time.
package taskworker

import (
	"context"
	"sync"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/sidecarhost"
)

// The search's row of compute_op_recover is registered once a process: a second source for a kind panics.
var registerComputeSearchRecoverOnce sync.Once

// Installs the runs where this binary links the ledger's and the providers' tables, until ctx ends. Ones that do not
// build leave their jobs failing and waiting, as a job without its logic does.
func installComputeSearchRuns(ctx context.Context, lifetime *sync.WaitGroup, linked func(string) bool) {
	if !linked(work.ComputeJobGroupLedger) || !linked(work.ComputeJobGroupProviders) {
		return
	}
	runs, recover, err := newComputeSearchRuns(operator.GlobalEnv(), sidecarhost.NewRedis(nil), sidecarhost.NewMetrics())
	if err != nil {
		glog.Errorf("[computejobs]web search's runs did not build: %v\n", err)
		return
	}
	registerComputeSearchRecoverOnce.Do(func() {
		sidecarcontroller.RegisterComputeRecoverSource(model.ComputeChargeKindWebSearch, recover)
	})
	remove := work.InstallComputeSearchJobs(runs)
	lifetime.Go(func() {
		<-ctx.Done()
		remove()
	})
}

// The three runs and the recovery's source over env, {cmpo}'s Redis and the metrics their pages count in.
func newComputeSearchRuns(env operator.Env, redis sidecar.Redis, metrics sidecar.Metrics) (*work.ComputeSearchJobRuns, sidecarcontroller.ComputeRecoverSource, error) {
	args := computeservice.ComputeSearchJobArgs{Env: env, Metrics: metrics, Log: evsBudgetLogger{}}
	tickets, err := computeservice.NewComputeSearchTicketsJob(&args)
	if err != nil {
		return nil, nil, err
	}
	purge, err := computeservice.NewComputeSearchPurgeJob(&args)
	if err != nil {
		return nil, nil, err
	}
	outcomes, err := computeservice.NewComputeSearchOutcomesJob(&computeservice.ComputeSearchOutcomesJobArgs{ComputeSearchJobArgs: args, Redis: redis})
	if err != nil {
		return nil, nil, err
	}
	recover, err := computeservice.NewComputeSearchRecoverSource(&args)
	if err != nil {
		return nil, nil, err
	}
	return &work.ComputeSearchJobRuns{
		Tickets:  func(ctx context.Context) error { _, err := tickets.Run(ctx); return err },
		Purge:    func(ctx context.Context) error { _, err := purge.Run(ctx); return err },
		Outcomes: func(ctx context.Context) error { _, err := outcomes.Run(ctx); return err },
	}, recover, nil
}
