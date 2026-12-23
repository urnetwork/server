// compute_reconcile in taskworker (DESIGN-COMPUTE §10.7, §14.5): the provider report over the process's own ledger. It
// needs no provider credential: a provider without a bill export here is compared by the balances the hourly check
// recorded. This worker holds neither the search signer's client nor a direct provider's usage lookup, so the one step
// it installs beside the report is the retention of the providers' own-unit requests (compute-1's ttl).
package taskworker

import (
	"context"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"
)

// Only a worker whose binary links the providers' ledger reports on it.
func installComputeReconcileRun(deps *work.ComputeJobDeps, linked func(string) bool) {
	if linked(work.ComputeJobGroupProviders) {
		deps.ReconcileRun = runComputeReconcile
		deps.ReconcileSteps = append(deps.ReconcileSteps, pruneComputeUsdcRequests)
	}
}

// Deletes the compute_usdc_request rows past compute-1's 90 days, by the age they have now: a retried day takes no row
// earlier.
func pruneComputeUsdcRequests(ctx context.Context, day time.Time) error {
	_, err := controller.ComputeUsdcRequestsPrune(operator.GlobalEnv(), ctx, model.DefaultComputeLedgerSettings(), time.Now())
	return err
}

// Reads compute_gamma.yml on every run, so a provider added or paid another way is in the next day's report.
func runComputeReconcile(ctx context.Context, day time.Time) error {
	treasury := computeservice.DefaultGammaTreasurySettings()
	config, err := readComputeWatchConfig(treasury)
	if err != nil {
		return err
	}
	return computeservice.ComputeProviderReconcileJob{
		Env: operator.GlobalEnv(), Config: config, Treasury: treasury, Log: evsBudgetLogger{},
	}.Run(ctx, day)
}
