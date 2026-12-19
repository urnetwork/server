// Bind the optional read-only provider job before registering its hourly schedule.
package taskworker

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"
)

// The approved provider and balance source, bound once before worker startup.
// No deployment supplies these by default (K-108, K-112).
var directTopUpJob atomic.Pointer[computeservice.ComputeDirectUsdTopUpJob]

// Supply a configured job to the next worker startup. A nil job disables its schedule.
func InstallComputeDirectTopUp(job *computeservice.ComputeDirectUsdTopUpJob) {
	directTopUpJob.Store(job)
}

// The Chutes K-112 read is independently installed. A gamma deployment never installs it.
var chutesFallbackTopUp atomic.Pointer[computeservice.ComputeChutesUsdcTopUpJob]

// Supply a verified fallback reader and operator page, or nil to leave the fallback unconfigured.
func InstallComputeChutesUsdcTopUp(job *computeservice.ComputeChutesUsdcTopUpJob) {
	chutesFallbackTopUp.Store(job)
}

// Keep the task name bound on every worker. Only a process with the approved
// balance read starts an hourly chain, and that chain cannot transfer money.
func installComputeDirectTopUpRun(deps *work.ComputeJobDeps) {
	if job := directTopUpJob.Load(); job != nil {
		deps.DirectTopUpRun = job.Run
		deps.Settings.DirectTopUpInterval = job.BalanceReadInterval()
	}
	if fallback := chutesFallbackTopUp.Load(); fallback != nil {
		usd := deps.DirectTopUpRun
		deps.DirectTopUpRun = func(ctx context.Context) error {
			var err error
			if usd != nil {
				err = usd(ctx)
			}
			return errors.Join(err, fallback.Run(ctx))
		}
	}
}
