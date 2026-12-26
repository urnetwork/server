// compute_direct_settle's run, bound once a process where this env enables a provider that is called directly
// (DESIGN-COMPUTE §14.5, §6.6). engy and SayGM are the two, and neither is enabled in any env until it has agreed in
// writing (§4.7): until then nothing is installed, so the job has no schedule and fails nothing. Enabling one in
// computeservice.DefaultComputeProviderSettings brings the run back with the next start.
//
// It reads the providers' own usage lookups with compute-providers.yml from this service's vault, and settles or
// releases holds in the customers' ledger. It holds no hotkey: compute_gamma.yml lists their public addresses.
package taskworker

import (
	"context"
	"sync"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecarhost"
)

// Installs the run where this binary links the ledger's and the providers' tables and providers enables a direct
// provider, until ctx ends. One that does not build is logged and leaves the job off its schedule, and
// compute_op_recover's day still releases every hold left open.
func installComputeDirectSettleRun(ctx context.Context, lifetime *sync.WaitGroup, providers *computeservice.ComputeProviderSettings, linked func(string) bool) {
	if !linked(work.ComputeJobGroupLedger) || !linked(work.ComputeJobGroupProviders) || !computeservice.ComputeDirectProviderOpen(providers) {
		return
	}
	treasury, err := controller.ReadComputeTreasuryConfig(nil)
	if err != nil {
		glog.Errorf("[computejobs]%s did not read, so direct calls are not settled: %v\n", computeservice.GammaTreasuryConfigFileName, err)
		return
	}
	policies, err := computeservice.NewComputePolicyHolder(&computeservice.ComputePolicyHolderArgs{
		Redis: sidecarhost.NewRedis(nil), Log: evsBudgetLogger{}, Environment: providers.Environment,
	})
	if err != nil {
		glog.Errorf("[computejobs]the direct settlement's policy holder did not build: %v\n", err)
		return
	}
	run, err := computeservice.NewComputeDirectSettleRun(&computeservice.ComputeDirectSettleRunArgs{
		Env: operator.GlobalEnv(), Policy: policies.Policy, Providers: providers.WithTreasury(treasury), Config: treasury,
		SecretFile: computeProvidersSecretFile, Log: evsBudgetLogger{},
	})
	if err != nil {
		glog.Errorf("[computejobs]the direct settlement's run did not build: %v\n", err)
		return
	}
	lifetime.Go(func() { policies.Run(ctx) })
	remove := work.InstallComputeDirectSettle(run)
	lifetime.Go(func() {
		<-ctx.Done()
		remove()
	})
}

// Which providers this process's env enables, before what the treasury's file says of them.
func computeEnvProviderSettings() *computeservice.ComputeProviderSettings {
	providers := computeservice.DefaultComputeProviderSettings()
	providers.Environment, _ = server.Env()
	return providers
}
