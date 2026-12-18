// Bind the optional billing authority before starting ordinary ledger recovery.
package taskworker

import (
	"sync/atomic"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"
)

// A taskworker may be given the shared primary and authenticated K-112 billing
// reader at startup. Recovery needs no remote invocation or new provider quote.
var computeTeeRecovery atomic.Pointer[computeservice.ComputeEngine]

// Install before starting the worker. With no approved account there is no run.
func InstallComputeTeeRecovery(engine *computeservice.ComputeEngine) {
	computeTeeRecovery.Store(engine)
}

// Run the admitted operation's billing lookup before the ordinary expiry pass.
// Workers without the pending table never read it.
func installComputeTeeRecoveryRun(deps *work.ComputeJobDeps, linked func(string) bool) {
	if engine := computeTeeRecovery.Load(); engine != nil && linked(work.ComputeJobGroupProviders) {
		deps.TeeRecoverRun = engine.RecoverTeeCharges
	}
}
