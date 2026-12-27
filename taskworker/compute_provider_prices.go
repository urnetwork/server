// compute_provider_prices in taskworker (DESIGN-COMPUTE §14.5, §6.3, §48.12): the logic is computeservice's, an engine
// sidecar/work may not import (§4.4), so this process builds the job over its Env and the policy it follows
// (controller.NewComputeProviderPricesRun) and installs its run before its chain starts. Without the install each run
// fails and waits, nothing remote has a price, and nothing remote is sold.
package taskworker

import (
	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar/computeservice"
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

// Until when Chutes' own gate passes, for the private models the job lists: the approved account's where this worker
// was given one, else the gate the compute hosts ask, from the recorded gate and the balance they read, since this
// process holds no signer of its own and the hosts check everything again at each call. nil where compute_gamma.yml pays
// Chutes in no such way, so the job asks the gate installed with the policy.
func computeProviderPricesGate(env operator.Env) computeservice.ComputeCatalogTeeEligibility {
	if engine := computeTeeRecovery.Load(); engine != nil {
		return engine.ChutesUsdcGateUntil
	}
	treasury, err := controller.ReadComputeTreasuryConfig(nil)
	if err != nil {
		glog.Errorf("[computejobs]%s did not read, so no private model of Chutes' is listed: %v\n", computeservice.GammaTreasuryConfigFileName, err)
		return nil
	}
	if treasury == nil {
		return nil
	}
	gate, err := computeservice.NewChutesGammaAuthority(&computeservice.ChutesGammaAuthorityArgs{
		Env: env, Config: treasury, Providers: computeProviderSettingsPaying(nil, treasury).WithTreasury(treasury),
	})
	if err != nil {
		glog.Infof("[computejobs]no private model of Chutes' is listed: %v\n", err)
		return nil
	}
	return gate.GateUntil
}
