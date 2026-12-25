// The hourly read of the compute providers' prices, bound once a process (DESIGN-COMPUTE §4.7, §9.4, §14.5): each
// enabled provider's catalog, stored, and the catalog version every model's and room's price comes from. Without it
// nothing remote has a price, so nothing remote is sold.
//
// It works only under a signed compute policy, which the process holds itself (computeservice's policy_holder.go), and
// reads the providers' credentials from compute-providers.yml in this service's vault, where the block's config names
// it, at each call that needs one. It moves no money and orders nothing.
package taskworker

import (
	"context"
	"fmt"
	"sync"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecarhost"
)

// Installs the run where this binary links the ledger's and the providers' tables, until ctx ends. One that does not
// build leaves the job failing and waiting, as a job without its logic does.
func installComputeProviderPricesRun(ctx context.Context, lifetime *sync.WaitGroup, linked func(string) bool) {
	if !linked(work.ComputeJobGroupLedger) || !linked(work.ComputeJobGroupProviders) {
		return
	}
	run, policies, err := newComputeProviderPricesRun(operator.GlobalEnv())
	if err != nil {
		glog.Errorf("[computejobs]the provider prices' run did not build: %v\n", err)
		return
	}
	lifetime.Go(func() { policies.Run(ctx) })
	remove := work.InstallComputeProviderPrices(run)
	lifetime.Go(func() {
		<-ctx.Done()
		remove()
	})
}

// The run over env and the holder of the policy it works under, which reads nothing until it is run.
func newComputeProviderPricesRun(env operator.Env) (func(context.Context) error, *computeservice.ComputePolicyHolder, error) {
	environment, _ := server.Env()
	policies, err := computeservice.NewComputePolicyHolder(&computeservice.ComputePolicyHolderArgs{
		Redis: sidecarhost.NewRedis(nil), Log: evsBudgetLogger{}, Environment: environment,
	})
	if err != nil {
		return nil, nil, err
	}
	providers := computeservice.DefaultComputeProviderSettings()
	providers.Environment = environment
	// a file that does not read leaves the providers it opens closed, and the others' prices are read regardless
	treasury, err := controller.ReadComputeTreasuryConfig(nil)
	if err != nil {
		glog.Errorf("[computejobs]%s did not read, so Chutes' prices are not read: %v\n", computeservice.GammaTreasuryConfigFileName, err)
	}
	providers = providers.WithTreasury(treasury)
	args := &computeservice.ComputeProviderPricesRunArgs{
		Env: env, Policy: policies.Policy, Providers: providers, SecretFile: computeProvidersSecretFile,
		Metrics: sidecarhost.NewMetrics(), Log: evsBudgetLogger{},
	}
	if engine := computeTeeRecovery.Load(); engine != nil {
		// The approved account's own gate. With none installed no TEE model is listed.
		args.TeeEligibility = engine.ChutesUsdcGateUntil
	} else if treasury != nil {
		// Chutes' gate as the compute hosts ask it, from the recorded gate and the balance they read: this process holds no
		// signer of its own, and the hosts check everything again at each call.
		gate, err := computeservice.NewChutesGammaAuthority(&computeservice.ChutesGammaAuthorityArgs{Env: env, Config: treasury, Providers: providers})
		if err != nil {
			glog.Infof("[computejobs]no private model of Chutes' is listed: %v\n", err)
		} else {
			args.TeeEligibility = gate.GateUntil
		}
	}
	run, err := computeservice.NewComputeProviderPricesRun(args)
	return run, policies, err
}

// compute-providers.yml from this service's vault, and no other file. The error names the file and nothing it holds.
func computeProvidersSecretFile(name string) ([]byte, error) {
	if name != computeservice.ComputeProvidersSecretFileName {
		return nil, fmt.Errorf("%s is not the compute providers' file", name)
	}
	resource, err := server.Vault.SimpleResource(name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil, fmt.Errorf("%s did not read", name)
	}
	return data, nil
}
