package taskworker

// compute_provider_prices in taskworker (DESIGN-COMPUTE §14.5, §6.3, §48.12): the logic is computeservice's, an engine
// sidecar/work may not import (§4.4), so this process builds the job over its Env and the policy it follows
// (controller.NewComputeProviderPricesRun) and installs its run before its chain starts. Without the install each run
// fails and waits.

import (
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/controller"
)

// Installs the job's run where this binary links the providers' group. Answers what removes it, never nil. An error
// leaves nothing installed. args may be nil.
func installComputeProviderPricesRun(args *controller.ComputeProviderPricesArgs, linked func(group string) bool) (func(), error) {
	if !linked(work.ComputeJobGroupProviders) {
		return func() {}, nil
	}
	run, err := controller.NewComputeProviderPricesRun(args)
	if err != nil {
		return func() {}, err
	}
	return work.InstallComputeProviderPrices(run), nil
}
