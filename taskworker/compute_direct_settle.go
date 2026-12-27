// compute_direct_settle in taskworker (DESIGN-COMPUTE §14.5, §6.6's step 4, §9.7): the logic is computeservice's, an
// engine sidecar/work may not import (§4.4), so this process builds the job over its Env and installs its run
// (work.InstallComputeDirectSettle) before its chain starts. Without the install each run fails and waits, and a direct
// call whose receipt was lost keeps its hold until compute_op_recover releases it, its day over.
//
//	K_P         each provider's from compute_gamma.yml, public (§10.5), read again at each run. It names the Redis keys
//	            the broker keeps the provider's calls under, so a provider the file gives none was signed no direct call
//	adapters    the registry the balance check builds, for the providers this release enables here whose rows were gated,
//	            asked at the API host the newest verified policy pins (§5.4). It is given no credentials file: a usage
//	            lookup needs none
//	signer      a usage lookup is a request under URnetwork's account, signed by K_P (§6.6). Its secret stays with the
//	            signer on the computeservice hosts (§10.5): this process signs through the interface the broker does
//	            (computeservice.ComputeHotkeySigner), given with InstallComputeHotkeySigner, and holds no key. The
//	            process's own is a client of the compute block's signing route (computesign), where the environment
//	            gives its URL and vault the bearer (installComputeHotkeyClient)
//
// The run is installed only where this release enables a provider that is called directly here: until engy or SayGM has
// agreed in writing (§4.7) none is, so the job has no schedule and fails nothing, and the env that enables one has it
// from its next start. A deployment whose policy pins no such provider, and whose file gives no K_P, has nothing to
// settle: its runs end at once. One that names a provider this process cannot ask pages and fails each run: that
// provider's calls stay held and uncharged, no lookup is marked failing, which would stop the broker's new calls for a
// fault that is this process's own, and each is released at no charge when its day ends.
package taskworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/computesign"
)

var (
	// The job waits on this one without paging, as compute_provider_prices does: a worker that restarts follows no policy
	// yet.
	errComputeDirectNoPolicy = fmt.Errorf("this process holds no verified compute policy: %w", sidecar.ErrComputePolicyUnconfirmed)
	errComputeDirectNoLine   = errors.New("the compute policy pins no direct line for it")
	errComputeDirectNoHotkey = errors.New("compute_gamma.yml gives it no api_key_hotkey")
	errComputeDirectNoSigner = errors.New("this process was given no signer for its K_P, which signs each usage lookup")
	errComputeDirectOtherKey = errors.New("its signer holds another K_P than compute_gamma.yml gives")
)

// The signer given to this process, nil for none.
var computeHotkeySigner atomic.Pointer[computeservice.ComputeHotkeySigner]

// Gives this process's compute jobs what signs a request of a provider under its K_P, the broker's own interface. No
// deployment gives one by default (installComputeHotkeyClient). nil takes it away. Install before the worker starts.
func InstallComputeHotkeySigner(signer computeservice.ComputeHotkeySigner) {
	if signer == nil {
		computeHotkeySigner.Store(nil)
		return
	}
	computeHotkeySigner.Store(&signer)
}

// The installed signer, nil for none.
func installedComputeHotkeySigner() computeservice.ComputeHotkeySigner {
	if signer := computeHotkeySigner.Load(); signer != nil {
		return *signer
	}
	return nil
}

// Installs the client of the compute block's signing route, where none is installed and this deployment gives both the
// block's URL and taskworker's bearer. With neither the jobs stay as they were, and compute_direct_settle says so once a
// provider needs one. Returns what takes it away.
func installComputeHotkeyClient(computeUrl string, credential func() (string, error)) func() {
	if computeUrl == "" || installedComputeHotkeySigner() != nil {
		return func() {}
	}
	bearer, err := credential()
	if err == nil {
		var client *computesign.Client
		if client, err = computesign.NewClient(&computesign.ClientArgs{ComputeUrl: computeUrl, Bearer: bearer}); err == nil {
			InstallComputeHotkeySigner(client)
			return func() { InstallComputeHotkeySigner(nil) }
		}
	}
	// names the part, never the bearer
	glog.Errorf("[computejobs]no usage lookup is signed for this process: %v\n", err)
	return func() {}
}

// What compute_direct_settle runs on. Each nil takes the process's own.
type ComputeDirectSettleArgs struct {
	// The process's Env, whose Redis holds the broker's calls and whose Postgres the ledger. nil: operator.GlobalEnv.
	Env func() operator.Env
	// compute_gamma.yml. nil: this env's, read at each run within Treasury's bounds.
	Config   func() (*computeservice.GammaTreasuryConfig, error)
	Treasury *computeservice.GammaTreasurySettings
	// The adapters this release enables and in which envs. nil: computeservice.DefaultComputeProviderSettings.
	Providers *computeservice.ComputeProviderSettings
	// nil: the policy this process follows, or the source given with InstallComputePolicySource.
	Policy func() *sidecar.ComputePolicy
	// nil: the one given with InstallComputeHotkeySigner.
	Signer computeservice.ComputeHotkeySigner
	// nil: the standard transport, each lookup bounded by the broker settings' DirectLookupTimeout.
	HttpClient *http.Client
	// The registry of one run. nil: computeservice.NewComputeProviderRegistry.
	Registry func(args *computeservice.ComputeProviderRegistryArgs) (computeservice.ComputeDirectSettleProviders, error)
	// nil: the ledger over Env.
	Ledger computeservice.ComputeDirectLedger
	// The broker's, which bound the calls it admitted. nil: computeservice.DefaultComputeBrokerSettings.
	Settings *computeservice.ComputeBrokerSettings
	// nil: glog.
	Log sidecar.Logger
}

// The settlement of direct calls over args. Safe for concurrent use.
type ComputeDirectSettleRun struct {
	args ComputeDirectSettleArgs
}

func NewComputeDirectSettleRun(args *ComputeDirectSettleArgs) *ComputeDirectSettleRun {
	self := &ComputeDirectSettleRun{}
	if args != nil {
		self.args = *args
	}
	if self.args.Env == nil {
		self.args.Env = operator.GlobalEnv
	}
	if self.args.Treasury == nil {
		self.args.Treasury = computeservice.DefaultGammaTreasurySettings()
	}
	if self.args.Config == nil {
		treasury := self.args.Treasury
		self.args.Config = func() (*computeservice.GammaTreasuryConfig, error) { return readComputeWatchConfig(treasury) }
	}
	if self.args.Policy == nil {
		self.args.Policy = installedComputePolicy
	}
	if self.args.Registry == nil {
		self.args.Registry = func(args *computeservice.ComputeProviderRegistryArgs) (computeservice.ComputeDirectSettleProviders, error) {
			return computeservice.NewComputeProviderRegistry(args)
		}
	}
	if self.args.Log == nil {
		self.args.Log = evsBudgetLogger{}
	}
	return self
}

// One run (see the file header). An error is a file that does not read, a direct provider this process cannot ask, or
// the job's own, the other providers' calls settled regardless.
func (self *ComputeDirectSettleRun) Run(ctx context.Context) error {
	config, err := self.args.Config()
	if err != nil {
		return fmt.Errorf("compute_direct_settle: compute_gamma.yml does not read, so no direct call is settled: %w", err)
	}
	signer := self.args.Signer
	if signer == nil {
		signer = installedComputeHotkeySigner()
	}
	settings := computeProviderSettingsPaying(self.args.Providers, config)
	asked := &computeDirectAsked{config: config, policy: self.args.Policy(), signer: signer}
	env := self.args.Env()
	errs := []error{}
	for _, id := range asked.named(settings) {
		if err := asked.unread(id); err != nil {
			self.alarm(env, id, err)
			errs = append(errs, fmt.Errorf("compute_direct_settle: %s cannot be asked about its calls: %w", id, err))
		}
	}
	if !asked.anyHotkey() {
		return errors.Join(errs...)
	}
	clock, err := env.Clock()
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	asked.registry, err = self.args.Registry(&computeservice.ComputeProviderRegistryArgs{
		Settings:     settings,
		Db:           env.Db,
		Policy:       self.args.Policy,
		HttpClient:   self.args.HttpClient,
		HotkeySigner: signer,
		Clock:        clock,
		Log:          self.args.Log,
	})
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	job, err := computeservice.NewComputeDirectSettleJob(&computeservice.ComputeDirectSettleJobArgs{
		Env: env, Providers: asked, Hotkeys: asked, Ledger: self.args.Ledger, Settings: self.args.Settings, Log: self.args.Log,
	})
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	return errors.Join(append(errs, job.Run(ctx))...)
}

// Pages for a direct provider this process cannot ask. A process with no metrics still says so in its log.
func (self *ComputeDirectSettleRun) alarm(env operator.Env, id computeservice.ComputeProviderId, unread error) {
	if metrics, err := env.Metrics(); err == nil && metrics != nil {
		metrics.Counter("urnetwork_compute_alarms_total", "compute faults that alarm, by kind", "kind").Add(1, computeservice.ComputeAlarmDirectSettleUnread)
	}
	self.args.Log.Errorf("[computejobs]compute_direct_settle cannot ask %s about its calls, so one whose receipt is lost stays held and uncharged until its day ends: %v", id, unread)
}

// What one run asks the direct providers with: K_P's public side for the job, and the registry's adapters, refused
// where this process could not place or sign their lookups.
type computeDirectAsked struct {
	config   *computeservice.GammaTreasuryConfig
	policy   *sidecar.ComputePolicy
	signer   computeservice.ComputeHotkeySigner
	registry computeservice.ComputeDirectSettleProviders
}

var (
	_ computeservice.ComputeHotkeySource          = (*computeDirectAsked)(nil)
	_ computeservice.ComputeDirectSettleProviders = (*computeDirectAsked)(nil)
)

// The providers the policy pins a direct line for and this release enables here.
func (self *computeDirectAsked) named(settings *computeservice.ComputeProviderSettings) []computeservice.ComputeProviderId {
	ids := []computeservice.ComputeProviderId{}
	if self.policy == nil {
		return ids
	}
	for _, direct := range self.policy.Direct.Providers {
		if id := computeservice.ComputeProviderId(direct.Slug); settings.Enabled(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// Whether the file gives any provider a K_P, without which no direct call was ever signed.
func (self *computeDirectAsked) anyHotkey() bool {
	for _, id := range self.config.Providers() {
		if _, err := self.Hotkey(id); err == nil {
			return true
		}
	}
	return false
}

// Why this process cannot ask id about a call, nil where it can.
func (self *computeDirectAsked) unread(id computeservice.ComputeProviderId) error {
	hotkey, err := self.Hotkey(id)
	if err != nil {
		return err
	}
	if self.policy == nil {
		return errComputeDirectNoPolicy
	}
	if self.policy.DirectProvider(string(id)) == nil {
		return errComputeDirectNoLine
	}
	if self.signer == nil {
		return errComputeDirectNoSigner
	}
	signed, err := self.signer.Hotkey(id)
	if err != nil || signed == nil {
		return errComputeDirectNoSigner
	}
	if !bytes.Equal(signed.PublicKey, hotkey.PublicKey) {
		// the broker's calls stand under the key that signs them, so this file's would find none of them
		return errComputeDirectOtherKey
	}
	return nil
}

// See computeservice.ComputeHotkeySource.
func (self *computeDirectAsked) Hotkey(id computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error) {
	triple, err := self.config.Triple(id)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errComputeDirectNoHotkey, err)
	}
	return &computeservice.ComputeHotkey{Ss58: triple.ApiKeyHotkey.Ss58(), PublicKey: triple.ApiKeyHotkey[:]}, nil
}

// See computeservice.ComputeDirectSettleProviders.
func (self *computeDirectAsked) Reachable(ctx context.Context, id computeservice.ComputeProviderId) (computeservice.ComputeProvider, error) {
	if err := self.unread(id); err != nil {
		return nil, err
	}
	return self.registry.Reachable(ctx, id)
}

// Whether this release enables a provider here that is called directly.
func (self *ComputeDirectSettleRun) open() bool {
	return computeservice.ComputeDirectProviderOpen(computeProviderSettingsPaying(self.args.Providers, &computeservice.GammaTreasuryConfig{}))
}

// Installs the job's run where this binary links the ledger's group, the job's own, and a direct provider is open.
// Answers what removes it, never nil.
func installComputeDirectSettleRun(linked func(group string) bool, run *ComputeDirectSettleRun) func() {
	if !linked(work.ComputeJobGroupLedger) || !run.open() {
		return func() {}
	}
	return work.InstallComputeDirectSettle(run.Run)
}
