// Package computehost is server/cli/compute's host (CSRV-M12-03; D-CSRV-1, DESIGN-COMPUTE §14.2): sidecar's
// computeservice engine, the broker and orchestrator, on server's stores, run as one warp block at compute.<root> by
// sidecarhost.Run, and what a test starts the engine through.
//
// The block holds a Postgres pool (§19.4's state column; core.ProcessGrants' compute), which its engine's handlers
// reach through the process's Env (owner decision 594), and readiness waits for MG-C1 and MG-C2, the ledger and the
// providers, through sidecarhost.Run's groups and router.CheckStartupReadiness, so a production block stays unready
// until M12's Gn-out promotes them; MG-C3, the enclaves, is read per request on the enclave routes alone, so the block
// is ready between M12's exit and M14's. What it builds for the engine:
//
//   - Redis, Metrics, Gates and the service token Authenticator from sidecarhost.NewServiceHost, the gates answering
//     §19.11's compute line, closed in every env's sidecar.yml until the owner opens it;
//   - the first metadata cluster read-only (file-clusters-compute.yml), which holds proj/ and rev/: the process's
//     AclGateCache over it, following {acl_}v on the host's Redis as tlsedge's does, and the RevocationChecker under
//     the svc- verifier, together the engine's ComputeAuthState;
//   - Community's broker (D-CACL-9; owner decision 816): the gate cache's source answers a network local, with no
//     proj/ read, where model's Community switch is on and the network's log is its own devices', on Community or on
//     Pro with no hosted plan (hostLocalStore), and a caller there counts to the network's owner,
//     network.admin_user_id, which a computeservice.ComputeOwnerCache keeps in memory over the block's Postgres
//     (hostNetworkOwner). The plan must agree with the cached state before it is used. For a local network the same
//     database snapshot confirms the cached personal owner;
//   - the block's own vault files for the areas that read their credentials there (HostDeps.SecretFile): the
//     providers' adapters (PROV), the broker's settlement key (INFER) and the mTLS client to searchsigner (SRCH), each
//     by its name alone, none read until its area asks;
//   - K_P's signer (GAMMA, §10.5) from the key file only this block mounts, once at start (gamma_signer.go), and the
//     route taskworker has its usage lookups signed by (computesign). With no key file there is neither, and every
//     direct call is refused capacity;
//   - the engine's drain started at the block's SIGTERM, so a stream ends under the engine's own bound and not at the
//     status server's close;
//   - §17.2's abuse controls (CARCH-M12-01): ServiceHost.Abuse, §21.7's standing in memory over the block's Postgres
//     (model.NewAbuseGate), which every admission reads, and the region lookup, the process's GeoLite2 City reader, which
//     answers every admission's address from memory and keeps nothing of it (hostRegionLookup).
//
// The second Redis instance §14.4 gives {cmpa}, persistence off and outside every backup, is the vault's
// redis-compute-admissions.yml, on pools of its own (server.RedisInstance). The engine asks it what it keeps, and every
// route that needs {cmpa} (SRCH's search admissions, M13b) answers 503 where the vault holds no such file or the
// instance keeps anything.
//
// Each credential the block reads is a HostDeps field a test fills with its own, so a host run in a test reads no
// vault file. RunHost sets no process-wide state: the main sets operator's global Env.
package computehost

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computesign"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/sidecarhost"
)

// The service as urnetwork_<svc>_* and the block's log name it.
const hostService = "compute"

// The block's own files, each one of its secret_files under its vault root (warp's compute.yml). The design names
// none; these are the plan's (proposed).
const (
	// vault's file-clusters-<service>.yml: the first metadata cluster, read-only, for proj/ and rev/.
	HostFileClustersService = "compute"
	// The {cmpa} instance's credentials (§14.4), as redis.yml writes the platform's.
	HostAdmissionsRedisFileName = "redis-compute-admissions.yml"
	// The provider adapters' credentials (PROV, §4.6).
	HostProvidersFileName = "compute-providers.yml"
	// K_P's signer key (GAMMA, §10.5).
	HostGammaSignerFileName = "compute-gamma-signer.yml"
	// The broker's mTLS client to searchsigner (SRCH, §21.5).
	HostSearchSignerClientFileName = "compute-searchsigner-client.yml"
)

// The files an area may read through HostDeps.SecretFile: the areas' own, never the block's other credentials.
var hostAreaSecretFileNames = []string{HostProvidersFileName, HostGammaSignerFileName, HostSearchSignerClientFileName,
	computeservice.ComputeSettlementKeySecretFileName, computesign.VerifyFileName}

// The block's tunables beyond the engine's.
type HostSettings struct {
	// The engine's, which carry the projection cache's and rev/'s settings too. nil:
	// computeservice.DefaultComputeEngineSettings.
	Compute *computeservice.ComputeEngineSettings
	// sidecarhost.Run's: readiness's bounds and the status server's drain. nil: sidecarhost.DefaultRunSettings.
	Run *sidecarhost.RunSettings
	// Community networks' owners in memory (D-CACL-9): their reads' refresh, backoff, bound and count. nil:
	// computeservice.DefaultComputeOwnerSettings.
	Owners *computeservice.ComputeOwnerSettings
	// K_P's signer: its file's size and what each key may sign. nil: DefaultGammaSignerSettings.
	GammaSigner *GammaSignerSettings
}

// The defaults.
func DefaultHostSettings() *HostSettings {
	return &HostSettings{
		Compute:     computeservice.DefaultComputeEngineSettings(),
		Run:         sidecarhost.DefaultRunSettings(),
		Owners:      computeservice.DefaultComputeOwnerSettings(),
		GammaSigner: DefaultGammaSignerSettings(),
	}
}

// The clusters a block holds, as server.FileClusters is: the store and an end.
type HostClusters interface {
	sidecar.BlobStore
	// Ends the clusters' checks.
	Close()
}

// The seams a test, or the change that lands a missing one, fills. Each nil takes the block's own.
type HostDeps struct {
	// No enclave routes are installed without the independent C3
	// authorities and explicitly enabled provider in the engine.
	// nil: RunHost's from the environment's compute_enclaves.yml where Policy is
	// given (NewEnclaveInstallation), which is none by default.
	Enclaves *computeservice.ComputeEnclaveInstallation
	// The newest verified policy, the deployment's provider transport and the selected
	// account bindings. Without them the TEE routes cannot reserve or dispatch.
	Policy             func() *sidecar.ComputePolicy
	ProviderHttpClient *http.Client
	// nil: RunHost's from the block's vault where Policy is given (NewGammaSigner), which is none by default.
	HotkeySigner computeservice.ComputeHotkeySigner
	// Signs taskworker's usage lookups. nil: RunHost's where the vault gave it a signer and a caller, and none from
	// NewHost, which serves no such route.
	GammaSignRoute *computesign.Handler
	Tee            *computeservice.ComputeTeeInstallation
	// The newest verified state. nil: built over the block's gate cache and rev/ reader.
	AuthState computeservice.ComputeAuthState
	// The process's Env. nil: operator's global one, which the block's main sets before it serves.
	Env operator.Env
	// The {cmpa} instance, and what it keeps. nil: RunHost's from the block's vault (openAdmissionsRedis), and none from
	// NewHost.
	AdmissionsRedis       sidecar.Redis
	AdmissionsPersistence func(ctx context.Context) (*computeservice.ComputeRedisPersistence, error)
	// The block's vault files by name, for the areas. nil: the block's own vault, refusing any name but the areas'.
	SecretFile func(name string) ([]byte, error)
	// Whether this binary links a group. nil: server's SidecarMgC1Linked to SidecarMgC3Linked.
	GroupLinked func(group computeservice.ComputeMigrationGroup) bool
	// The service log. nil: through glog, one line a request.
	ServiceLog computeservice.ComputeServiceLog
	// Where an admission's address is (§17.2). nil: the process's GeoLite2 City reader, which refuses every admission
	// where this process has no database (hostRegionLookup).
	RegionLookup computeservice.ComputeRegionLookup
	// The separately approved direct provider account and stop reader. Nil keeps it disabled.
	DirectUsd *computeservice.ComputeDirectUsdInstallation

	// RunHost's alone, each nil taking the block's own:
	//
	// The first metadata cluster: vault's file-clusters-compute.yml.
	Clusters HostClusters
	// Whether a network keeps its log in a local store, Community's, so the gate cache reads no proj/ of it and the
	// broker's callers there are Community's (D-CACL-9): hostLocalStore, model's switch and the network's tier.
	LocalStore sidecar.AclGateLocalStoreFunc
	// A Community network's owner, whom its charges count to (D-CACL-9): hostNetworkOwner, over the block's Postgres.
	NetworkOwner computeservice.ComputeNetworkOwnerLoad
	// The engine's clock: real time.
	Clock sidecar.Clock
	// §21.7's standing and network_verified from memory: model.NewAbuseGate over the block's Postgres.
	Abuse sidecar.AbuseGate
	// The svc- key set's public verifier, which the Authenticator and the rev/ reader verify under: vault's
	// oauth-jwks-svc.json, read once by the process.
	ServiceTokens *oauth.ServiceTokenVerifier
	// The block's /status latch, so a test reads it: sidecarhost.Run's own.
	WarpStatus *router.WarpStatusState
	// A listener already bound for /status and the routes, which RunHost serves in place of binding its port: a test's
	// on 127.0.0.1:0. nil: the port, as warp maps it.
	StatusListener net.Listener
}

// settings with the providers' env the block's own, WARP_ENV's, where they name none (PROV-M12-01), so the engine's
// provider registry enables what the providers' settings name for this env; a copy, the caller's left as they were.
// With no WARP_ENV the env stays unnamed, which reads as production and enables no adapter.
func hostComputeSettings(settings *computeservice.ComputeEngineSettings) *computeservice.ComputeEngineSettings {
	if settings == nil {
		settings = computeservice.DefaultComputeEngineSettings()
	}
	copied := *settings
	providers := computeservice.DefaultComputeProviderSettings()
	if settings.Providers != nil {
		providersCopy := *settings.Providers
		providers = &providersCopy
	}
	if providers.Environment == "" {
		if env, err := server.Env(); err == nil {
			providers.Environment = env
		}
	}
	copied.Providers = providers
	return &copied
}

// The engine as the block runs it, with what it owns. Safe for concurrent use.
type Host struct {
	engine *computeservice.ComputeEngine
	// A request and the broker's own settlement loop both consult the host at admission.
	recoveryHeld func(context.Context) bool
	// nil where taskworker has nothing signed here
	gammaSignRoute *computesign.Handler
	// what the engine honors no request without and the block was not given, each said once
	missing []string
	// what RunHost built for the engine, ended after it, in this order
	closeAfter []func()
	closeOnce  sync.Once
}

var _ sidecar.HttpEngine = (*Host)(nil)

// The engine on host, which needs Metrics. A deps' AuthState the host could not build, and a binary that does not
// link MG-C1 and MG-C2, leave the host not ready, never an error, so the block serves /status and says why. ctx bounds
// the engine and should outlive the drain.
func NewHost(ctx context.Context, host *sidecar.ServiceHost, settings *HostSettings, deps *HostDeps) (*Host, error) {
	if host == nil || host.Metrics == nil {
		return nil, errors.New("compute host: no metrics")
	}
	if settings == nil {
		settings = DefaultHostSettings()
	}
	if deps == nil {
		deps = &HostDeps{}
	}
	self := &Host{gammaSignRoute: deps.GammaSignRoute, recoveryHeld: func(ctx context.Context) bool {
		return server.SidecarRecoveryHeld(ctx, hostService)
	}}
	if deps.AuthState == nil {
		self.missing = append(self.missing, "the newest verified authorization state, computeservice's ComputeAuthState over the block's AclGateCache (C-09)")
	}
	groupLinked := deps.GroupLinked
	if groupLinked == nil {
		groupLinked = serverGroupLinked
	}
	// the block's own groups, which sidecarhost.Run's readiness waits for too, said here so the host says why
	for _, group := range []computeservice.ComputeMigrationGroup{computeservice.ComputeMigrationGroupC1, computeservice.ComputeMigrationGroupC2} {
		if !groupLinked(group) {
			self.missing = append(self.missing, fmt.Sprintf("%s's tables, which this binary does not link (the sidecar_pending build, until M12's Gn-out registers the group)", group))
		}
	}
	secretFile := deps.SecretFile
	if secretFile == nil {
		secretFile = vaultSecretFile
	}
	var serviceLog computeservice.ComputeServiceLog
	if deps.ServiceLog != nil {
		serviceLog = deps.ServiceLog
	}
	regionLookup := deps.RegionLookup
	if regionLookup == nil {
		regionLookup = hostRegionLookup{}
	}
	engine, err := computeservice.NewComputeEngine(ctx, host, hostComputeSettings(settings.Compute), &computeservice.ComputeEngineDeps{
		EnclaveInstallation: deps.Enclaves,
		EnclaveRecoveryHeld: self.recoveryHeld,
		SearchRecoveryHeld:  self.recoveryHeld,
		Policy:              deps.Policy,
		ProviderHttpClient:  deps.ProviderHttpClient,
		HotkeySigner:        deps.HotkeySigner,
		Tee:                 deps.Tee,
		AuthState:           deps.AuthState,
		Env:                 deps.Env,
		AdmissionsRedis:     deps.AdmissionsRedis,

		AdmissionsPersistence: deps.AdmissionsPersistence,
		GroupLinked:           groupLinked,
		SecretFile:            secretFile,
		RegionLookup:          regionLookup,
		ServiceLog:            serviceLog,
		Log:                   hostLogger{},
		DirectUsd:             deps.DirectUsd,
	})
	if err != nil {
		return nil, fmt.Errorf("compute host: %w", err)
	}
	self.engine = engine
	if 0 < len(self.missing) {
		glog.Errorf("[compute]not ready without %s\n", strings.Join(self.missing, "; "))
	}
	return self, nil
}

// Whether this binary links a compute group: server's markers.
func serverGroupLinked(group computeservice.ComputeMigrationGroup) bool {
	switch group {
	case computeservice.ComputeMigrationGroupC1:
		return server.SidecarMgC1Linked()
	case computeservice.ComputeMigrationGroupC2:
		return server.SidecarMgC2Linked()
	case computeservice.ComputeMigrationGroupC3:
		return server.SidecarMgC3Linked()
	}
	return false
}

// One of the areas' vault files, read from the block's vault: an error for a name that is no area's, so no area reads
// the block's other credentials through it, and for a file the vault does not hold. The error names the file and
// nothing it holds.
func vaultSecretFile(name string) ([]byte, error) {
	if !slices.Contains(hostAreaSecretFileNames, name) {
		return nil, fmt.Errorf("%s is no compute area's file", name)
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

// The engine, for a test that drives it.
func (self *Host) Engine() *computeservice.ComputeEngine {
	return self.engine
}

// What the block was not given that the engine honors no request without: empty once every seam is there.
func (self *Host) Missing() []string {
	return append([]string{}, self.missing...)
}

// Every seam given, MG-C1 and MG-C2 linked, and the engine serving. A closed gate leaves this alone: the engine answers
// 503 and the block stays ready (§19.11).
func (self *Host) Ready() bool {
	return len(self.missing) == 0 && self.engine.Ready()
}

// Every route, behind the engine's guard.
func (self *Host) Handler() http.Handler {
	// sidecarhost serves GET /status separately. Readiness can stay latched across a restore.
	// Check every new request before authentication, without changing a stream already admitted.
	next := self.engine.Handler()
	retryAfter := strconv.Itoa(int(server.DefaultSidecarConfigSettings().RereadInterval.Seconds()))
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if self.recoveryHeld == nil || self.recoveryHeld(request.Context()) {
			w.Header().Set("Retry-After", retryAfter)
			http.Error(w, router.RestoreHoldMessage, http.StatusServiceUnavailable)
			return
		}
		if self.gammaSignRoute != nil && request.URL.Path == computesign.Path {
			// taskworker's alone, by a bearer of its own: no route of the engine's, whose callers are sidecars
			self.gammaSignRoute.ServeHTTP(w, request)
			return
		}
		next.ServeHTTP(w, request)
	})
}

// The engine finishes what is in flight, within its own bound.
func (self *Host) Drain() {
	self.engine.Drain()
}

// Ends the engine, then what RunHost built for it. Safe after Drain, and more than once.
func (self *Host) Close() {
	self.closeOnce.Do(func() {
		self.engine.Close()
		for _, close := range self.closeAfter {
			close()
		}
		self.closeAfter = nil
	})
}

// A block that could not start: never ready, serving nothing but /status.
type notReadyEngine struct{}

func (notReadyEngine) Ready() bool { return false }
func (notReadyEngine) Drain()      {}
func (notReadyEngine) Close()      {}

// Runs the block until ctx ends, through sidecarhost.Run (§19.4): GET /status on statusPort from the first moment,
// the engine's routes beside it once ready, then at ctx's end the engine's drain, the status server's, and Close. A
// block that cannot start logs why and serves /status not ready until ctx ends. settings and deps may be nil.
func RunHost(ctx context.Context, settings *HostSettings, deps *HostDeps, statusPort int) error {
	if deps == nil {
		deps = &HostDeps{}
	}
	if settings == nil {
		settings = DefaultHostSettings()
	}
	engine := newBlockEngine(ctx, settings, deps)
	if computeHost, ok := engine.(*Host); ok {
		// the block's SIGTERM starts the engine's drain at once, so its streams end under the engine's bound while the
		// status server waits for them; sidecarhost.Run's later Drain finds it begun
		stop := context.AfterFunc(ctx, computeHost.Drain)
		defer stop()
	}
	options := blockRunOptions(engine, statusPort, deps)
	options.Settings = settings.Run
	return sidecarhost.Run(ctx, options)
}

// What sidecarhost.Run takes for engine: Postgres, and the groups its readiness waits for, MG-C1 and MG-C2.
func blockRunOptions(engine sidecar.Engine, statusPort int, deps *HostDeps) *sidecarhost.RunOptions {
	options := &sidecarhost.RunOptions{
		Service:        hostService,
		StatusPort:     statusPort,
		StatusListener: deps.StatusListener,
		Engine:         engine,
		WarpStatus:     deps.WarpStatus,
		Postgres:       true,
		Groups: []*sidecarhost.RunGroup{
			{Name: string(computeservice.ComputeMigrationGroupC1), Linked: server.SidecarMgC1Linked},
			{Name: string(computeservice.ComputeMigrationGroupC2), Linked: server.SidecarMgC2Linked},
		},
	}
	if httpEngine, ok := engine.(sidecar.HttpEngine); ok {
		options.Http = httpEngine
	}
	return options
}

// The block's engine on its own stores and deps', or a never-ready one when it cannot start, having said why.
// Everything is built on a context of its own that the engine's Close ends, so ctx's end starts the drain without
// ending what the drain needs.
func newBlockEngine(ctx context.Context, settings *HostSettings, deps *HostDeps) sidecar.Engine {
	hostCtx, hostCancel := context.WithCancel(context.WithoutCancel(ctx))
	// ended last first, after the engine
	closers := []func(){hostCancel}
	closeAll := func() {
		for i := len(closers) - 1; 0 <= i; i -= 1 {
			closers[i]()
		}
	}
	notReady := func(err error) sidecar.Engine {
		closeAll()
		glog.Errorf("[compute]not ready: %v\n", err)
		return notReadyEngine{}
	}
	computeSettings := settings.Compute
	if computeSettings == nil {
		computeSettings = computeservice.DefaultComputeEngineSettings()
	}
	clusters := deps.Clusters
	if clusters == nil {
		fileClusters, err := server.LoadFileClusters(hostCtx, HostFileClustersService, nil)
		if err != nil {
			// the cause may quote the file, which holds credentials: it is not passed on
			return notReady(fmt.Errorf("file-clusters-%s.yml did not load", HostFileClustersService))
		}
		clusters = fileClusters
	}
	closers = append(closers, clusters.Close)
	abuse := deps.Abuse
	if abuse == nil {
		// §21.7's standing, loaded from the block's Postgres off every admission's path, which reads it from memory
		// (CARCH-M12-01); an admission waits a moment for a network that is not loaded yet (ComputeAbuseSettings.StandingWait)
		abuseGate := model.NewAbuseGate(hostCtx, nil, nil)
		closers = append(closers, abuseGate.Close)
		abuse = abuseGate
	}
	host := sidecarhost.NewServiceHost(hostCtx, &sidecarhost.ServiceHostOptions{
		Postgres:      true,
		Blobs:         clusters,
		Clock:         deps.Clock,
		ServiceTokens: deps.ServiceTokens,
		Abuse:         abuse,
	})
	hostDeps := *deps
	if hostDeps.AuthState == nil {
		authState, closeAuthState, err := NewHostAuthState(hostCtx, host, computeSettings, settings.Owners, deps)
		if err != nil {
			return notReady(err)
		}
		closers = append(closers, closeAuthState)
		hostDeps.AuthState = authState
	}
	if hostDeps.Enclaves == nil && hostDeps.Policy != nil {
		// the enclaves this environment's configuration sells, none by default (enclave_installation.go). A file that
		// does not check closes no other route
		installation, err := NewEnclaveInstallation(&EnclaveInstallationArgs{Policy: hostDeps.Policy, Env: hostDeps.Env, Clock: hostDeps.Clock})
		if err != nil {
			glog.Errorf("[compute]no enclave is offered: %v\n", err)
		}
		hostDeps.Enclaves = installation
	}
	if hostDeps.HotkeySigner == nil && hostDeps.Policy != nil {
		// K_P's signer from the key file this block alone mounts, none by default. A key that does not check leaves its
		// provider refused and closes nothing else
		brokerSettings := computeSettings.Broker
		if brokerSettings == nil {
			brokerSettings = computeservice.DefaultComputeBrokerSettings()
		}
		signer, err := NewGammaSigner(&GammaSignerArgs{
			Policy: hostDeps.Policy, NonceMaxSkew: brokerSettings.DirectNonceMaxSkew, Clock: hostDeps.Clock,
			SecretFile: hostDeps.SecretFile, Settings: settings.GammaSigner,
		})
		if err != nil {
			glog.Errorf("[compute]direct calls stay refused where a K_P does not read: %v\n", err)
		}
		if signer != nil {
			hostDeps.HotkeySigner = signer
			if hostDeps.GammaSignRoute == nil {
				secretFile := hostDeps.SecretFile
				if secretFile == nil {
					secretFile = vaultSecretFile
				}
				hostDeps.GammaSignRoute = newGammaSignRoute(signer, secretFile)
			}
		}
	}
	if hostDeps.AdmissionsRedis == nil {
		if admissions, persistence, closeAdmissions := openAdmissionsRedis(); admissions != nil {
			closers = append(closers, closeAdmissions)
			hostDeps.AdmissionsRedis, hostDeps.AdmissionsPersistence = admissions, persistence
		}
	}
	computeHost, err := NewHost(hostCtx, host, &HostSettings{Compute: computeSettings, Run: settings.Run, Owners: settings.Owners}, &hostDeps)
	if err != nil {
		return notReady(err)
	}
	for i := len(closers) - 1; 0 <= i; i -= 1 {
		computeHost.closeAfter = append(computeHost.closeAfter, closers[i])
	}
	return computeHost
}

// {cmpa}'s instance from the block's vault, what it keeps and what ends it; nil each where the vault holds no
// redis-compute-admissions.yml, by which every search answers capacity. The file is read here only to see that it is
// there, and its pools read it again at their first call.
func openAdmissionsRedis() (sidecar.Redis, func(ctx context.Context) (*computeservice.ComputeRedisPersistence, error), func()) {
	if _, err := server.Vault.SimpleResource(HostAdmissionsRedisFileName); err != nil {
		if !errors.Is(err, server.ErrResourceNotFound) {
			glog.Errorf("[compute]%s did not load, so no web search is admitted\n", HostAdmissionsRedisFileName)
		}
		return nil, nil, nil
	}
	instance := server.NewRedisInstance(HostAdmissionsRedisFileName)
	admissions := sidecarhost.NewRedisOn(instance, nil)
	persistence := func(ctx context.Context) (*computeservice.ComputeRedisPersistence, error) {
		kept, err := admissions.Persistence(ctx)
		if err != nil {
			return nil, err
		}
		return &computeservice.ComputeRedisPersistence{Snapshots: kept.Snapshots, AppendOnly: kept.AppendOnly}, nil
	}
	return admissions, persistence, instance.Close
}

// The block's ComputeAuthState and what ends it: the gate cache over the first metadata cluster, its source answering
// a Community network local by deps' LocalStore (hostLocalStore), the rev/ reader under the svc- verifier, and
// Community's owners over deps' NetworkOwner (hostNetworkOwner) under ownerSettings (nil: the defaults). Ended after
// the engine, the owners' reads first, then the cache.
func NewHostAuthState(ctx context.Context, host *sidecar.ServiceHost, computeSettings *computeservice.ComputeEngineSettings, ownerSettings *computeservice.ComputeOwnerSettings, deps *HostDeps) (computeservice.ComputeAuthState, func(), error) {
	localStore := deps.LocalStore
	if localStore == nil {
		localStore = hostLocalStore
	}
	var source sidecar.AclGateSource
	if host.Redis != nil && host.Blobs != nil {
		// WatchAclGate's own source, which reads only ListPageCount of the settings, and a Community network local
		directSource := sidecar.NewAclGateDirectSource(host.Redis, host.Blobs, computeSettings.AclGate)
		directSource.LocalStore = localStore
		source = directSource
	}
	cache, closeCache, err := sidecarhost.WatchAclGate(ctx, host, source, computeSettings.AclGate)
	if err != nil {
		return nil, nil, fmt.Errorf("the authorization cache: %w", err)
	}
	revocationSettings := computeSettings.Revocation
	if revocationSettings == nil {
		revocationSettings = sidecar.DefaultRevocationSettings()
	}
	revocationSettingsCopy := *revocationSettings
	revocationSettingsCopy.Clock = host.Clock
	checker := sidecar.NewRevocationChecker(host.Blobs, sidecarhost.RevocationVerify(deps.ServiceTokens), &revocationSettingsCopy)
	networkOwner := deps.NetworkOwner
	if networkOwner == nil {
		networkOwner = hostNetworkOwner
	}
	owners := computeservice.NewComputeOwnerCache(ctx, networkOwner, host.Clock, ownerSettings)
	closeAll := func() {
		owners.Close()
		closeCache()
	}
	controller.InstallComputeProviderNotices(cache)
	return computeservice.NewComputeAuthStateWithOwners(cache, checker, owners, hostCheckComputeTier, host.Clock), closeAll, nil
}

// Whether a network keeps its log in a local store as the broker judges it (D-CACL-9; owner decision 816): only while
// model's Community switch is on (NetworkLogLocalSettings.CommunityLocal), and then for a network whose tier is free,
// a downgrade's grace included, since the broker is a gate outside evs and gkm (question storage-plan-gates-in-grace),
// and, as at every other gate (D-TEAM-38; the owner, 2026-12-22), for a Pro network whose store is its own devices' or
// an upgraded one whose log api has not adopted, neither of which has a projection to load. This block runs no log
// sequencer, so api's own rows decide, at the source with each load, and no client's word does.
func hostLocalStore(ctx context.Context, networkId sidecar.Id) (local bool, returnErr error) {
	return model.ReadNetworkLogLocal(ctx, server.Id(networkId))
}

// Checks the network's plan before the broker uses a cached local marker or hosted projection. For a local store,
// the plan and the cached personal owner must both hold in the same database snapshot.
func hostCheckComputeTier(ctx context.Context, networkId sidecar.Id, communityOwner *sidecar.Id) computeservice.ComputeAuthAnswer {
	if communityOwner == nil {
		local, err := hostLocalStore(ctx, networkId)
		if err != nil || local {
			return computeservice.ComputeAuthUnknown
		}
		return computeservice.ComputeAuthAllowed
	}
	if !model.GetNetworkLogLocalSettings().CommunityLocal {
		return computeservice.ComputeAuthUnknown
	}
	var billing model.ComputeNetworkBilling
	if r := server.HandleError(func() {
		billing = model.ReadComputeNetworkBilling(ctx, server.Id(networkId))
	}); r != nil || !billing.LogLocal {
		return computeservice.ComputeAuthUnknown
	}
	if billing.OwnerId == nil || *billing.OwnerId != server.Id(*communityOwner) {
		return computeservice.ComputeAuthDenied
	}
	return computeservice.ComputeAuthAllowed
}

// A local network's owner, its one member, whom its charges count to (D-CACL-9): network.admin_user_id, a
// personal network's owner's user, its member as a personal network's credentials name none (session.ByJwt.MemberId).
// A team's admin_user_id is a synthetic owner of record with no sign-in (D-TEAM-2), and the design names no member a
// lapsed Team's charges count to on Community, so a team names none here and its callers are refused (fails closed),
// as is a network with no row.
func hostNetworkOwner(ctx context.Context, networkId sidecar.Id) (sidecar.Id, error) {
	var ownerId server.Id
	found := false
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			ownerId, found = hostPersonalNetworkOwner(ctx, tx, server.Id(networkId))
		})
	}); r != nil {
		return sidecar.Id{}, errors.New("the network's owner did not read")
	}
	if !found {
		return sidecar.Id{}, computeservice.ErrComputeNetworkOwnerNone
	}
	return sidecar.Id(ownerId), nil
}

func hostPersonalNetworkOwner(ctx context.Context, tx server.PgTx, networkId server.Id) (server.Id, bool) {
	if model.GetNetworkTeamInTx(ctx, tx, networkId) != nil {
		return server.Id{}, false
	}
	return model.GetNetworkAdminUserIdInTx(tx, ctx, networkId)
}

// The broker's region lookup (§17.2, CARCH-M12-01): the process's GeoLite2 City reader, the database every api lookup
// answers from, read from memory. An address it places nowhere is a zero region. A process with no database, and a
// lookup that fails, answer an error, by which the broker refuses every admission. Neither the region nor any error
// here carries the address, and nothing here logs (I-13).
type hostRegionLookup struct{}

func (hostRegionLookup) Region(addr netip.Addr) (region *computeservice.ComputeRegion, returnErr error) {
	if !server.IpInfoDatabaseDeployed() {
		return nil, errors.New("this compute block has no GeoLite2 City database")
	}
	defer func() {
		// a reader's panic text could quote what it was asked, so it is not kept
		if recover() != nil {
			region, returnErr = nil, errors.New("the geo database did not answer")
		}
	}()
	info, err := server.GetIpInfo(addr)
	if err != nil || info == nil {
		return nil, errors.New("the geo database did not answer")
	}
	return &computeservice.ComputeRegion{CountryCode: info.CountryCode, SubdivisionGeonameId: info.RegionGeonameId}, nil
}

// glog as the engine's sidecar.Logger.
type hostLogger struct{}

func (self hostLogger) Info(args ...any) {
	glog.Info(args...)
}

func (self hostLogger) Infof(format string, args ...any) {
	glog.Infof(format, args...)
}

func (self hostLogger) Warningf(format string, args ...any) {
	glog.Warningf(format, args...)
}

func (self hostLogger) Errorf(format string, args ...any) {
	glog.Errorf(format, args...)
}

func (self hostLogger) V(level int32) sidecar.Verbose {
	return hostVerbose(glog.V(glog.Level(level)))
}

// glog's verbose level as the engine's sidecar.Verbose.
type hostVerbose glog.Verbose

func (self hostVerbose) Enabled() bool {
	return bool(self)
}

func (self hostVerbose) Info(args ...any) {
	glog.Verbose(self).Info(args...)
}

func (self hostVerbose) Infof(format string, args ...any) {
	glog.Verbose(self).Infof(format, args...)
}
