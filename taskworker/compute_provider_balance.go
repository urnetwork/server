// compute_provider_balance in taskworker (DESIGN-COMPUTE §10.4, §14.5; GAMMA-M12-10): the hourly read of each account
// compute_gamma.yml lists, through that provider's own adapter, against its forecast, the enclaves running at it included.
//
//	installed   where this binary links the charges and the providers' ledger, and the file lists an account this worker
//	            reads whose adapter this release enables in this env; so a deployment that pays no provider, or enables
//	            none, starts no chain. The file and the release are read at the worker's start
//	each run    reads the file again, so a changed payment is in the next hour's read, and builds the registry over it
//	hosts       a provider paid in gamma is asked at the API host the newest verified policy pins (§5.4): the one this
//	            process follows (controller.InstalledComputePolicy), or another it gives with
//	            InstallComputePolicySource; with none that account is unreadable and pages so
//	keys        the adapters' sections of compute-providers.yml in this worker's vault, which alone of the block's files
//	            the adapters may name. No K_P: its signer is on the computeservice hosts alone (§10.5), which read the
//	            accounts that need it (computeservice.ComputeHostBalanceProviders)
//
// It reads balances, and takes a provider that left a gamma payment uncredited for 48 hours out of the catalog (§10.9).
// It can sign, submit and top up nothing.
package taskworker

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
)

// The source given in place of the policy this process follows, nil for none.
var computePolicySource atomic.Pointer[func() *sidecar.ComputePolicy]

// Gives this process's compute jobs a policy source of its own, read anew at each use, in place of the policy the
// process follows; nil takes it away. Install before the worker starts.
func InstallComputePolicySource(source func() *sidecar.ComputePolicy) {
	if source == nil {
		computePolicySource.Store(nil)
		return
	}
	computePolicySource.Store(&source)
}

// The installed source's policy, else the newest one this process follows, nil where there is none.
func installedComputePolicy() *sidecar.ComputePolicy {
	if source := computePolicySource.Load(); source != nil {
		return (*source)()
	}
	return controller.InstalledComputePolicy()
}

// What the balance check runs on. Each nil or empty takes the process's own.
type ComputeProviderBalanceArgs struct {
	// The adapters this release enables and in which envs. nil: computeservice.DefaultComputeProviderSettings, its env
	// this process's.
	Providers *computeservice.ComputeProviderSettings
	// nil: computeservice.DefaultComputeProviderBalanceSettings, and the treasury's defaults.
	Settings *computeservice.ComputeProviderBalanceSettings
	Treasury *computeservice.GammaTreasurySettings
	// The accounts, read anew on every run. nil: compute_gamma.yml.
	Config func() (*computeservice.GammaTreasuryConfig, error)
	// The adapters' credentials file. nil: compute-providers.yml from this worker's vault, and no other.
	SecretFile func(name string) ([]byte, error)
	// What the running enclaves cost at each provider, for its forecast. nil: the enclaves' rows, where this binary links
	// them, else nothing.
	Rates computeservice.ComputeTreasuryEnclaveRates
	// The newest verified compute policy. nil: the one InstallComputePolicySource gives, else the one this process
	// follows.
	Policy func() *sidecar.ComputePolicy
	// What the adapters reach their providers with. nil: the standard transport, each call under its own bound.
	HttpClient *http.Client
	// The registry over a run's settings. nil: computeservice.NewComputeProviderRegistry, without K_P's signer.
	Registry func(settings *computeservice.ComputeProviderSettings) (computeservice.ComputeProviderBalanceRegistry, error)
	// The process's Env, asked at each run. nil: operator's global one.
	Env func() operator.Env
	// nil: the wall clock.
	Clock sidecar.Clock
}

// The balance check over args. Safe for concurrent use.
type ComputeProviderBalanceRun struct {
	args      ComputeProviderBalanceArgs
	stateLock sync.Mutex
	// the gauges, made once so an older occurrence delivered late changes nothing (NewComputeProviderBalanceGauges)
	deliver func(context.Context, computeservice.ComputeProviderBalanceObservation) error
	// set with deliver
	alarms sidecar.MetricsCounter
}

func NewComputeProviderBalanceRun(args *ComputeProviderBalanceArgs) *ComputeProviderBalanceRun {
	self := &ComputeProviderBalanceRun{}
	if args != nil {
		self.args = *args
	}
	if self.args.Treasury == nil {
		self.args.Treasury = computeservice.DefaultGammaTreasurySettings()
	}
	if self.args.Config == nil {
		treasury := self.args.Treasury
		self.args.Config = func() (*computeservice.GammaTreasuryConfig, error) { return readComputeWatchConfig(treasury) }
	}
	if self.args.SecretFile == nil {
		self.args.SecretFile = computeProviderCredentialsFile
	}
	if self.args.Policy == nil {
		self.args.Policy = installedComputePolicy
	}
	if self.args.Env == nil {
		self.args.Env = operator.GlobalEnv
	}
	if self.args.Registry == nil {
		self.args.Registry = self.registry
	}
	return self
}

// The adapters' credentials file from this worker's vault. An adapter can name no other of the block's files. The error
// names the file and nothing it holds.
func computeProviderCredentialsFile(name string) ([]byte, error) {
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

// base's adapter settings with config's payments, a copy: nil takes this release's, and the env the process's where they
// name none.
func computeProviderSettingsPaying(base *computeservice.ComputeProviderSettings, config *computeservice.GammaTreasuryConfig) *computeservice.ComputeProviderSettings {
	settings := computeservice.DefaultComputeProviderSettings()
	if base != nil {
		copied := *base
		settings = &copied
	}
	if settings.Environment == "" {
		if env, err := server.Env(); err == nil {
			settings.Environment = env
		}
	}
	settings.Payments = config.Payments()
	return settings
}

// The providers' registry of one run, over the process's Postgres.
func (self *ComputeProviderBalanceRun) registry(settings *computeservice.ComputeProviderSettings) (computeservice.ComputeProviderBalanceRegistry, error) {
	return computeservice.NewComputeProviderRegistry(&computeservice.ComputeProviderRegistryArgs{
		Settings:   settings,
		Db:         func() (operator.Db, error) { return self.args.Env().Db() },
		Policy:     self.args.Policy,
		SecretFile: self.args.SecretFile,
		HttpClient: self.args.HttpClient,
		Clock:      self.args.Clock,
		Log:        evsBudgetLogger{},
	})
}

// Whether the file lists an account this worker reads whose adapter this release enables here. A file that does not
// parse is due too, so its chain runs, fails and waits where it is seen rather than never starting.
func (self *ComputeProviderBalanceRun) Due() bool {
	config, err := self.args.Config()
	if err != nil {
		glog.Errorf("[computejobs]compute_gamma.yml does not read, so compute_provider_balance's runs fail and wait: %v\n", err)
		return true
	}
	elsewhere := computeservice.ComputeHostBalanceProviders(config)
	settings := computeProviderSettingsPaying(self.args.Providers, config)
	for _, id := range config.Providers() {
		if !elsewhere[id] && settings.Enabled(id) {
			return true
		}
	}
	return false
}

// The gauges over env's metrics, made at the first run that has them.
func (self *ComputeProviderBalanceRun) gauges(env operator.Env) (func(context.Context, computeservice.ComputeProviderBalanceObservation) error, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.deliver == nil {
		metrics, err := env.Metrics()
		if err != nil {
			return nil, err
		}
		self.deliver = computeservice.NewComputeProviderBalanceGauges(metrics)
		self.alarms = metrics.Counter("urnetwork_compute_alarms_total", "compute faults that alarm, by kind", "kind")
	}
	return self.deliver, nil
}

// One hour's read of every account that is this worker's.
func (self *ComputeProviderBalanceRun) Run(ctx context.Context) error {
	config, err := self.args.Config()
	if err != nil {
		return err
	}
	env := self.args.Env()
	deliver, err := self.gauges(env)
	if err != nil {
		return err
	}
	providers, err := self.args.Registry(computeProviderSettingsPaying(self.args.Providers, config))
	if err != nil {
		return err
	}
	alarm := func(kind string, format string, args ...any) {
		self.alarms.Add(1, kind)
		glog.Errorf("[computejobs]"+format+"\n", args...)
	}
	return computeservice.ComputeProviderBalanceJob{
		Env: env, Config: config, Rates: self.args.Rates, Providers: providers, Elsewhere: computeservice.ComputeHostBalanceProviders(config),
		Deliver: deliver, Treasury: self.args.Treasury, Settings: self.args.Settings, Clock: self.args.Clock, Alarm: alarm,
	}.Run(ctx)
}

// Only a worker whose binary links the charges and the providers' ledger, with an account to read, checks balances.
func installComputeProviderBalanceRun(deps *work.ComputeJobDeps, linked func(string) bool, run *ComputeProviderBalanceRun) {
	if run.args.Rates == nil && linked(work.ComputeJobGroupEnclaves) {
		run.args.Rates = computeservice.EnclaveProviderRates{}
	}
	if linked(work.ComputeJobGroupLedger) && linked(work.ComputeJobGroupProviders) && run.Due() {
		deps.ProviderBalanceRun = run.Run
	}
}
