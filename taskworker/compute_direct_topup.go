// Bind the optional read-only provider job before registering its hourly schedule.
package taskworker

import (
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

// Keep the task name bound on every worker. Only a process with the approved
// balance read starts an hourly chain, and that chain cannot transfer money.
func installComputeDirectTopUpRun(deps *work.ComputeJobDeps) {
	if job := directTopUpJob.Load(); job != nil {
		deps.DirectTopUpRun = job.Run
		deps.Settings.DirectTopUpInterval = job.BalanceReadInterval()
	}
}
