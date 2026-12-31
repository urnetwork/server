package proxy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/localclient"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/proxy/flowtrace"
)

func DefaultProxyDeviceManagerSettings() *ProxyDeviceManagerSettings {
	return &ProxyDeviceManagerSettings{
		CheckProxyDeviceIdleTimeout:    1 * time.Minute,
		SequenceBufferSize:             2048,
		DeviceMemoryTargetByteCount:    proxyDeviceMemoryTargetByteCountFromConfig(),
		SpeedRuns:                      DefaultSpeedRunSettings(),
		HostedMintConcurrency:          defaultHostedMintConcurrency,
		HostedContractConcurrency:      proxyHostedContractConcurrencyFromConfig(),
		HostedEvaluationPoolMultiple:   defaultHostedEvaluationPoolMultiple,
		ProxyLockCacheTtl:              30 * time.Second,
		ProxyLockCacheMaxEntries:       16 * 1024,
		DeviceCreationRetryTimeout:     time.Second,
		CreationFailureSweepMinEntries: 1024,
		NetworkBanTryCount:             5,
		NetworkBanRetryTimeout:         5 * time.Second,
		NetworkBanWarning:              model.DefaultNetworkBanWarningSettings(),
		UnusedReopen:                   DefaultUnusedReopenSettings(),
		WindowClientStats:              defaultWindowClientStats,
		coldStartTrial:                 defaultColdStartTrial,
		DisableStrictWindowHandover:    !proxyWindowStrictHandoverFromConfig(),
		// the api's per-process budgets (see the field)
		ContractOriginNotificationSettings: model.DefaultContractOriginNotificationSettings(),
	}
}

// An eighth of the proxy's 16-connection default database pool. A healthy
// registration takes tens of milliseconds, so the bound admits far more than a
// paced fleet needs, and a slow database sheds the excess at once instead of
// exhausting the pool for every device's control operations. It was a quarter
// until the 2026-10-22 identity-churn loop: with the database saturated, hosted
// windows retired most new identities before they connected and minted
// replacements, and every admitted mint added database work to the loop while
// a refused mint costs none.
const defaultHostedMintConcurrency = 2

// Far above what a process holds in ordinary operation and far below a pile-up.
// From 00:00 to 14:00 on 2026-10-26 a process held more than 256 contract
// creations in flight in 0.55% of its minutes, in short bursts. In the pile-ups
// around the connect deploys of 2026-10-25 and 2026-10-26 the processes held
// about 3,800 and 8,600 each, up to 11,500. Past the bound a creation is refused
// at once (see localclient.ContractAdmission) and its send sequence asks again
// on its own retry schedule. Once the grant probe shipped (22:06Z on
// 2026-10-26) a process held at most 32 in flight from its 30th minute on, and
// came near the bound only in the first 5 minutes after a restart. proxy.yml
// can replace it (see proxyHostedContractConcurrencyFromConfig).
const defaultHostedContractConcurrency = 256

// The contract creation bound from the proxy config:
//
//	hosted_contract_concurrency: 256
//
// Read once, when the process builds its device manager, so a change applies at
// each block's next start without a build. A missing resource or key keeps the
// default. So does a value that is not a positive integer, with one error line:
// the bound protects the process, so a bad value neither fails startup, which
// would turn a typo into an outage at the next restart, nor removes the bound,
// which a nonpositive setting means. A very large value is the explicit way to
// stop the bound from refusing. The process exports the bound it runs with as
// urnetwork_hosted_contract_admission_capacity.
func proxyHostedContractConcurrencyFromConfig() int {
	const key = "hosted_contract_concurrency"
	resource, err := server.Config.SimpleResource("proxy.yml")
	if err != nil {
		// an absent resource is the default; an unreadable one is reported
		if !errors.Is(err, server.ErrResourceNotFound) || errors.Is(err, server.ErrResourceUnavailable) {
			glog.Errorf("[proxy]proxy.yml is unreadable; %s keeps %d\n", key, defaultHostedContractConcurrency)
		}
		return defaultHostedContractConcurrency
	}
	values, err := resource.ParseE()
	if err != nil {
		glog.Errorf("[proxy]proxy.yml does not parse; %s keeps %d\n", key, defaultHostedContractConcurrency)
		return defaultHostedContractConcurrency
	}
	value, ok := values[key]
	if !ok {
		return defaultHostedContractConcurrency
	}
	count, ok := value.(int)
	if !ok || count <= 0 {
		glog.Errorf("[proxy]proxy.yml: %s must be a positive integer, not %v (%T); keeping %d\n", key, value, value, defaultHostedContractConcurrency)
		return defaultHostedContractConcurrency
	}
	glog.Infof("[proxy]proxy.yml: %s = %d\n", key, count)
	return count
}

const defaultProxyDeviceMemoryTargetByteCount = model.ByteCount(sdk.LowMemoryDeviceTargetByteCount)

// proxyDeviceMemoryTargetByteCountFromConfig loads the single DeviceLocal
// steady-state target. Missing configuration uses the shared 32 MiB low-profile
// default. A positive override changes this device's sizing target, not its
// low-profile selection or any process-wide memory limit. Invalid values fail
// startup instead of silently changing each hosted device's private target.
func proxyDeviceMemoryTargetByteCountFromConfig() model.ByteCount {
	resource, err := server.Config.SimpleResource("proxy.yml")
	if err != nil {
		return defaultProxyDeviceMemoryTargetByteCount
	}
	values := resource.String("device_memory_budget")
	if len(values) == 0 {
		return defaultProxyDeviceMemoryTargetByteCount
	}
	if len(values) != 1 {
		panic(fmt.Errorf("proxy.yml: device_memory_budget must have exactly one value"))
	}
	byteCount, err := model.ParseByteCount(values[0])
	if err != nil {
		panic(fmt.Errorf(
			"proxy.yml: invalid device_memory_budget %q: %w",
			values[0],
			err,
		))
	}
	if byteCount <= 0 {
		panic(fmt.Errorf(
			"proxy.yml: device_memory_budget must be positive, got %q",
			values[0],
		))
	}
	return byteCount
}

type ProxyDeviceManagerSettings struct {
	CheckProxyDeviceIdleTimeout time.Duration
	SequenceBufferSize          int
	DeviceMemoryTargetByteCount model.ByteCount
	// Bounds stale caller restrictions and spaces cache expiry sweeps. The
	// default avoids repeated admission I/O; nonpositive disables new caching.
	ProxyLockCacheTtl time.Duration
	// Bounds memoized caller restrictions even for a stream of unique valid or
	// expired credentials. Nonpositive disables new cache entries.
	ProxyLockCacheMaxEntries int
	// Holds failed construction back so repeated opens do not repeat durable
	// setup. A construction that found the proxy gone is held for
	// ProxyLockCacheTtl if that is longer. Nonpositive disables the cooldown;
	// waiters still share each result.
	DeviceCreationRetryTimeout time.Duration
	// Initial failure-count threshold for expiry sweeps; later sweeps follow
	// map growth. Nonpositive starts at one entry.
	CreationFailureSweepMinEntries int
	// A hosted device that sends to SMTP's port 25 warns its network, and
	// bans it on a repeat (proxy_device_ban.go). A failed record is tried this
	// many times in all, NetworkBanRetryTimeout apart. Nonpositive tries once.
	NetworkBanTryCount     int
	NetworkBanRetryTimeout time.Duration
	// The windows of a network's warning
	// (model.NetworkBanWarningSettings): its fix window, in which a repeat
	// changes nothing, and its end, after which a repeat warns again.
	NetworkBanWarning *model.NetworkBanWarningSettings
	// Holds a client's opens that would build a device for a proxy whose last
	// devices closed idle without carrying user traffic
	// (proxy_device_unused_reopen.go). The zero value holds none.
	UnusedReopen UnusedReopenSettings
	// The speed test runs the devices of this manager may do
	// (proxy_device_speed_limit.go). The zero value bounds none.
	SpeedRuns SpeedRunSettings
	// HostedMintConcurrency bounds the derived-client registrations in flight
	// across every device of this manager; past it a registration is refused
	// as a rate limit (see localclient.MintAdmission). Nonpositive is unbounded.
	HostedMintConcurrency int
	// HostedContractConcurrency bounds the contract creations in flight across
	// every device of this manager; past it a creation is refused as a rate
	// limit (see localclient.ContractAdmission). Nonpositive is unbounded. The
	// default comes from proxy.yml `hosted_contract_concurrency`, which cannot
	// express unbounded.
	HostedContractConcurrency int
	// HostedEvaluationPoolMultiple is each opened device's
	// ProxyDeviceSettings.HostedEvaluationPoolMultiple. Nonpositive keeps the
	// connect default.
	HostedEvaluationPoolMultiple int
	// HoldWindowIdentityRestore keeps a replacement from restoring identities
	// while its predecessor is still draining. Fresh lazy-open identities are
	// buffered and become durable when ReleaseWindowIdentityRestore runs.
	HoldWindowIdentityRestore bool

	// when set, this overrides the default client security policy for all devices
	// opened by this manager (see ProxyDeviceSettings). Integration tests use it
	// (DisableSecurityPolicyWithStats) to allow local target servers through the
	// device path.
	ClientSecurityPolicyGenerator func(context.Context, *connect.SecurityPolicyStatsCollector) connect.SecurityPolicy

	// NetworkSpace, when set, overrides the default platform network space.
	// Integration tests use this to point proxy devices at local api/connect
	// servers (see sdk.Testing_NewNetworkSpaceWithUrls).
	NetworkSpace *sdk.NetworkSpace

	// Chooses the edge every window of every device dials from the platform's
	// load model (server edgeplacement, connect/MOVE.md §13), so the hosted
	// windows do not pile onto whichever edge DNS caches answer. The process
	// owns it; nil resolves the platform host.
	PlatformPlacement connect.PlatformPlacement

	// The address a dial of the api name tries first, the process's own edge
	// host's (server edgeplacement local.go), for the api calls the devices do
	// not make in process. The process owns it; nil resolves the name. A
	// NetworkSpace of the caller's keeps its own settings.
	DialPreference connect.DialPreference

	// Closes the devices of a client removed through the api, on the client's
	// removal notice (CLIENTCLOSE.md section 5). Nil leaves them to their idle
	// timeout. It subscribes to Redis, so the process sets it and tests that do
	// not exercise removal leave it nil.
	ClientRemoved *ClientRemovedSettings

	// The counters every window of every device this manager opens counts
	// into (window_client_metrics.go). The default is the process instance
	// the proxy exports; nil counts nothing.
	WindowClientStats *connect.WindowClientStats
	// The comparison of how devices start that every device this manager opens
	// may draw a way in (cold_start_trial.go). The default is the process's
	// one; nil draws nothing.
	coldStartTrial *coldStartTrial
	// Each opened device's ProxyDeviceSettings.DisableStrictWindowHandover.
	// The default comes from proxy.yml `window_strict_handover`
	// (window_strict_handover.go).
	DisableStrictWindowHandover bool

	// Notes each SOCKS sign-in and WireGuard handshake of a proxy for the Pro
	// features notice (model ProxyFeatureUses). The process owns it; nil
	// notes nothing.
	FeatureUses *model.ProxyFeatureUses

	// The budgets of the one contract origin notification owner the manager
	// shares with every device's local authority (waiters, publish queue and
	// workers, route refusal bounds and timeouts), in place of one owner per
	// device with 16 bucket and 2 publisher goroutines and a 1024-entry queue
	// each: 18 of a hosted device's 51 own goroutines, about 0.15-0.35 GB per
	// process at sweep load (server CPUOPT6.md B #2). The default is the api's,
	// which runs one owner per process too. On 2026-11-15 an api process
	// enqueued 44 committed origins a second on average and 101 at its 24-hour
	// peak, and a proxy process 16 and 34, with no queue_full drop in either.
	// Watches are taken only inside a contract creation, which
	// HostedContractConcurrency bounds for the whole manager (256), far below
	// the 8192 waiters. The route refusal timeouts (60 s, and 6 h for
	// terminal refusals) and their bounds are the same as per device. A
	// nonpositive MaxWaiters (the zero value) shares no owner: each device's
	// authority builds its own and closes it with itself.
	ContractOriginNotificationSettings model.ContractOriginNotificationSettings
}

type ProxyDeviceManager struct {
	ctx      context.Context
	cancel   context.CancelFunc
	settings *ProxyDeviceManagerSettings

	// Close rejects new opens before waiting for every admitted construction
	// and device worker. The shared NetworkSpace is released only after those
	// borrowers have stopped, so its client strategy cannot disappear beneath
	// a hosted API refresh or transport callback.
	lifecycleLock sync.Mutex
	closed        bool
	openWorkers   sync.WaitGroup
	deviceWorkers sync.WaitGroup
	joinOnce      sync.Once
	closeDone     chan struct{}

	// Every production device borrows one manager-owned NetworkSpace for
	// immutable network metadata and discovery. sdk.DeviceLocal owns its API
	// credential session, control strategy, and memory budgets per device.
	networkSpaceOnce    sync.Once
	networkSpace        *sdk.NetworkSpace
	networkSpaceBuilder func(context.Context) *sdk.NetworkSpace
	networkSpaceCloser  func(*sdk.NetworkSpace)
	ownsNetworkSpace    bool
	proxyDeviceBuilder  func(server.Id) (*ProxyDevice, error)
	// Admission reads use each caller's context; construction retains the
	// manager context because its result is shared by independent callers.
	proxyDeviceConfigReader func(context.Context, server.Id) *model.ProxyDeviceConfig
	proxyFeatureReader      func(context.Context, server.Id, string) bool
	// Whether the proxy's network may use hosted proxies at all
	// (hosted_proxy_plan.go)
	proxyHostedReader func(context.Context, server.Id) bool
	// Whether the provider liveness lease knows a pinned proxy's provider
	// offline (proxy_device_pinned_exit.go): model.ProviderLivenessOffline in
	// production.
	pinnedExitOfflineReader func(context.Context, server.Id) (bool, error)
	// Notes a Pro feature use, in process only: settings.FeatureUses, or nil
	// for a manager without an owner.
	featureUseNoter func(proxyId server.Id, feature string, useTime time.Time)
	// Takes the build line of each construction that succeeds
	// (proxy_device_build_log.go): glog.Infof in production. Tests read the
	// lines here.
	buildLogf          func(format string, args ...any)
	windowIdentityGate *windowIdentityRestoreGate
	// Each proxy's hosted session, reused by its next device
	// (hosted_session_reuse.go).
	hostedSessions *hostedSessionCache
	// The speed test runs of this manager's devices
	// (proxy_device_speed_limit.go).
	speedRuns *speedRuns
	// One registration bound shared by every device this manager opens.
	mintAdmission *localclient.MintAdmission
	// One contract creation bound shared by every device this manager opens.
	contractAdmission *localclient.ContractAdmission
	// One scheduler-pause detector for every multi client of every device
	// this manager opens, instead of a detector goroutine and timer per
	// client. Stops with the manager.
	schedulerPauseDetector *connect.SchedulerPauseDetector
	// Records the network bans its devices report (proxy_device_ban.go).
	// Stops with the manager.
	bans *proxyDeviceBans
	// Counts each request's outcome for its payer (dial_payer_metrics.go):
	// the process's one family in production.
	dialPayers *proxyDialPayers
	// The one contract origin notification owner every device's local
	// authority borrows (settings.ContractOriginNotificationSettings). A
	// device's watches are per request and closed by their requests before
	// its authority closes, since a device joins every control owner first.
	// Route refusals are keyed by route, so one recorded through a device is
	// the right answer for an identical request through another device, or
	// through a later generation of the same device that restores its window
	// identities. Closed once every device worker has stopped. Nil when the
	// settings share no owner.
	contractOriginNotifications *model.ContractOriginNotifications

	// stateLock guards the proxyDevices map. It is read-mostly: every
	// OpenProxyDevice looks up an existing pdState (RLock, concurrent), and only
	// the first open for a proxy id — or a teardown removing an entry — takes the
	// write lock. This keeps the new-connection / new-client path from
	// serializing on one global mutex.
	stateLock    sync.RWMutex
	proxyDevices map[server.Id]*proxyDeviceState

	// clientLock guards clientDevices, each client's installed devices by
	// proxy id, which a removal of the client closes. It changes with each
	// pdState.ProxyDevice, under that state's StateLock, and is the innermost
	// lock.
	clientLock    sync.Mutex
	clientDevices map[server.Id]map[server.Id]*ProxyDevice
	// closes the devices of removed clients; nil without settings.ClientRemoved
	clientRemoved *clientRemovedSubscriber
	// what else a client's removal ends on this process, beside its installed
	// devices (the OpenVPN bridge's sessions; proxy_client_removed.go)
	clientRemovedHoldersLock sync.Mutex
	clientRemovedHolders     []clientRemovedHolder

	// Each proxy id's last failed device creation, held for the configured
	// cooldown so a failing id cannot re-run its setup on
	// every open. creationFailureLock is taken under a pdState.StateLock and
	// takes no other lock.
	creationFailureLock     sync.Mutex
	creationFailures        map[server.Id]deviceCreationFailure
	creationFailureSweepLen int

	// Each proxy's devices in a row that closed idle without carrying user
	// traffic, which hold its next cold opens (proxy_device_unused_reopen.go).
	// Nil holds none.
	unusedReopens *unusedReopens

	// The ip lock, memoized. ValidCaller runs on EVERY accepted connection, so reading
	// the device config from redis each time would put a round-trip on the accept path.
	// The bounded TTL+LRU cache keeps that fast path without retaining every proxy id
	// observed during the whole process lifetime. Its capacity only evicts memoized
	// lookups; it never admits or rejects a hosted device or its traffic.
	lockCache *proxyLockCache

	// Converts observed device lifetime counters into identity-free process
	// deltas; sampled slot-full state does not establish event-time saturation.
	platformPreemptions proxyPlatformPreemptionTracker
}

type proxyLockEntry struct {
	// found is false when the proxy id has no config at all -- it was deleted, expired,
	// or never existed. That is cached too: an unknown proxy id being hammered must not
	// hit the db on every attempt.
	found       bool
	lockSubnets []netip.Prefix
	// the one provider the proxy is pinned to, or nil
	// (proxy_device_pinned_exit.go)
	pinnedExitClientId *server.Id
	expiry             time.Time
}

func NewProxyDeviceManagerWithDefaults(ctx context.Context) *ProxyDeviceManager {
	return NewProxyDeviceManager(ctx, DefaultProxyDeviceManagerSettings())
}

func NewProxyDeviceManager(ctx context.Context, settings *ProxyDeviceManagerSettings) *ProxyDeviceManager {
	cancelCtx, cancel := context.WithCancel(ctx)
	manager := &ProxyDeviceManager{
		ctx:              cancelCtx,
		cancel:           cancel,
		settings:         settings,
		closeDone:        make(chan struct{}),
		networkSpace:     settings.NetworkSpace,
		ownsNetworkSpace: settings.NetworkSpace == nil,
		proxyDevices:     map[server.Id]*proxyDeviceState{},
		creationFailures: map[server.Id]deviceCreationFailure{},
		clientDevices:    map[server.Id]map[server.Id]*ProxyDevice{},
		lockCache:        newProxyLockCache(settings.ProxyLockCacheMaxEntries, settings.ProxyLockCacheTtl),
		windowIdentityGate: newWindowIdentityRestoreGate(
			settings.HoldWindowIdentityRestore,
		),
		hostedSessions:         newHostedSessionCache(),
		unusedReopens:          newUnusedReopens(settings.UnusedReopen),
		speedRuns:              newSpeedRuns(settings.SpeedRuns),
		mintAdmission:          localclient.NewMintAdmission(settings.HostedMintConcurrency),
		contractAdmission:      localclient.NewContractAdmission(settings.HostedContractConcurrency),
		schedulerPauseDetector: connect.NewSchedulerPauseDetector(cancelCtx),
		bans:                   newProxyDeviceBans(cancelCtx, settings),
		dialPayers:             defaultProxyDialPayers,
	}
	if 0 < settings.ContractOriginNotificationSettings.MaxWaiters {
		// its goroutines park without I/O until a request registers a watch
		manager.contractOriginNotifications = model.NewContractOriginNotifications(cancelCtx, settings.ContractOriginNotificationSettings)
	}
	manager.networkSpaceBuilder = func(ctx context.Context) *sdk.NetworkSpace {
		return newProxyDeviceManagerNetworkSpace(ctx, settings.DialPreference)
	}
	manager.networkSpaceCloser = func(networkSpace *sdk.NetworkSpace) {
		networkSpace.Close()
	}
	manager.proxyDeviceBuilder = manager.newProxyDevice
	manager.buildLogf = glog.Infof
	manager.proxyDeviceConfigReader = model.GetProxyDeviceConfigForAdmission
	manager.proxyFeatureReader = model.ProxyFeatureAllowedForAdmission
	manager.proxyHostedReader = model.ProxyHostedAllowedForAdmission
	manager.pinnedExitOfflineReader = model.ProviderLivenessOffline
	if settings.FeatureUses != nil {
		manager.featureUseNoter = settings.FeatureUses.Note
	}
	proxyLockCacheCapacityGauge.Set(float64(manager.lockCache.maxEntries))
	if settings.ClientRemoved != nil {
		manager.clientRemoved = newClientRemovedSubscriber(cancelCtx, manager, settings.ClientRemoved)
	}
	return manager
}

// Notes one use of a Pro proxy feature by a proxy, in process only (the owner
// writes it in the background), so it is safe on the sign-in path. A manager
// without an owner notes nothing.
func (self *ProxyDeviceManager) noteFeatureUse(proxyId server.Id, feature string, useTime time.Time) {
	if self == nil || self.featureUseNoter == nil {
		return
	}
	self.featureUseNoter(proxyId, feature, useTime)
}

// Opens restoration after the old instance's drain-complete handoff. The
// gate first publishes every fresh snapshot formed by early lazy opens.
func (self *ProxyDeviceManager) ReleaseWindowIdentityRestore() {
	self.windowIdentityGate.Release()
}

// newProxyDeviceManagerNetworkSpace builds the one production NetworkSpace
// owned by a manager. It is lazy so construction-only unit tests do not need
// environment configuration.
func newProxyDeviceManagerNetworkSpace(ctx context.Context, dialPreference connect.DialPreference) *sdk.NetworkSpace {
	return sdk.NewPlatformNetworkSpace(
		ctx,
		server.RequireEnv(),
		server.RequireDomain(),
		newProxyDeviceConnectSettings(dialPreference),
	)
}

// The connect settings of the hosted devices' space, which every device's own
// strategy copies.
func newProxyDeviceConnectSettings(dialPreference connect.DialPreference) *connect.ConnectSettings {
	connectSettings := connect.DefaultConnectSettings()
	// Embedded devices must be silent: this host runs thousands of clients.
	connectSettings.Log = connect.NewNoopLogger()
	forceIpv4ProxyDeviceTransport(connectSettings)
	// after the wrapper, whose own dials it must not be asked for again
	connectSettings.DialPreference = dialPreference
	return connectSettings
}

// Main's hosted proxy clients use IPv4 for their API and Connect carriers.
// Public IPv6 listeners remain independent of this private SDK dial path.
// Copy before installing the wrapper so calling the original settings cannot
// recurse through the new DialContextSettings.
func forceIpv4ProxyDeviceTransport(settings *connect.ConnectSettings) {
	server.ForceIPv4ConnectSettings(settings)
}

// networkSpaceForDevice returns the single manager-owned NetworkSpace. sync.Once
// makes simultaneous cold device opens reuse its metadata and directory. The
// space still owns its own background strategy, but hosted DeviceLocal gives
// every proxy device a private control strategy (including DoH cache and
// admission state) and a private API session.
func (self *ProxyDeviceManager) networkSpaceForDevice() *sdk.NetworkSpace {
	self.networkSpaceOnce.Do(func() {
		if self.networkSpace == nil {
			select {
			case <-self.ctx.Done():
				return
			default:
			}
			self.networkSpace = self.networkSpaceBuilder(self.ctx)
		}
	})
	return self.networkSpace
}

// Opens a device with the manager's lifetime. A caller that starts construction
// retains its synchronous setup and unpublished-device cleanup ownership. Its
// build line names no caller; the service's entry points open through
// openProxyDeviceFor or with a caller in their context.
func (self *ProxyDeviceManager) OpenProxyDevice(proxyId server.Id) (*ProxyDevice, error) {
	return self.openProxyDevice(self.ctx, proxyId, false)
}

// OpenProxyDevice for a caller, which a construction this open starts logs
// (proxy_device_build_log.go).
func (self *ProxyDeviceManager) openProxyDeviceFor(caller proxyDeviceCaller, proxyId server.Id) (*ProxyDevice, error) {
	return self.openProxyDevice(withProxyDeviceCaller(self.ctx, caller), proxyId, false)
}

// Bounds this caller's wait while keeping shared construction and the device
// owned by the manager. Cancellation never stops another caller's setup. A
// caller in ctx (withProxyDeviceCaller) is the one a construction this open
// starts logs.
func (self *ProxyDeviceManager) OpenProxyDeviceWithContext(ctx context.Context, proxyId server.Id) (*ProxyDevice, error) {
	return self.openProxyDevice(ctx, proxyId, true)
}

// Starts opening the proxy's device and returns at once, for a session that
// signed in and dials next: the device's construction and its window's first
// exit overlap the client's request round trip, and the dial joins this
// construction (openProxyDevice coalesces one per proxy id). A live device or
// a construction in flight starts nothing. The caller has admitted the caller
// and the plan. A failure holds the next construction back for its cooldown,
// as for any open, and the dial reports it. Shutdown joins the worker.
func (self *ProxyDeviceManager) startOpenProxyDevice(caller proxyDeviceCaller, proxyId server.Id) {
	if self.proxyDeviceOpenOrOpening(proxyId) {
		return
	}
	self.lifecycleLock.Lock()
	if self.closed || self.ctx.Err() != nil {
		self.lifecycleLock.Unlock()
		return
	}
	self.openWorkers.Add(1)
	self.lifecycleLock.Unlock()
	go server.HandleError(func() {
		defer self.openWorkers.Done()
		if _, err := self.openProxyDeviceFor(caller, proxyId); err != nil {
			if glog.V(1) {
				glog.Infof("[proxy][%s]open at sign-in err=%s\n", proxyId, err)
			}
		}
	})
}

// Whether the proxy's device is installed and live, or being constructed.
func (self *ProxyDeviceManager) proxyDeviceOpenOrOpening(proxyId server.Id) bool {
	self.stateLock.RLock()
	pdState, ok := self.proxyDevices[proxyId]
	self.stateLock.RUnlock()
	if !ok {
		return false
	}
	pdState.StateLock.Lock()
	defer pdState.StateLock.Unlock()
	if pdState.creating != nil {
		return true
	}
	pd := pdState.ProxyDevice
	return pd != nil && pd.Active()
}

// Admits an opener and coalesces one construction per id. A cancellable creator
// transfers its construction to a separately retained manager worker.
func (self *ProxyDeviceManager) openProxyDevice(ctx context.Context, proxyId server.Id, cancellableCreator bool) (*ProxyDevice, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// a client's open of a proxy pinned to one provider that is offline is
	// refused before any device or lock (proxy_device_pinned_exit.go)
	if unusedReopenHeldPath(proxyDeviceCallerFromContext(ctx).path) {
		if err := self.checkPinnedExit(ctx, proxyId); err != nil {
			return nil, err
		}
	}
	self.lifecycleLock.Lock()
	if self.closed {
		self.lifecycleLock.Unlock()
		return nil, fmt.Errorf("Proxy device manager closed.")
	}
	if err := self.ctx.Err(); err != nil {
		self.lifecycleLock.Unlock()
		return nil, err
	}
	self.openWorkers.Add(1)
	self.lifecycleLock.Unlock()
	defer self.openWorkers.Done()

	pdState := func() *proxyDeviceState {
		// fast path: an existing entry, read concurrently (the common case)
		self.stateLock.RLock()
		pdState, ok := self.proxyDevices[proxyId]
		if ok {
			pdState.users.Add(1)
		}
		self.stateLock.RUnlock()
		if ok {
			return pdState
		}
		// slow path: create the entry under the write lock, double-checking in
		// case another opener created it between the RUnlock and the Lock
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if pdState, ok = self.proxyDevices[proxyId]; !ok {
			pdState = &proxyDeviceState{}
			self.proxyDevices[proxyId] = pdState
		}
		pdState.users.Add(1)
		return pdState
	}()
	defer self.releaseProxyDeviceState(proxyId, pdState)

	for {
		pdState.StateLock.Lock()
		if err := ctx.Err(); err != nil {
			pdState.StateLock.Unlock()
			return nil, err
		}
		if err := self.ctx.Err(); err != nil {
			pdState.StateLock.Unlock()
			return nil, err
		}

		// reuse a live device. The open holds it like traffic but is not
		// traffic (noteOpen): a device opened and never used closes sooner.
		if pd := pdState.ProxyDevice; pd != nil {
			if pd.Active() && pd.noteOpen() {
				pdState.StateLock.Unlock()
				return pd, nil
			}
			// The proxy or its DeviceLocal lifecycle ended. A merely unsatisfied
			// window stays installed and keeps refilling under the same device.
			pd.Cancel()
			pdState.ProxyDevice = nil
			self.removeClientDevice(proxyId, pd)
		}

		// if another opener is already creating a device for this proxy id, wait
		// for its result instead of creating a duplicate — and wait WITHOUT
		// holding any lock, so a slow creation never serializes other proxy ids
		// (or, via the wg data path, other clients).
		if c := pdState.creating; c != nil {
			pdState.StateLock.Unlock()
			select {
			case <-c.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-self.ctx.Done():
				return nil, self.ctx.Err()
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if c.err != nil {
				return nil, c.err
			}
			// a device was published; loop to validate and adopt it
			continue
		}

		// a failed creation holds the next one back for its cooldown
		if err := self.creationCooldown(proxyId); err != nil {
			pdState.StateLock.Unlock()
			return nil, err
		}

		caller := proxyDeviceCallerFromContext(ctx)
		// a proxy whose last devices relayed nothing builds again for a client
		// only on a retry or a probe (proxy_device_unused_reopen.go)
		if err := self.unusedReopens.admit(proxyId, caller.path, time.Now()); err != nil {
			pdState.StateLock.Unlock()
			return nil, err
		}

		// become the creator: publish an in-flight marker, release the lock, then
		// create the device (db load + DeviceLocal + tun) with NO lock held so the
		// cold start never blocks other proxy ids/clients (fix E). The marker
		// keeps this opener's caller for the build line; the cancellable
		// creator's ctx ends with its request, and the caller outlives it here.
		c := &deviceCreation{
			done:   make(chan struct{}),
			caller: caller,
		}
		pdState.creating = c
		if cancellableCreator {
			// This admitted opener keeps both counts nonzero until ownership is
			// transferred, so shutdown and map cleanup also join the new worker.
			self.openWorkers.Add(1)
			pdState.users.Add(1)
		}
		pdState.StateLock.Unlock()
		if cancellableCreator {
			go func() {
				defer self.openWorkers.Done()
				defer self.releaseProxyDeviceState(proxyId, pdState)
				self.createProxyDevice(proxyId, pdState, c)
			}()
			continue
		}
		return self.createProxyDevice(proxyId, pdState, c)
	}
}

// Publishes one construction result, completes every waiter, and joins any
// rejected device's cleanup. The caller owns its worker and state references.
func (self *ProxyDeviceManager) createProxyDevice(proxyId server.Id, pdState *proxyDeviceState, c *deviceCreation) (*ProxyDevice, error) {
	// Each new device owns the configured 24 MiB target. Other devices
	// cannot consume or reject this device's admission budget.
	// Construction owns the signed proxy's durable configuration and identity
	// reads. Recover here so every coalesced opener receives a completed result.
	buildStart := time.Now()
	pd, err := server.HandleError2(func() (*ProxyDevice, error) {
		return self.proxyDeviceBuilder(proxyId)
	}, func(err error) (*ProxyDevice, error) {
		return nil, err
	})
	if err == nil && pd != nil {
		// before publication, so every opener reads how it was opened
		pd.setup.built(proxyId, buildStart, time.Now())
		// once per construction: only the creator runs this, and the openers
		// waiting on c log nothing
		self.logBuild(proxyId, pd, c.caller)
		// before publication, as traffic can come only through the published
		// device: its first user traffic forgets the proxy's unused closes
		if unusedReopens := self.unusedReopens; unusedReopens != nil {
			pd.firstTraffic = func() {
				unusedReopens.carriedTraffic(proxyId)
			}
		}
	}

	accepted := false
	pdState.StateLock.Lock()
	pdState.creating = nil
	if err == nil {
		self.lifecycleLock.Lock()
		if self.closed {
			err = fmt.Errorf("Proxy device manager closed.")
		} else if cancelErr := self.ctx.Err(); cancelErr != nil {
			err = cancelErr
		} else {
			self.deviceWorkers.Add(2)
			pdState.ProxyDevice = pd
			accepted = true
		}
		self.lifecycleLock.Unlock()
	}
	if accepted {
		self.addClientDevice(proxyId, pd)
	}
	if err != nil {
		// before the state unlocks, so no opener starts another creation
		// between this failure and its cooldown
		self.holdCreation(proxyId, err)
	}
	pdState.StateLock.Unlock()

	if accepted {
		pd.setup.installed(pd.proxyDeviceState())
		pd.route.watch(pd.proxyDeviceState())
		self.startProxyDevice(proxyId, pd)
	} else {
		if pd != nil {
			_ = pd.Close()
		}
	}

	// waiters re-read pdState.ProxyDevice (re-validating liveness) on wake, so
	// only the error needs to be shared directly
	c.err = err
	close(c.done)

	if err != nil {
		return nil, err
	}
	return pd, nil
}

// An opener may retain a state pointer while construction or teardown runs
// without the manager map lock. Remove an empty entry only after the last such
// opener releases it; otherwise another opener could publish a device into a
// detached state that the manager can no longer close.
func (self *ProxyDeviceManager) releaseProxyDeviceState(proxyId server.Id, pdState *proxyDeviceState) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if pdState.users.Add(-1) != 0 || self.proxyDevices[proxyId] != pdState {
		return
	}
	pdState.StateLock.Lock()
	defer pdState.StateLock.Unlock()
	if pdState.ProxyDevice == nil && pdState.creating == nil {
		delete(self.proxyDevices, proxyId)
	}
}

// errProxyDeviceNotFound: the proxy id has no device configuration. It was
// removed or expired, or never existed.
var errProxyDeviceNotFound = errors.New("Proxy device does not exist.")

// One failed setup's result and the next time this id may construct again.
type deviceCreationFailure struct {
	err        error
	retryAfter time.Time
}

// The failure of the proxy id's last device creation while its cooldown
// lasts, else nil.
func (self *ProxyDeviceManager) creationCooldown(proxyId server.Id) error {
	self.creationFailureLock.Lock()
	defer self.creationFailureLock.Unlock()
	failure, ok := self.creationFailures[proxyId]
	if !ok {
		return nil
	}
	if time.Now().Before(failure.retryAfter) {
		return failure.err
	}
	delete(self.creationFailures, proxyId)
	return nil
}

// Whether the proxy id's last device creation, moments ago, found the proxy
// gone (proxy_gone.go).
func (self *ProxyDeviceManager) proxyFoundGone(proxyId server.Id) bool {
	return proxyDeviceGone(self.creationCooldown(proxyId))
}

// Holds the proxy id's next device creation back for the cooldown. A proxy
// that is gone stays gone, so that verdict is held for as long as the caller
// check remembers an id without a configuration.
func (self *ProxyDeviceManager) holdCreation(proxyId server.Id, err error) {
	if self.settings.DeviceCreationRetryTimeout <= 0 {
		return
	}
	retryTimeout := self.settings.DeviceCreationRetryTimeout
	if proxyDeviceGone(err) {
		retryTimeout = max(retryTimeout, self.settings.ProxyLockCacheTtl)
	}
	self.creationFailureLock.Lock()
	defer self.creationFailureLock.Unlock()
	now := time.Now()
	if self.creationFailureSweepLen <= len(self.creationFailures) {
		for id, failure := range self.creationFailures {
			if !now.Before(failure.retryAfter) {
				delete(self.creationFailures, id)
			}
		}
		self.creationFailureSweepLen = max(1, self.settings.CreationFailureSweepMinEntries, 2*len(self.creationFailures))
	}
	self.creationFailures[proxyId] = deviceCreationFailure{
		err:        err,
		retryAfter: now.Add(retryTimeout),
	}
}

// Constructs one authenticated device owner without publishing or starting it.
// Its configuration and identity reads may use PostgreSQL; setup runs without
// manager or device-state locks and is never repeated by an established tun.
func (self *ProxyDeviceManager) newProxyDevice(proxyId server.Id) (*ProxyDevice, error) {
	proxyDeviceConfig := self.proxyDeviceConfigReader(self.ctx, proxyId)
	if proxyDeviceConfig == nil {
		return nil, errProxyDeviceNotFound
	}

	networkSpace := self.networkSpaceForDevice()
	if networkSpace == nil {
		return nil, fmt.Errorf("Proxy device manager closed.")
	}

	pd, err := NewProxyDevice(self.ctx, proxyDeviceConfig, networkSpace, self.proxyDeviceSettings())
	if err != nil {
		return nil, err
	}

	return pd, nil
}

// The settings this manager opens each device with: the manager's device
// policy and the bounds and placement every device of the manager shares.
func (self *ProxyDeviceManager) proxyDeviceSettings() *ProxyDeviceSettings {
	settings := DefaultProxyDeviceSettingsWithBufferSize(self.settings.SequenceBufferSize)
	settings.ClientSecurityPolicyGenerator = self.settings.ClientSecurityPolicyGenerator
	settings.MemoryTargetByteCount = self.settings.DeviceMemoryTargetByteCount
	settings.HostedEvaluationPoolMultiple = self.settings.HostedEvaluationPoolMultiple
	settings.PlatformPlacement = self.settings.PlatformPlacement
	settings.windowIdentityGate = self.windowIdentityGate
	settings.hostedSessions = self.hostedSessions
	settings.speedRuns = self.speedRuns
	settings.mintAdmission = self.mintAdmission
	settings.contractAdmission = self.contractAdmission
	settings.contractOriginNotifications = self.contractOriginNotifications
	settings.schedulerPauseDetector = self.schedulerPauseDetector
	settings.hostedSmtpAttempt = self.bans.report
	settings.windowClientStats = self.settings.WindowClientStats
	settings.coldStartTrial = self.settings.coldStartTrial
	settings.DisableStrictWindowHandover = self.settings.DisableStrictWindowHandover
	return settings
}

// Runs the externally managed device lifecycle and its idle watcher. The
// caller publishes the device and admits both workers before calling this.
func (self *ProxyDeviceManager) startProxyDevice(proxyId server.Id, pd *ProxyDevice) {
	go server.HandleError(func() {
		defer self.deviceWorkers.Done()
		defer func() {
			// forget the device (if it is still the installed one), then close it
			// OUTSIDE the manager lock: deviceLocal/tun close can block, and holding
			// stateLock across it would stall OpenProxyDevice for every other proxy
			// id — and, via the wg data path, every other client (fix C).
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()

				if pdState, ok := self.proxyDevices[proxyId]; ok {
					pdState.StateLock.Lock()
					defer pdState.StateLock.Unlock()

					if pd == pdState.ProxyDevice {
						pdState.ProxyDevice = nil
						self.removeClientDevice(proxyId, pd)
					}
					// drop the empty entry to keep the map bounded under churn, but
					// only when nothing is installed and no creation is in flight (a
					// concurrent opener may hold this pdState, about to publish).
					if pdState.ProxyDevice == nil && pdState.creating == nil && pdState.users.Load() == 0 {
						delete(self.proxyDevices, proxyId)
					}
				}
			}()
			pd.Close()
		}()
		pd.Run()
	})

	go server.HandleError(func() {
		defer self.deviceWorkers.Done()
		if self.clientRemoved != nil {
			self.clientRemoved.checkInstalledDevice(pd)
		}
		for {
			if done, closedUnused := pd.cancelIfIdle(); done {
				if closedUnused {
					self.unusedReopens.closedUnused(proxyId, time.Now())
				}
				return
			}

			select {
			case <-pd.Done():
				return
			case <-time.After(self.settings.CheckProxyDeviceIdleTimeout):
			}
		}
	})
}

// ValidCaller reports whether a caller at `addr` is authorized to use `proxyId`.
//
// This enforces the ip lock the CUSTOMER asked for. `proxy_config.lock_caller_ip` pins a
// proxy to the ip that created it; `proxy_config.lock_ip_list` pins it to an explicit set
// of addresses or CIDRs. Both are recorded as LockSubnets on the proxy device config.
//
// It used to be `// FIXME` returning true, so the lock was never applied AT ALL. A
// customer who explicitly asked that their proxy be usable only from their own ip got no
// restriction whatsoever — anyone holding the signed proxy id could use it from anywhere.
// The feature existed, was requested, was stored, and was then ignored.
//
// A proxy id with no config is DENIED: it was deleted, expired, or never existed, and an
// unknown proxy is not an authorized one. (A redis or db outage panics rather than
// returning nil, so nil genuinely means "not found" — an outage cannot quietly turn this
// into a deny-all.)
func (self *ProxyDeviceManager) ValidCaller(proxyId server.Id, addr netip.Addr) bool {
	return self.checkCaller(proxyId, addr) == nil
}

// errCallerNotAuthorized: the caller may not use the proxy. It is outside the
// ip lock, or the plan does not include the feature.
var errCallerNotAuthorized = errors.New("Not authorized")

// checkCaller is ValidCaller with the refusal's reason: errProxyDeviceNotFound
// for a proxy id with no config, or whose device's construction has just found
// the proxy gone, errCallerNotAuthorized for a caller outside the ip lock.
func (self *ProxyDeviceManager) checkCaller(proxyId server.Id, addr netip.Addr) error {
	return self.checkCallerWithContext(self.ctx, proxyId, addr)
}

// Retains the request's deadline through cold configuration reads and preserves
// raised database cancellation as an error, never an authorization refusal.
func (self *ProxyDeviceManager) checkCallerWithContext(ctx context.Context, proxyId server.Id, addr netip.Addr) error {
	return server.HandleRequestError1(ctx, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// a removed proxy's configuration can outlive its client. The verdict
		// is the construction's own read of the client, never a removal
		// notice, and a proxy created again has a new id. A client that keeps
		// signing in is refused again and again, so only the admission
		// outcome counts each refusal
		if self.proxyFoundGone(proxyId) {
			return errProxyDeviceNotFound
		}
		entry := self.proxyLock(ctx, proxyId)
		if err := ctx.Err(); err != nil {
			return err
		}

		// the refusal lines name neither the caller's address nor any hash of it
		// (a peppered hash of an ipv4 address is reversible over the address
		// space), nor the lock subnets, which for a LockCallerIp config are the
		// customer's /32 (owner 2026-12-01: no logs, full stop)
		if !entry.found {
			glog.Infof("[proxy]caller refused: proxy %s has no config\n", proxyId)
			return errProxyDeviceNotFound
		}

		if len(entry.lockSubnets) == 0 {
			// the customer did not ask for an ip lock
			return nil
		}

		for _, lockSubnet := range entry.lockSubnets {
			if subnetContains(lockSubnet, addr) {
				return nil
			}
		}

		glog.Infof(
			"[proxy]caller refused: outside the ip lock for proxy %s (%d subnets)\n",
			proxyId, len(entry.lockSubnets),
		)
		return errCallerNotAuthorized
	}, func(err error) error {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		return err
	})
}

// Checks one connection's plan under its own deadline. Model reads may raise;
// cancellation and lookup failures must remain distinct from a denied feature.
// A denial for want of hosted proxies in the plan says so
// (errHostedProxyProRequired).
func (self *ProxyDeviceManager) checkFeature(ctx context.Context, proxyId server.Id, feature string) error {
	return server.HandleRequestError1(ctx, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		allowed := self.proxyFeatureReader(ctx, proxyId, feature)
		if err := ctx.Err(); err != nil {
			return err
		}
		if !allowed {
			if !self.hostedProxyAllowed(ctx, proxyId) {
				return errHostedProxyProRequired
			}
			return errCallerNotAuthorized
		}
		return nil
	}, func(err error) error {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		return err
	})
}

// proxyLock returns the ip lock for a proxy id, memoized.
func (self *ProxyDeviceManager) proxyLock(ctx context.Context, proxyId server.Id) proxyLockEntry {
	now := time.Now()

	result := self.lockCache.get(proxyId, now)
	if result.expired > 0 {
		proxyLockCacheExpirationsCounter.Add(float64(result.expired))
	}
	proxyLockCacheEntriesGauge.Set(float64(result.size))
	if result.found {
		proxyLockCacheHitsCounter.Inc()
		return result.entry
	}
	proxyLockCacheMissesCounter.Inc()

	proxyDeviceConfig := self.proxyDeviceConfigReader(ctx, proxyId)
	// A canceled read must not publish a negative cache entry for other callers.
	server.Raise(ctx.Err())

	entry := proxyLockEntry{
		found:  proxyDeviceConfig != nil,
		expiry: now.Add(self.settings.ProxyLockCacheTtl),
	}
	if proxyDeviceConfig != nil {
		entry.lockSubnets = proxyDeviceConfig.LockSubnets
		entry.pinnedExitClientId = pinnedExitClientId(proxyDeviceConfig)
	}
	if self.settings.ProxyLockCacheTtl <= 0 || self.settings.ProxyLockCacheMaxEntries <= 0 {
		return entry
	}

	result = self.lockCache.put(proxyId, entry, now)
	if result.expired > 0 {
		proxyLockCacheExpirationsCounter.Add(float64(result.expired))
	}
	if result.evicted > 0 {
		proxyLockCacheEvictionsCounter.Add(float64(result.evicted))
	}
	proxyLockCacheEntriesGauge.Set(float64(result.size))
	return result.entry
}

// subnetContains reports whether addr falls inside subnet, normalizing v4-mapped-v6.
//
// A dual-stack listener reports an ipv4 peer as ::ffff:a.b.c.d, and netip.Prefix.Contains
// is false across address families. Without this normalization an ipv4 lock would never
// match an ipv4 caller — and the customer would be locked out of their own proxy by the
// very feature meant to protect it.
func subnetContains(subnet netip.Prefix, addr netip.Addr) bool {
	if subnet.Contains(addr) {
		return true
	}

	unmappedAddr := addr.Unmap()
	if unmappedAddr != addr && subnet.Contains(unmappedAddr) {
		return true
	}

	if subnet.Addr().Is4In6() {
		if bits := subnet.Bits() - 96; 0 <= bits {
			if unmappedSubnet, err := subnet.Addr().Unmap().Prefix(bits); err == nil {
				if unmappedSubnet.Contains(unmappedAddr) {
					return true
				}
			}
		}
	}

	return false
}

// ActiveProxyIds returns the proxy ids of open devices whose last activity
// falls within the window. This feeds the per-(host, block) activity set
// that a replacement instance pre-warms from (PROXYDRAIN1.md §3.3).
func (self *ProxyDeviceManager) ActiveProxyIds(window time.Duration) []server.Id {
	pds := func() map[server.Id]*ProxyDevice {
		self.stateLock.RLock()
		defer self.stateLock.RUnlock()
		pds := make(map[server.Id]*ProxyDevice, len(self.proxyDevices))
		for proxyId, pdState := range self.proxyDevices {
			pdState.StateLock.Lock()
			pd := pdState.ProxyDevice
			pdState.StateLock.Unlock()
			if pd != nil {
				pds[proxyId] = pd
			}
		}
		return pds
	}()

	activityStartTime := time.Now().Add(-window)
	proxyIds := []server.Id{}
	for proxyId, pd := range pds {
		select {
		case <-pd.Done():
			continue
		default:
		}
		if activityStartTime.Before(time.Unix(0, pd.lastActivityNanos.Load())) {
			proxyIds = append(proxyIds, proxyId)
		}
	}
	return proxyIds
}

// DeviceCount reports the number of proxy ids with an installed device.
func (self *ProxyDeviceManager) DeviceCount() int {
	self.stateLock.RLock()
	defer self.stateLock.RUnlock()
	return len(self.proxyDevices)
}

// Indexes a device just installed for the proxy id under its client. The
// caller holds the proxy id's pdState.StateLock.
func (self *ProxyDeviceManager) addClientDevice(proxyId server.Id, pd *ProxyDevice) {
	self.clientLock.Lock()
	defer self.clientLock.Unlock()
	proxyDevices, ok := self.clientDevices[pd.clientId]
	if !ok {
		proxyDevices = map[server.Id]*ProxyDevice{}
		self.clientDevices[pd.clientId] = proxyDevices
	}
	proxyDevices[proxyId] = pd
}

// Unindexes a device just uninstalled from the proxy id. The caller holds the
// proxy id's pdState.StateLock. A device installed without the index (tests
// install devices directly) is not there.
func (self *ProxyDeviceManager) removeClientDevice(proxyId server.Id, pd *ProxyDevice) {
	self.clientLock.Lock()
	defer self.clientLock.Unlock()
	proxyDevices := self.clientDevices[pd.clientId]
	if proxyDevices[proxyId] != pd {
		return
	}
	delete(proxyDevices, proxyId)
	if len(proxyDevices) == 0 {
		delete(self.clientDevices, pd.clientId)
	}
}

// Cancels each installed device of the client, as an idle device is canceled:
// the device's worker then uninstalls and closes it. Canceling never blocks.
// The reports of one removal can come together, and each device is canceled by
// one of them. Returns the number of devices this call canceled, and the number
// installed, canceled ones that are not uninstalled yet included.
func (self *ProxyDeviceManager) cancelClientDevices(clientId server.Id) (canceledCount int, installedCount int) {
	pds := func() []*ProxyDevice {
		self.clientLock.Lock()
		defer self.clientLock.Unlock()
		return slices.Collect(maps.Values(self.clientDevices[clientId]))
	}()
	for _, pd := range pds {
		select {
		case <-pd.Done():
		default:
			if pd.clientRemoved.CompareAndSwap(false, true) {
				pd.Cancel()
				canceledCount += 1
			}
		}
	}
	return canceledCount, len(pds)
}

// The clients with installed devices.
func (self *ProxyDeviceManager) deviceClientIds() []server.Id {
	self.clientLock.Lock()
	defer self.clientLock.Unlock()
	return slices.Collect(maps.Keys(self.clientDevices))
}

// Requests manager shutdown and starts asynchronous ownership cleanup. This
// remains safe from a device callback; external owners use CloseAndWait.
func (self *ProxyDeviceManager) Close() {
	self.lifecycleLock.Lock()
	if !self.closed {
		self.closed = true
		self.cancel()
	}
	self.lifecycleLock.Unlock()

	self.joinOnce.Do(func() {
		go func() {
			self.openWorkers.Wait()
			self.deviceWorkers.Wait()
			// the removed client subscriber stops with the manager's context
			if self.clientRemoved != nil {
				<-self.clientRemoved.Done()
			}
			// and so does the ban worker
			<-self.bans.done
			// every device's authority has stopped creating contracts
			self.contractAdmission.Close()
			// and holds no watch or route refusal lookup
			if self.contractOriginNotifications != nil {
				self.contractOriginNotifications.Close()
			}
			// Prevent a test-only direct lazy lookup from constructing an owned
			// session after all admitted production opens have drained.
			self.networkSpaceOnce.Do(func() {})
			if self.ownsNetworkSpace && self.networkSpace != nil {
				self.networkSpaceCloser(self.networkSpace)
			}
			close(self.closeDone)
		}()
	})
}

// Joins every admitted open and device worker before releasing the shared
// NetworkSpace. External process owners use this; callbacks may use Close.
func (self *ProxyDeviceManager) CloseAndWait(ctx context.Context) error {
	self.Close()
	select {
	case <-self.closeDone:
		return nil
	default:
	}
	select {
	case <-self.closeDone:
		return nil
	case <-ctx.Done():
		select {
		case <-self.closeDone:
			return nil
		default:
			return ctx.Err()
		}
	}
}

type proxyDeviceState struct {
	StateLock   sync.Mutex
	ProxyDevice *ProxyDevice
	// users counts openers and construction workers retaining this state pointer. A
	// lookup increments it under manager.stateLock before teardown may remove
	// the map entry; its zero check is performed with that lock held.
	users atomic.Int64
	// creating is non-nil while an opener is creating a device for this proxy id.
	// Other openers wait on it instead of creating a duplicate, and without
	// holding StateLock across the (slow) creation.
	creating *deviceCreation
}

// deviceCreation lets concurrent openers for the same proxy id wait on an
// in-flight device creation: done is closed when it finishes, and err carries a
// creation failure to the waiters (success is read back from pdState.ProxyDevice).
type deviceCreation struct {
	done chan struct{}
	err  error
	// the opener that started the creation, which its build line names
	caller proxyDeviceCaller
}

// defaultProxyDeviceIdleRefillHold is how long a device may go without user
// traffic or an open (its activity, see ProxyDeviceSettings.
// ProxyDeviceIdleTimeout) before its below-target windows stop refilling
// (connect IdleRefillHold). A held window keeps one exit once the device has
// been idle for the longer of the hold and its sequence idle timeouts, ten
// minutes in the hosted low memory profile (connect's idle trim, owner
// 2026-11-15), and the device's next user traffic refills it at once; until
// then it lists, mints and dials nothing. Without the hold every below-target
// window of an idle device refills until the device is reaped: on Main at
// 17:20Z on 2026-11-05, 22,200 devices were live and 3,268 had moved user
// traffic in the last ten minutes, while the quality windows built about 48
// candidates a second. Ten minutes is the activity window the active-device
// count uses, so a user pausing for less never sees the hold.
const defaultProxyDeviceIdleRefillHold = 10 * time.Minute

// The gap in user traffic after which the next activity signals the device's
// windows (connect NoteUserActivity), so a busy relay costs one swap per
// update. Any window held for idleness waits at least BalanceRestoreSpreadIdle
// (1 minute) or IdleRefillHold of no activity, far longer than this, so the
// first activity after such a wait always signals.
const proxyDeviceActivityWakeGap = time.Second

// The hold of a free device that has carried user traffic
// (ProxyDeviceSettings.FreeProxyDeviceIdleTimeout): the activity window of the
// idle refill hold (and the unused hold until 2026-12-07), in place of a Pro
// device's 45 minutes (owner, 2026-11-24). A free device idle that long is closed and
// frees its windows' exits and memory; its next use builds a new device.
const defaultFreeProxyDeviceIdleTimeout = 10 * time.Minute

// The exits of a free device's quality and speed windows
// (ProxyDeviceSettings.FreeQualityWindowSize, FreeSpeedWindowSize): two and
// one, in place of the 32-MiB memory profile's five and one (owner,
// 2026-11-24). Hosted devices build no limited window
// (newProxyDeviceLocalSettings), free ones included.
const defaultFreeProxyDeviceQualityWindowSize = 2
const defaultFreeProxyDeviceSpeedWindowSize = 1

func DefaultProxyDeviceSettings() *ProxyDeviceSettings {
	return DefaultProxyDeviceSettingsWithBufferSize(32)
}

func DefaultProxyDeviceSettingsWithBufferSize(bufferSize int) *ProxyDeviceSettings {
	return &ProxyDeviceSettings{
		ProxyDeviceDescription:       "resident proxy",
		ProxyDeviceSpec:              "resident proxy",
		Mtu:                          connect.DefaultMtu,
		ProxyDeviceIdleTimeout:       45 * time.Minute,
		ProxyDeviceUnusedIdleTimeout: 2 * time.Minute,
		FreeProxyDeviceIdleTimeout:   defaultFreeProxyDeviceIdleTimeout,
		FreeQualityWindowSize:        defaultFreeProxyDeviceQualityWindowSize,
		FreeSpeedWindowSize:          defaultFreeProxyDeviceSpeedWindowSize,
		IdleRefillHold:               defaultProxyDeviceIdleRefillHold,
		SequenceBufferSize:           bufferSize,
		MemoryTargetByteCount:        defaultProxyDeviceMemoryTargetByteCount,
		HostedEvaluationPoolMultiple: defaultHostedEvaluationPoolMultiple,
		ResolverNamedTlsTimeout:      1500 * time.Millisecond,
		// the hello takes the round trip the connect took, with half as much
		// again for its jitter and the exit's own work
		ResolverNamedTlsConnectMultiple: 1.5,
		ResolverDialTimeout:             8 * time.Second,
		// the connect, that wait, and as long again for each of the connect
		// and the handshake of the dial without the name
		ResolverDialConnectMultiple: 5.5,
	}
}

type ProxyDeviceSettings struct {
	ProxyDeviceDescription        string
	ProxyDeviceSpec               string
	ClientSecurityPolicyGenerator func(context.Context, *connect.SecurityPolicyStatsCollector) connect.SecurityPolicy
	Mtu                           int
	// How long a device that has carried user traffic is held past its last
	// activity. User traffic is a packet from a WireGuard peer or back to it, a
	// byte either way on an HTTP or SOCKS relay connection, or an attached
	// device-rpc session (UpdateActivity). Activity is user traffic or an open
	// of the live device (noteOpen). The device's own upkeep on its tun (DoH
	// keepalive pings, resolver refreshes) is neither. 45 minutes is the
	// owner's hold, kept on 2026-11-05 (CPUOPT5), and a Pro device's; a free
	// device holds for FreeProxyDeviceIdleTimeout when that is shorter.
	ProxyDeviceIdleTimeout time.Duration
	// How long a device that has carried no user traffic since it opened is
	// held past its last activity, when that is shorter than
	// ProxyDeviceIdleTimeout. An open is activity, so a device opened again and
	// again keeps its hold while the opens keep coming, and its first user
	// traffic gives it the full hold at once. On 2026-11-14 repeated cold opens
	// that never relayed traffic reached about 57k hosted proxies an hour, and
	// since devices open on first use each hour opened 17-20k devices that
	// relayed nothing yet held their windows' consumer connections for the
	// whole 45 minutes (live devices 17k to 46k, connected clients 156k to
	// 300k); the hold became ten minutes. Two minutes since 2026-12-07, when
	// such opens came at three times that rate: live devices on the hosted
	// proxy hosts went from 33k to 66k, garbage collection took 10 to 19 cores
	// a host and mints were refused at about 1,850 a second. A client that
	// retries a dial more than two minutes after its last one, having carried
	// nothing, gets a new device. Nonpositive holds an unused device as long as
	// a used one.
	ProxyDeviceUnusedIdleTimeout time.Duration
	// How long a free device that has carried user traffic is held past its
	// last activity, when that is shorter than ProxyDeviceIdleTimeout. A free
	// device is one whose hosted credential carries no pro claim
	// (localclient.Authority.Pro): its network had no Pro when the credential
	// was minted. See defaultFreeProxyDeviceIdleTimeout. Nonpositive holds a
	// free device as long as a Pro one.
	FreeProxyDeviceIdleTimeout time.Duration
	// The exits of a free device's quality window (sdk
	// DeviceLocalSettings.QualityWindowSize), in place of its memory
	// profile's. A stored performance profile that fixes a window is held to
	// the free device's total, FreeQualityWindowSize plus FreeSpeedWindowSize
	// (model.FreeProxyPerformanceProfile). Nonpositive keeps the profile's
	// size.
	FreeQualityWindowSize int
	// The exits of a free device's speed window, as FreeQualityWindowSize is
	// the quality window's. Nonpositive keeps the profile's size.
	FreeSpeedWindowSize int
	// How long the device may go without user traffic before its
	// below-target windows stop refilling until the next user traffic
	// (connect IdleRefillHold; see defaultProxyDeviceIdleRefillHold).
	// Nonpositive refills them whether or not the device is used.
	IdleRefillHold     time.Duration
	SequenceBufferSize int
	// MemoryTargetByteCount sizes the shared SDK low profile's private DNS,
	// mux, transfer, P2P, and carrier budgets. A positive override preserves
	// the low profile; it is not a whole-device RSS or process-wide limit.
	MemoryTargetByteCount model.ByteCount
	// DisableWindowIdentityPersistence turns off the window identity store
	// (PROXYDRAIN1.md §3.5); a recreated device then mints fresh window
	// client ids, orphaning established inner flows (the pre-persistence
	// behavior).
	DisableWindowIdentityPersistence bool
	// HostedEvaluationPoolMultiple is the evaluation pool multiple of every
	// window the device builds (connect ReliabilitySettings
	// EvaluationPoolMultiple). Nonpositive keeps the connect default.
	HostedEvaluationPoolMultiple int
	// How long the tun's resolver waits, once connected, for a server's hello
	// to a handshake that carries the operator's name before it dials that
	// server again without one (connect TunSettings.DohNamedTlsTimeout). It
	// covers a round trip through a distant exit, about a second, with room.
	// Nonpositive keeps connect's default.
	ResolverNamedTlsTimeout time.Duration
	// The tun runs in a data center, but the exit may be a phone on a slow
	// link: the wait is at least this multiple of what the connection's own
	// connect took (connect TunSettings.DohNamedTlsConnectMultiple).
	// Nonpositive leaves ResolverNamedTlsTimeout as it is.
	ResolverNamedTlsConnectMultiple float64
	// How long one connection of the tun's resolver may take in all, its tcp
	// connect and handshakes together (connect TunSettings.DohDialTlsTimeout):
	// the in-tunnel resolver's handshake bound in the apps, and about a quarter
	// of a request's dial budget, so that a lookup whose server's path went
	// silent goes on over another server while the request still waits.
	// Nonpositive leaves the connect and the handshakes to their own bounds.
	ResolverDialTimeout time.Duration
	// Over an exit on a slow link a connection that stands may take at least
	// this multiple of its connect (connect
	// TunSettings.DohDialTlsConnectMultiple). Nonpositive leaves
	// ResolverDialTimeout as it is.
	ResolverDialConnectMultiple float64
	// Chooses the edge each of the device's windows dials (see
	// ProxyDeviceManagerSettings). Nil resolves the platform host.
	PlatformPlacement  connect.PlatformPlacement
	windowIdentityGate *windowIdentityRestoreGate
	// the owning manager's hosted sessions; nil mints one for every device
	hostedSessions *hostedSessionCache
	// the owning manager's registration bound; nil is unbounded
	mintAdmission *localclient.MintAdmission
	// the owning manager's speed test runs; nil bounds none
	speedRuns *speedRuns
	// the owning manager's contract creation bound; nil is unbounded
	contractAdmission *localclient.ContractAdmission
	// the owning manager's contract origin notifications; nil builds one per
	// device, which its authority closes
	contractOriginNotifications *model.ContractOriginNotifications
	// the owning manager's shared scheduler-pause detector; nil runs one per
	// multi client
	schedulerPauseDetector *connect.SchedulerPauseDetector
	// the owning manager's window client counters; nil counts nothing
	windowClientStats *connect.WindowClientStats
	// the owning manager's comparison of how devices start
	// (cold_start_trial.go); nil draws nothing
	coldStartTrial *coldStartTrial
	// the owning manager's ban of the network that holds a client
	// (proxy_device_ban.go), called with the device's client when it sends to
	// SMTP's port 25; nil bans nothing
	hostedSmtpAttempt func(clientId server.Id)
	// Turns off the device's strict window handover, which hosted devices
	// otherwise turn on (sdk DeviceLocalSettings.StrictWindowHandover): its
	// windows at their hard max build candidates the hard max refuses, and
	// their warned clients keep their slots.
	DisableStrictWindowHandover bool
}

// The owner's bounds and notifications the device's local authority shares.
func (self *ProxyDeviceSettings) authoritySettings() *localclient.AuthoritySettings {
	return &localclient.AuthoritySettings{
		MintAdmission:               self.mintAdmission,
		ContractAdmission:           self.contractAdmission,
		ContractOriginNotifications: self.contractOriginNotifications,
	}
}

// Packet routing can overlap owner-driven teardown. The NAT identity is immutable;
// peer attachments use stateLock, and concurrent Close calls share one completion.
type ProxyDevice struct {
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	closeErr  error
	flowTrace atomic.Pointer[flowtrace.Recorder]

	clientId          server.Id
	instanceId        server.Id
	proxyDeviceConfig *model.ProxyDeviceConfig

	deviceLocal  *sdk.DeviceLocal
	localControl *localclient.Authority
	// the window identity persistence, whose ttl Close restarts
	// (windowIdentityStore.deviceClosed); nil when persistence is off
	windowIdentityStore *windowIdentityStore
	// applies the hosted evaluation pool multiple to each window; nil when
	// the device keeps the connect default
	hostedEvaluationPoolSub sdk.Sub
	// deviceState is the lifecycle/readiness surface used by selection and
	// readiness. Production points it at deviceLocal; tests replace it with an
	// exact transition source.
	deviceState proxyDeviceStateSource
	tun         *connect.Tun
	settings    *ProxyDeviceSettings
	// Whether the device's hosted credential carries no pro claim, read once
	// at construction (NewProxyDevice): a free device holds for
	// FreeProxyDeviceIdleTimeout and sizes its windows for the free plan.
	// False for a device built without a credential, which holds as a Pro
	// one.
	freePlan bool
	// The network that pays for the device's traffic, from its hosted
	// credential, read once at construction; nil for a device built without
	// one.
	networkId *server.Id

	// rpcListener serves device-rpc websockets relayed from the resident to
	// this hosted device (see PushDeviceRpc). deviceGeneration identifies this
	// device instance so a DeviceRemote detects recreation across reconnects.
	rpcListener      *sdk.HostedDeviceRpcListener
	deviceGeneration server.Id

	// liveness/activity are tracked with atomics, not stateLock, so the wg
	// per-packet hot path (activateClient -> Active/UpdateActivity) takes no
	// per-device lock and — crucially — is never serialized under the wg proxy's
	// single global state lock.
	lastActivityNanos atomic.Int64
	// Set when a removal of the device's client cancels it, so that the other
	// reports of the removal do not.
	clientRemoved atomic.Bool
	// Set by the device's first user traffic and never cleared. Until then the
	// idle close waits only ProxyDeviceUnusedIdleTimeout.
	carriedTraffic atomic.Bool
	// Runs once, on the device's first user traffic. The manager sets it
	// before it publishes the device; nil for none.
	firstTraffic func()
	// stateLock guards only the receive-attachment fields below (swapped rarely),
	// not the activity/liveness state above.
	stateLock      sync.Mutex
	receiveMonitor *connect.Monitor
	receiveNotify  chan struct{}
	receive        chan []byte
	receiveAddr    netip.Addr

	// The device's tunnel nat shows the providers of its window an entry of
	// connect's reserved list where the hosted tun's address and a WireGuard
	// peer's address would be (proxy_device_tunnel_nat.go).
	// tunTunnelNatUnmap releases the tun's mapping, made at construction
	// before the tun's first packet. Set once; nil for none.
	tunTunnelNatUnmap func()
	// peerTunnelNatUnmaps releases the mapping of each address a WireGuard
	// peer attached at, made before the peer's first packet and held until
	// Close. Guarded by stateLock.
	peerTunnelNatUnmaps map[netip.Addr]func()

	// Nil in production. Ownership tests replace the final asynchronous sends
	// while retaining the same borrowed-to-owned copy boundary.
	sendOwnedPacketForTest  func([]byte) bool
	sendOwnedPacketsForTest func([][]byte) int
	// Stops a forced-full receive delivery immediately before its blocking
	// handoff, allowing a deterministic backpressure regression test.
	receiveBackpressureForTest func()
	// Replaces the device-worker join with a deterministic lifecycle barrier.
	closeDeviceLocalForTest func()
	// Replaces the packet loop of Run for a device with no DeviceLocal or
	// Tun; Run returns when it does.
	runForTest func()
	// Replaces the dial through the private Tun for a device with no Tun.
	dialForTest func(ctx context.Context, network string, addr string) (net.Conn, error)
	// Replaces DeviceLocal.MapTunnelNatAddresses for a peer's mapping.
	mapTunnelNatAddressesForTest func(localAddresses []netip.Addr) (unmap func(), err error)

	// The throughput share of a unique-exit proxy (proxy_unique_exit.go); nil
	// for every other device. Set once at construction.
	uniqueExitShare *uniqueExitShare
	// The fail-closed gate of a strict unique-exit proxy (proxy_unique_exit.go);
	// nil for every other device. Set once at construction.
	uniqueExitGate *uniqueExitGate

	// The location of a proxy that keeps the one it was created with
	// (proxy_device_fixed_location.go); nil for every other device. Set once
	// at construction.
	fixedLocation *fixedProxyLocation

	// How the manager opened the device, and its setup-time observations
	// (setup_metrics.go).
	setup proxyDeviceSetup
	// Whether the window holds an exit, and since when it has not, from the
	// manager's install to Close (proxy_device_unroutable.go).
	route proxyDeviceRouteWatch
}

func NewProxyDeviceWithDefaults(
	ctx context.Context,
	proxyDeviceConfig *model.ProxyDeviceConfig,
	networkSpace *sdk.NetworkSpace,
) (*ProxyDevice, error) {
	return NewProxyDevice(
		ctx,
		proxyDeviceConfig,
		networkSpace,
		DefaultProxyDeviceSettings(),
	)
}

func NewProxyDevice(
	ctx context.Context,
	proxyDeviceConfig *model.ProxyDeviceConfig,
	networkSpace *sdk.NetworkSpace,
	settings *ProxyDeviceSettings,
) (*ProxyDevice, error) {
	// this jwt is used to access the services in the network space: the
	// proxy's previous device's while it is reusable, else a new one
	// (hosted_session_reuse.go)
	signedByJwt, localControl, err := settings.hostedSessions.openAuthority(
		ctx,
		proxyDeviceConfig.ClientId,
		networkSpace.GetApiUrl,
		settings.authoritySettings(),
	)
	if err != nil {
		return nil, err
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	transferredControl := false
	defer func() {
		if !transferredControl {
			localControl.Close()
		}
	}()

	// the plan, read once from the hosted credential's pro claim: a free
	// device holds for its shorter hold and builds its smaller windows
	freePlan := !localControl.Pro()
	networkId := localControl.NetworkId()
	deviceLocalSettings := newProxyDeviceLocalSettings(ctx, proxyDeviceConfig, settings, freePlan)
	fixedLocation := newFixedProxyLocation(proxyDeviceConfig)
	fixedLocation.applyTo(deviceLocalSettings)
	// a refused packet to SMTP's port 25 warns the proxy's network, and bans
	// it on a repeat, with nothing of the packet (proxy_device_ban.go)
	if attempt := settings.hostedSmtpAttempt; attempt != nil {
		clientId := proxyDeviceConfig.ClientId
		deviceLocalSettings.HostedSmtpAttempt = func() {
			attempt(clientId)
		}
	}
	deviceLocalSettings.ClientCredentials = localControl
	deviceLocalSettings.ProviderDiscovery = localControl
	deviceLocalSettings.LocalApi = localControl
	var activityDevice atomic.Pointer[ProxyDevice]
	setProxyDeviceWindowActivity(deviceLocalSettings, &activityDevice)
	// one way to start for the device's life, before its first window can form
	startArm, startRecord := settings.coldStartTrial.open(proxyDeviceConfig, networkId)
	startArm.apply(deviceLocalSettings)
	deviceLocalSettings.ClientControl = startRecord.countContracts(localControl)
	// until the device can route, its window clients may take the manager's
	// reserved registrations (proxy_device_route_priority.go)
	localControl.SetRoutable(proxyDeviceRoutable(&activityDevice))
	// a residential-locked proxy (model/proxy_exit_class_model.go): every
	// discovery the device makes requires the class, set before the device
	// exists, so its first window already draws under the lock
	localControl.SetExitClass(proxyDeviceConfig.ExitClass)
	// a proxy created to stay in its location: every discovery the device
	// makes answers that location only, from its first window on
	if initialDeviceState := proxyDeviceConfig.InitialDeviceState; initialDeviceState != nil {
		localControl.SetStrictLocation(initialDeviceState.StrictLocation)
	}
	deviceLocal, err := sdk.NewPlatformDeviceLocal(
		nil,
		networkSpace,
		signedByJwt,
		settings.ProxyDeviceDescription,
		settings.ProxyDeviceSpec,
		server.RequireVersion(),
		sdk.RequireIdFromBytes(proxyDeviceConfig.InstanceId.Bytes()),
		deviceLocalSettings,
	)
	if err != nil {
		cancel()
		return nil, err
	}
	deviceLocal.SetClientSecurityPolicyGenerator(settings.ClientSecurityPolicyGenerator)
	// the proxy egresses DNS and HTTP unchanged (pass-through); disable the upgrade mux
	// so each of the many proxy devices avoids the per-device tun/stack it would create
	deviceLocal.SetUpgradeMuxSettings(nil)
	// before the first window can be built, so every window gets the hosted
	// evaluation pool multiple
	var hostedEvaluationPoolSub sdk.Sub
	if 0 < settings.HostedEvaluationPoolMultiple {
		hostedEvaluationPoolSub = deviceLocal.AddConnectChangeListener(&hostedEvaluationPoolListener{
			device:   deviceLocal,
			multiple: settings.HostedEvaluationPoolMultiple,
		})
		applyHostedEvaluationPoolMultiple(deviceLocal, settings.HostedEvaluationPoolMultiple)
	}

	var dnsResolverSettings *connect.DnsResolverSettings
	if initialDeviceState := proxyDeviceConfig.InitialDeviceState; initialDeviceState != nil {
		// as stored, before the plan bounds it
		model.CountProxyP2pOnlyMinimumOpened(initialDeviceState)
		performanceProfile := initialDeviceState.PerformanceProfile
		if freePlan {
			// a fixed window carries every flow alone, so it holds at most
			// the free device's whole window
			performanceProfile = model.FreeProxyPerformanceProfile(
				performanceProfile,
				max(0, settings.FreeQualityWindowSize)+max(0, settings.FreeSpeedWindowSize),
			)
		}
		deviceLocal.SetPerformanceProfile(performanceProfile)
		deviceLocal.SetConnectLocation(initialDeviceState.Location)
		dnsResolverSettings = proxyDeviceDnsResolverSettings(initialDeviceState)
	}

	// The manager creates one ProxyDevice per client and closes it on disconnect.
	// Each Tun owns a private gVisor stack that Close() destroys, so a disconnecting
	// client fully reclaims its connections' endpoints. TCP buffers come from these
	// settings (auto-tuned up to 4MiB per direction per connection).
	tunSettings := proxyDeviceTunSettings(settings)

	// gVisor buffer sizes are LIMITS on what may be queued, not preallocations, so
	// they cost nothing while a connection is idle and everything while it is
	// backlogged. There is one stack PER CLIENT here and one endpoint per
	// connection/flow, so a buffer is multiplied by clients x endpoints.
	//
	// TCP keeps the full default (4MiB max per direction, 1MiB default; connect
	// cd87ea5 raised the max from 1MiB on 2026-08-04). tcp throughput is bounded
	// by window/RTT, so capping the window directly caps a single connection's
	// speed: at 128kib it would be ~10 Mbps on a 100ms path, ~21 Mbps on 50ms. That
	// is a user-visible performance cost, and it is not worth the memory. A
	// backlogged tcp endpoint costs ~184 KiB (measured, connect's
	// TestTunEndpointCapacityTcp).
	//
	// UDP does NOT have that trade-off, so it does not keep the default. The socks
	// associate relay caps datagrams at 2kib and drains every flow with a dedicated
	// reader, so it cannot use a deep queue at all: the 1MiB default is ~500
	// datagrams of headroom a prompt reader never fills. Measured cost of a
	// BACKLOGGED flow (connect's TestTunEndpointCapacityUdpSmallBuffers):
	//
	//	1MiB   -> 576 KiB/flow        128KiB -> 277 KiB/flow
	//	64KiB  -> 142 KiB/flow         32KiB ->  76 KiB/flow
	//
	// 128kib is still ~90 MTU-sized datagrams of burst headroom.
	tun, err := connect.CreateTunWithResolver(
		cancelCtx,
		tunSettings,
		dnsResolverSettings,
	)
	if err != nil {
		// release in the same order as `Close`
		cancel()
		_ = deviceLocal.CloseAndWait(context.Background())
		return nil, err
	}
	// before Run reads the tun's first packet (proxy_device_tunnel_nat.go)
	tunTunnelNatUnmap, err := deviceLocal.MapTunnelNatAddresses(tun.LocalAddresses())
	if err != nil {
		// release in the same order as `Close`
		cancel()
		_ = deviceLocal.CloseAndWait(context.Background())
		_ = tun.Close()
		return nil, err
	}

	// the hosted rpc listener lets a DeviceRemote (e.g. a browser over the
	// platform websocket) control this device. It is fed by the resident
	// bridge via PushDeviceRpc; the device generation identifies this instance
	// so the remote can detect a recreate.
	deviceGeneration := server.NewId()
	rpcListener := sdk.NewHostedDeviceRpcListener(cancelCtx)
	deviceLocal.StartHostedRpc(rpcListener, deviceGeneration.String())

	// nil when the device persists no window identities
	identityStore, _ := deviceLocalSettings.MultiClientIdentityStore.(*windowIdentityStore)
	proxyDevice := &ProxyDevice{
		ctx:                     cancelCtx,
		cancel:                  cancel,
		clientId:                proxyDeviceConfig.ClientId,
		instanceId:              proxyDeviceConfig.InstanceId,
		proxyDeviceConfig:       proxyDeviceConfig,
		deviceLocal:             deviceLocal,
		localControl:            localControl,
		windowIdentityStore:     identityStore,
		hostedEvaluationPoolSub: hostedEvaluationPoolSub,
		deviceState:             deviceLocal,
		tun:                     tun,
		settings:                settings,
		freePlan:                freePlan,
		networkId:               &networkId,
		receiveMonitor:          connect.NewMonitor(),
		rpcListener:             rpcListener,
		deviceGeneration:        deviceGeneration,
		tunTunnelNatUnmap:       tunTunnelNatUnmap,
		fixedLocation:           fixedLocation,
	}
	proxyDevice.setup.trial = startRecord
	proxyDevice.lastActivityNanos.Store(time.Now().UnixNano())
	activityDevice.Store(proxyDevice)
	if proxyDeviceConfig.UniqueExit {
		// the device was created pinned (its initial location); the loop
		// follows the assignment from there
		var initialProviderClientId *server.Id
		if initialDeviceState := proxyDeviceConfig.InitialDeviceState; initialDeviceState != nil &&
			initialDeviceState.Location != nil &&
			initialDeviceState.Location.ConnectLocationId != nil &&
			initialDeviceState.Location.ConnectLocationId.ClientId != nil {
			providerClientId := server.RequireIdFromBytes(initialDeviceState.Location.ConnectLocationId.ClientId.Bytes())
			initialProviderClientId = &providerClientId
		}
		proxyDevice.startUniqueExit(networkSpace.GetApiUrl(), initialProviderClientId, proxyDeviceConfig.UniqueExitStrict)
	}

	// the manager logs each construction's one line, with its caller
	// (proxy_device_build_log.go)
	transferredControl = true
	return proxyDevice, nil
}

// Caps the inner mtu at the shared packet default, preserving lower requests.
// The data-center path explicitly disables ipv6 independently of that size.
func proxyDeviceTunSettings(settings *ProxyDeviceSettings) *connect.TunSettings {
	tunSettings := connect.DefaultTunSettingsWithBufferSize(settings.SequenceBufferSize)
	tunSettings.Mtu = settings.Mtu
	server.CapServerTunIPv4(tunSettings)
	tunSettings.UdpReceiveBufferByteCount = 128 * 1024
	tunSettings.UdpSendBufferByteCount = 128 * 1024
	tunSettings.DohNamedTlsTimeout = settings.ResolverNamedTlsTimeout
	tunSettings.DohNamedTlsConnectMultiple = settings.ResolverNamedTlsConnectMultiple
	tunSettings.DohDialTlsTimeout = settings.ResolverDialTimeout
	tunSettings.DohDialTlsConnectMultiple = settings.ResolverDialConnectMultiple
	return tunSettings
}

// errHostedLocalRoute is the error of every dial of a hosted device's local
// route.
var errHostedLocalRoute = errors.New("a hosted device has no local route")

// The dial settings of a hosted device's local route, the sockets its multi
// client would open from this host for what it routes locally: every dial is
// refused, so none of a device's own traffic leaves from the proxy host.
func hostedLocalDialContextSettings() *connect.DialContextSettings {
	return &connect.DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return nil, errHostedLocalRoute
		},
	}
}

// newProxyDeviceLocalSettings builds the immutable hosted-device policy used
// by every server/proxy device. The shared low profile is explicit even on
// Linux; it does not change the host's Go limit or process-global pools.
// HostedIncompatible pins H1 and blocks Auto, H3, DNS, direct, local-route,
// and provider reconfiguration. A free device (freePlan) sizes its quality
// and speed windows for the free plan; every other policy is the same.
func newProxyDeviceLocalSettings(
	ctx context.Context,
	proxyDeviceConfig *model.ProxyDeviceConfig,
	proxyDeviceSettings *ProxyDeviceSettings,
	freePlan bool,
) *sdk.DeviceLocalSettings {
	deviceLocalSettings := sdk.DefaultLowMemoryDeviceLocalSettings()
	// embedded devices must be silent: this host runs thousands of clients
	deviceLocalSettings.DisableLogging = true
	// The SDK derives every DeviceLocal-owned memory area from this one target,
	// including the private platform carrier budget. Hosted devices cannot
	// provide, so their provider share folds into their client transfer share.
	if proxyDeviceSettings.MemoryTargetByteCount <= 0 {
		panic("proxy DeviceLocal memory target must be positive")
	}
	deviceLocalSettings.MemoryTargetByteCount =
		proxyDeviceSettings.MemoryTargetByteCount
	// persist the window client identities so a recreated device (deploy
	// restart) reuses them against the same providers, keeping established
	// inner flows resumable (PROXYDRAIN1.md §3.5)
	if !proxyDeviceSettings.DisableWindowIdentityPersistence {
		deviceLocalSettings.MultiClientIdentityStore = newWindowIdentityStore(
			ctx,
			proxyDeviceConfig,
			proxyDeviceSettings.windowIdentityGate,
		)
	}
	// hosted devices must never route traffic locally or provide: local egress
	// would leave the proxy host's real interface (datacenter LAN, loopback,
	// metadata endpoint). This hard-guards route-local/provide setters on the
	// device and, together with the connectBlockActionOverrides strip, makes a
	// local route override impossible — defense in depth alongside the rpc-layer
	// DisableHostedIncompatible guard installed by StartHostedRpc.
	// It also hard-limits direct mode off (`MultiClientSettings.OverrideAllowDirect` = false):
	// a direct connection would leak that the client is hosted, and where it is
	// hosted, via the host addresses in the direct connection setup.
	deviceLocalSettings.HostedIncompatible = true
	// a hosted device's local route dials nothing. HostedIncompatible already
	// gives its multi client no local route (connect NeverRouteLocally); the
	// refusing dialer keeps any socket of a device's own traffic off this host
	// as well, whatever would route it there
	deviceLocalSettings.LocalDialContextSettings = hostedLocalDialContextSettings()
	// the windows dial the edge the platform's load model chooses
	deviceLocalSettings.PlatformPlacement = proxyDeviceSettings.PlatformPlacement
	// a hosted device's window transports run from this data center to the
	// edge and never cross the user's link, so their delay would describe the
	// wrong network: offer no delay header and measure nothing
	// (connect/DELAY.md §10.4)
	deviceLocalSettings.EnableTransportDelay = false
	// a suspend or a starved scheduler is a fact about this host, judged once
	// for all of its devices
	deviceLocalSettings.SchedulerPauseDetector = proxyDeviceSettings.schedulerPauseDetector
	// every window counts what it does with its window clients into the
	// process's exported counters
	deviceLocalSettings.WindowClientStats = proxyDeviceSettings.windowClientStats
	// hosted windows hand drained slots over (connect StrictWindowHandover,
	// which apps leave off), unless proxy.yml window_strict_handover is false
	deviceLocalSettings.StrictWindowHandover = !proxyDeviceSettings.DisableStrictWindowHandover
	// the process bounds the speed test runs of its devices
	// (proxy_device_speed_limit.go)
	if speedRuns := proxyDeviceSettings.speedRuns; speedRuns != nil {
		deviceLocalSettings.SpeedCheckGate = speedRuns.gate(proxyDeviceConfig.ProxyId)
	}
	// while the payer's balance refuses the device's contracts, a hosted
	// window sends one balance probe per expansion step instead of building
	// window clients the balance refuses, and a granted contract resumes the
	// refill at once (connect OutOfBalanceRefillProbe, which apps leave off;
	// server CPUOPT4.md, Part B #1)
	deviceLocalSettings.OutOfBalanceRefillProbe = true
	// a device no one has used for IdleRefillHold refills nothing until its next
	// user traffic, which refills it at once (connect IdleRefillHold, which apps
	// leave off). NewProxyDevice hands the windows the device's own record of
	// user traffic, since the tun's upkeep goes through the device too.
	deviceLocalSettings.IdleRefillHold = proxyDeviceSettings.IdleRefillHold
	// a hosted window client opens no per-peer session and signs no close
	// report, so nothing reads its identity key, and each key it published would
	// be one stored signed registration per window candidate. A post-quantum
	// performance profile needs the key: connect publishes it anyway.
	deviceLocalSettings.KeepWindowClientKeysLocal = true
	// the normal windows have no ipv6 need, and there is no limited window,
	// whatever connect's default fraction or the developer override says
	// (owner, 2026-11-13: "hosted proxies should use main window as the
	// limited window, so that dualproto and dualstack requirements are not
	// applied on the main window for hosted proxies, and there is no need for
	// a separate limited window"). They take every provider in one pool by
	// rank alone (protocol any), so a tcp flow races the best ranked
	// providers whatever they carry (FP2-PROTOCOL.md D14.2). The window a udp
	// flow asks first (quality in auto) keeps one provider that carries udp
	// from its first fill on (connect udpLeadWindow), so a SOCKS or WireGuard
	// client's first udp flow has an exit (the owner, 2026-12-07: a socks
	// proxy selects devices that support udp by default). Asking for
	// dualproto instead (D14.1) took from tcp flows the tcp-only providers,
	// about four in ten of the candidates rank alone gives hosted windows, and
	// slowed hosted connection setup. Apps and iOS, which share the low-memory
	// profile, keep connect's dualstack and dualproto windows.
	deviceLocalSettings.NormalWindowSelectors = &connect.ProviderSelectors{
		Ip:       connect.ProviderIpCapabilityIpv4,
		Protocol: connect.ProviderProtocolCapabilityAny,
	}
	deviceLocalSettings.DisableLimitedWindow = true
	// a free device's windows hold FreeQualityWindowSize and
	// FreeSpeedWindowSize exits, in the shapes the memory profile gives them:
	// each fixed at its size, the speed window as a fixed window
	if freePlan {
		if windowSize := proxyDeviceSettings.FreeQualityWindowSize; 0 < windowSize {
			deviceLocalSettings.QualityWindowSize = &connect.WindowSizeSettings{
				WindowSizeMin:            windowSize,
				WindowSizeMax:            windowSize,
				WindowSizeHardMax:        windowSize,
				WindowSizeReconnectScale: 1,
			}
		}
		if windowSize := proxyDeviceSettings.FreeSpeedWindowSize; 0 < windowSize {
			deviceLocalSettings.SpeedWindowSize = &connect.WindowSizeSettings{
				WindowSizeMin:            windowSize,
				WindowSizeMax:            windowSize,
				WindowSizeHardMax:        windowSize,
				FixedWindowSize:          windowSize,
				WindowSizeReconnectScale: 1,
			}
		}
	}
	return deviceLocalSettings
}

// The resolver settings a hosted device's tun is built with: the provisioned
// settings with only built-in servers on the host side. The tun queries its
// local DoH and dns servers from the proxy host itself, and a cloud host must
// never query a server a proxy client names, so a local server that is not one
// of connect's defaults is left out. The remote servers are queried through
// the tunnel, from a provider, like any destination of the client's traffic,
// and are kept as provisioned, as are the toggles; a local list left empty
// queries nothing.
func hostedDnsResolverSettings(dnsResolverSettings *connect.DnsResolverSettings) *connect.DnsResolverSettings {
	if dnsResolverSettings == nil {
		return nil
	}
	defaultResolverSettings := connect.DefaultDnsResolverSettings()
	builtInDohUrls := slices.Concat(
		defaultResolverSettings.RemoteDohUrlsIpv4,
		defaultResolverSettings.RemoteDohUrlsIpv6,
		defaultResolverSettings.LocalDohUrlsIpv4,
		defaultResolverSettings.LocalDohUrlsIpv6,
	)
	builtInDnsServers := slices.Concat(
		defaultResolverSettings.RemoteDnsIpv4,
		defaultResolverSettings.RemoteDnsIpv6,
		defaultResolverSettings.LocalDnsIpv4,
		defaultResolverSettings.LocalDnsIpv6,
	)
	builtInOnly := func(resolverServers []string, builtInServers []string) []string {
		keptServers := []string{}
		for _, resolverServer := range resolverServers {
			if slices.Contains(builtInServers, resolverServer) {
				keptServers = append(keptServers, resolverServer)
			}
		}
		return keptServers
	}
	hosted := *dnsResolverSettings
	hosted.LocalDohUrlsIpv4 = builtInOnly(dnsResolverSettings.LocalDohUrlsIpv4, builtInDohUrls)
	hosted.LocalDohUrlsIpv6 = builtInOnly(dnsResolverSettings.LocalDohUrlsIpv6, builtInDohUrls)
	hosted.LocalDnsIpv4 = builtInOnly(dnsResolverSettings.LocalDnsIpv4, builtInDnsServers)
	hosted.LocalDnsIpv6 = builtInOnly(dnsResolverSettings.LocalDnsIpv6, builtInDnsServers)
	return &hosted
}

// PushDeviceRpc serves a device-rpc websocket (relayed from the resident) to
// this hosted device. An attached rpc session keeps the device alive: it is
// user traffic (UpdateActivity), so the device gets the full idle hold, and
// activity is bumped for the session's duration so the idle reaper does not
// reap a device a remote is actively controlling. Blocks until the session
// ends.
func (self *ProxyDevice) PushDeviceRpc(ws sdk.DeviceRpcWs) error {
	if !self.UpdateActivity() {
		return fmt.Errorf("proxy device closed")
	}

	sessionCtx, sessionCancel := context.WithCancel(self.ctx)
	defer sessionCancel()
	// keep the device non-idle while the rpc session is attached: twice in the
	// device's own hold, a free device's included
	go server.HandleError(func() {
		ticker := time.NewTicker(self.usedIdleTimeout() / 2)
		defer ticker.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-ticker.C:
				self.UpdateActivity()
			}
		}
	})

	return self.rpcListener.ServeWs(ws)
}

// directly copy between tun and device
func (self *ProxyDevice) Run() {
	defer self.cancel()

	if self.runForTest != nil {
		self.runForTest()
		return
	}

	receivePacketsCallback := func(
		source connect.TransferPath,
		provideMode protocol.ProvideMode,
		ipPath *connect.IpPath,
		packets [][]byte,
	) {
		if recorder := self.flowTrace.Load(); recorder != nil {
			recorder.Return(source, packets, time.Now())
		}
		self.deliverReturnPackets(packets)
	}
	sub := self.deviceLocal.AddReceivePacketsCallback(receivePacketsCallback)
	defer sub()

	// read in batches to reduce wakeups under load. Egress read here is not
	// activity: the HTTP and SOCKS relay connections count their own bytes
	// (instrumentProxyConnection), and what else the tun sends is the device's
	// own upkeep, such as the DoH keepalive pings, which must not hold an
	// idle device
	packets := make([][]byte, 64)
	for {
		if self.isDone() {
			return
		}
		n, err := self.tun.ReadBatch(packets)
		if err != nil {
			return
		}
		if self.isDone() {
			// ReadBatch handed us every pooled copy; no sender owns them yet.
			for index, packet := range packets[:n] {
				connect.MessagePoolReturn(packet)
				packets[index] = nil
			}
			return
		}
		self.deviceLocal.SendNativePacketsNoCopy(packets[:n])
		// The native batch entry consumes every owner, including refusals.
		clear(packets[:n])
	}
}

// A callback batch is borrowed for this call. Return packets addressed to the
// WireGuard peer are copied into its receive channel; all other packets stay on
// the private gVisor Tun used by HTTP and SOCKS. The old global mode switch
// could only serve one of those paths at a time: any overlapping Tun dial
// silently stole every WireGuard return packet, while late Tun packets were
// handed to WireGuard. Destination demultiplexing keeps all paths live. The
// device's tunnel nat has already restored each return to the address its flow
// left from (proxy_device_tunnel_nat.go), so a return to the peer carries the
// peer's own address.
//
// Only a delivery to the WireGuard peer is activity (deliverWireGuardReturn).
// A return to the tun counts when a relay connection reads it, or not at all
// when it answers the device's own upkeep.
func (self *ProxyDevice) deliverReturnPackets(packets [][]byte) {
	if self.isDone() {
		return
	}
	receive, receiveAddr, receiveNotify := self.receiveWithNotify()
	if receive == nil {
		_, _ = self.tun.WriteBatch(packets)
		return
	}

	// Flush every Tun run before a WireGuard handoff can wait for capacity.
	// This keeps a busy process-wide WireGuard queue from delaying HTTP/SOCKS
	// returns on the same device, without allocating a partition slice.
	tunStart := -1
	flushTun := func(end int) {
		if tunStart < 0 {
			return
		}
		_, _ = self.tun.WriteBatch(packets[tunStart:end])
		tunStart = -1
	}
	for i, packet := range packets {
		if proxyPacketMatchesReceiveAddress(packet, receiveAddr) {
			flushTun(i)
			continue
		}
		if tunStart < 0 {
			tunStart = i
		}
	}
	flushTun(len(packets))

	for _, packet := range packets {
		if !proxyPacketMatchesReceiveAddress(packet, receiveAddr) {
			continue
		}
		if allowed, reason := self.policeUniqueExitPacket("destination_to_client", len(packet)); !allowed {
			observeWireGuardDrop("destination_to_client", reason, len(packet))
			continue
		}
		// an exit's syn-ack announces its own packetizer's mss; the peer must
		// send no segment larger than the tunnel carries (wg_mss_clamp.go)
		clampTcpMss(packet, self.wireGuardMssCap())
		if !self.deliverWireGuardReturn(receive, receiveNotify, packet) {
			return
		}
	}
}

// deliverWireGuardReturn preserves the device-side Tun loss model: provider
// NAT has already consumed upstream TCP bytes and cannot reconstruct a segment
// dropped here. This callback belongs to one DeviceLocal, so waiting on the
// peer receive queue propagates bounded backpressure only into that device;
// cancellation or an attachment change still releases it immediately.
func observeElapsedSeconds(start time.Time, now func() time.Time, observe func(float64)) {
	observe(now().Sub(start).Seconds())
}

func (self *ProxyDevice) deliverWireGuardReturn(receive chan []byte, receiveNotify chan struct{}, packet []byte) bool {
	sharedPacket := connect.MessagePoolShareReadOnly(packet)
	select {
	case <-self.ctx.Done():
		connect.MessagePoolReturn(sharedPacket)
		observeWireGuardDrop("destination_to_client", wireGuardDropDeviceDone, len(packet))
		return false
	case <-receiveNotify:
		connect.MessagePoolReturn(sharedPacket)
		observeWireGuardDrop("destination_to_client", wireGuardDropReturnClosed, len(packet))
		return false
	case receive <- sharedPacket:
		self.UpdateActivity()
		observeWireGuardPacket("destination_to_client", "delivered", len(packet))
		return true
	default:
	}
	backpressureStart := time.Now()
	proxyWireGuardReturnBackpressureCounter.Inc()
	defer func() {
		observeElapsedSeconds(backpressureStart, time.Now, proxyWireGuardReturnBackpressureDuration.Observe)
	}()
	if self.receiveBackpressureForTest != nil {
		self.receiveBackpressureForTest()
	}
	select {
	case <-self.ctx.Done():
		connect.MessagePoolReturn(sharedPacket)
		observeWireGuardDrop("destination_to_client", wireGuardDropDeviceDone, len(packet))
		return false
	case <-receiveNotify:
		connect.MessagePoolReturn(sharedPacket)
		observeWireGuardDrop("destination_to_client", wireGuardDropReturnClosed, len(packet))
		return false
	case receive <- sharedPacket:
		self.UpdateActivity()
		observeWireGuardPacket("destination_to_client", "delivered", len(packet))
		return true
	}
}

func (self *ProxyDevice) Send(packet []byte) bool {
	if !self.UpdateActivity() {
		observeWireGuardDrop("client_to_destination", wireGuardDropDeviceDone, len(packet))
		return false
	}
	if allowed, reason := self.policeUniqueExitPacket("client_to_destination", len(packet)); !allowed {
		observeWireGuardDrop("client_to_destination", reason, len(packet))
		return false
	}
	// the device's tunnel nat sends the packet from the entry the peer's
	// attachment mapped (proxy_device_tunnel_nat.go)
	ownedPacket := connect.MessagePoolCopy(packet)
	// the peer's syn announces its own interface's mss; the exit must return
	// no segment larger than the tunnel carries (wg_mss_clamp.go)
	clampTcpMss(ownedPacket, self.wireGuardMssCap())
	recorder := self.flowTrace.Load()
	var dnsEvent flowtrace.Event
	if recorder != nil {
		dnsEvent = recorder.CaptureDnsEgress(ownedPacket, time.Now())
	}
	sent := false
	if self.sendOwnedPacketForTest != nil {
		sent = self.sendOwnedPacketForTest(ownedPacket)
	} else {
		sent = self.deviceLocal.SendPacketNoCopy(ownedPacket, int32(len(ownedPacket)))
	}
	if recorder != nil {
		recorder.CompleteDnsEgress(dnsEvent, sent)
	}
	if sent {
		observeWireGuardPacket("client_to_destination", "delivered", len(packet))
		return true
	}
	connect.MessagePoolReturn(ownedPacket)
	observeWireGuardDrop("client_to_destination", wireGuardDropNotSent, len(packet))
	return false
}

// Copies one borrowed userwireguard burst into Connect-owned buffers before
// handing it to the asynchronous DeviceLocal group path.
func (self *ProxyDevice) SendBorrowedBatch(packets [][]byte, offset int) int {
	if !self.UpdateActivity() {
		observeWireGuardDrops("client_to_destination", wireGuardDropDeviceDone, packets, offset)
		return 0
	}
	if self.uniqueExitShare != nil {
		// a burst over the unique-exit share is dropped whole, and reported
		// consumed so the caller does not re-offer it into the same empty
		// bucket; whole keeps the returned count a prefix
		byteCount := 0
		for _, packet := range packets {
			byteCount += max(0, len(packet)-offset)
		}
		if allowed, reason := self.policeUniqueExitPackets("client_to_destination", len(packets), byteCount); !allowed {
			observeWireGuardDrops("client_to_destination", reason, packets, offset)
			return len(packets)
		}
	}
	// The owned copies stay 1:1 with the input, because the count returned
	// below is a PREFIX of the caller's packets. The device's tunnel nat sends
	// each from the entry the peer's attachment mapped
	// (proxy_device_tunnel_nat.go).
	ownedPackets := make([][]byte, 0, len(packets))
	mssCap := self.wireGuardMssCap()
	for _, packet := range packets {
		ownedPacket := connect.MessagePoolCopy(packet[offset:])
		clampTcpMss(ownedPacket, mssCap)
		ownedPackets = append(ownedPackets, ownedPacket)
	}
	if len(ownedPackets) == 0 {
		observeWireGuardDrops("client_to_destination", wireGuardDropNotSent, packets, offset)
		return 0
	}
	recorder := self.flowTrace.Load()
	var dnsEvents map[int]flowtrace.Event
	if recorder != nil {
		dnsEvents = recorder.CaptureDnsBatch(ownedPackets, time.Now())
	}
	if self.sendOwnedPacketsForTest != nil {
		sentPacketCount := min(
			max(0, self.sendOwnedPacketsForTest(ownedPackets)),
			len(ownedPackets),
		)
		if recorder != nil {
			recorder.CompleteDnsBatch(dnsEvents, sentPacketCount, len(ownedPackets))
		}
		for _, ownedPacket := range ownedPackets[sentPacketCount:] {
			connect.MessagePoolReturn(ownedPacket)
		}
		observeWireGuardPackets("client_to_destination", "delivered", packets[:sentPacketCount], offset)
		observeWireGuardDrops("client_to_destination", wireGuardDropNotSent, packets[sentPacketCount:], offset)
		return sentPacketCount
	}
	// DeviceLocal's batch contract consumes every pooled packet, including
	// members rejected by the selected route.
	sentPacketCount := min(max(0, self.deviceLocal.SendPacketsNoCopy(ownedPackets)), len(ownedPackets))
	if recorder != nil {
		recorder.CompleteDnsBatch(dnsEvents, sentPacketCount, len(ownedPackets))
	}
	observeWireGuardPackets("client_to_destination", "delivered", packets[:sentPacketCount], offset)
	observeWireGuardDrops("client_to_destination", wireGuardDropNotSent, packets[sentPacketCount:], offset)
	return sentPacketCount
}

func (self *ProxyDevice) SetReceive(receive chan []byte) {
	self.SetReceiveForAddress(netip.Addr{}, receive)
}

// SetReceiveForAddress routes return packets for one WireGuard client address
// to receive without disabling the Tun return path. An invalid address retains
// SetReceive's legacy all-packets behavior for non-address-aware callers. A
// valid address is mapped through the device's tunnel nat before this returns,
// and so before the peer's sender sends from it (proxy_device_tunnel_nat.go).
func (self *ProxyDevice) SetReceiveForAddress(receiveAddr netip.Addr, receive chan []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if receive == nil {
		receiveAddr = netip.Addr{}
	}
	if self.receive == receive && self.receiveAddr == receiveAddr {
		// already attached; avoid monitor churn / waking the receive callback
		return
	}
	if receiveAddr.IsValid() {
		self.mapPeerTunnelNatAddressWithLock(receiveAddr)
	}
	self.receiveMonitor.NotifyAll()
	self.receive = receive
	self.receiveAddr = receiveAddr
	self.receiveNotify = self.receiveMonitor.NotifyChannel()
}

// receiveWithNotify returns the attachment and the address return packets are
// matched on: the peer's own, to which the device's tunnel nat restores them.
func (self *ProxyDevice) receiveWithNotify() (chan []byte, netip.Addr, chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.receive, self.receiveAddr, self.receiveNotify
}

// proxyPacketMatchesReceiveAddress is allocation-free because it runs once per
// returned packet. IPv4 and IPv6 destination offsets are fixed in their base
// headers; extension headers do not change the IPv6 destination position.
func proxyPacketMatchesReceiveAddress(packet []byte, receiveAddr netip.Addr) bool {
	if !receiveAddr.IsValid() {
		// Backward-compatible SetReceive means the external consumer owns all
		// packets. Production WireGuard always supplies its assigned address.
		return true
	}
	if len(packet) == 0 {
		return false
	}
	var destination []byte
	switch packet[0] >> 4 {
	case 4:
		if len(packet) < 20 {
			return false
		}
		destination = packet[16:20]
	case 6:
		if len(packet) < 40 {
			return false
		}
		destination = packet[24:40]
	default:
		return false
	}
	addr, ok := netip.AddrFromSlice(destination)
	return ok && addr == receiveAddr
}

func (self *ProxyDevice) Tun() *connect.Tun {
	return self.tun
}

// DialContext dials through the device's private Tun. WireGuard return packets
// are independently selected by destination address in Run, so starting a Tun
// connection must not detach or interrupt an active WireGuard peer.
func (self *ProxyDevice) DialContext(ctx context.Context, network string, addr string) (net.Conn, error) {
	// a strict unique-exit proxy whose exit is not confirmed opens nothing:
	// the request fails rather than leave through another address
	if self.uniqueExitGate.isClosed() {
		return nil, errUniqueExitGateClosed
	}
	conn, err := self.dialTun(ctx, network, addr)
	if err != nil || self.uniqueExitShare == nil {
		return conn, err
	}
	// a unique-exit proxy's connections are paced to its throughput share, and
	// a strict one's end when its gate closes
	return &uniqueExitShareConn{Conn: conn, ctx: self.ctx, share: self.uniqueExitShare, gate: self.uniqueExitGate}, nil
}

func (self *ProxyDevice) dialTun(ctx context.Context, network string, addr string) (net.Conn, error) {
	if self.dialForTest != nil {
		return self.dialForTest(ctx, network, addr)
	}
	return self.tun.DialContext(ctx, network, addr)
}

func (self *ProxyDevice) WaitForReady(ctx context.Context, timeout time.Duration) bool {
	deviceState := self.proxyDeviceState()
	if deviceState == nil {
		return false
	}
	if timeout == 0 {
		windowStatus := deviceState.GetWindowStatus()
		return windowStatus != nil && windowStatus.MinSatisfied
	}

	var timeoutChannel <-chan time.Time
	var timer *time.Timer
	if 0 < timeout {
		timer = time.NewTimer(timeout)
		defer timer.Stop()
		timeoutChannel = timer.C
	}
	return waitForProxyDeviceReady(
		ctx,
		self.ctx,
		deviceState,
		timeoutChannel,
	)
}

// WaitForRoute waits until the device's window can carry a new flow: it is
// ready, or holds at least one provider below its minimum. A window still
// forming holds none, and a dial into it only parks a stack connection behind
// retransmitted SYNs. Unlike WaitForReady, it does not hold a dial back from
// a degraded window that still routes. The timeout is WaitForReady's.
func (self *ProxyDevice) WaitForRoute(ctx context.Context, timeout time.Duration) bool {
	deviceState := self.proxyDeviceState()
	if deviceState == nil {
		return false
	}
	// the common case takes no listener
	if windowRoutable(deviceState.GetWindowStatus()) {
		return true
	}
	if timeout == 0 {
		return false
	}

	var timeoutChannel <-chan time.Time
	if 0 < timeout {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutChannel = timer.C
	}
	return waitForProxyDeviceWindow(
		ctx,
		self.ctx,
		deviceState,
		timeoutChannel,
		windowRoutable,
	)
}

// proxyDeviceWindowStatusSource is the narrow DeviceLocal readiness surface.
// Keeping the wait independent of the concrete device makes every ordering
// edge deterministic to test without a live provider window.
type proxyDeviceWindowStatusSource interface {
	GetWindowStatus() *sdk.WindowStatus
	AddWindowStatusChangeListener(sdk.WindowStatusChangeListener) sdk.Sub
}

// proxyDeviceStateSource distinguishes lifecycle death from a temporarily
// unsatisfied provider window. Only lifecycle death makes a device unusable;
// window readiness is observed by WaitForReady while its refill keeps running.
type proxyDeviceStateSource interface {
	proxyDeviceWindowStatusSource
	GetDone() bool
}

func (self *ProxyDevice) proxyDeviceState() proxyDeviceStateSource {
	if self.deviceState != nil {
		return self.deviceState
	}
	if self.deviceLocal == nil {
		return nil
	}
	return self.deviceLocal
}

// waitForProxyDeviceReady subscribes before reading readiness so a transition
// between those operations is retained by the buffered callback edge. A nil
// timeout channel waits indefinitely; only readiness returns true.
func waitForProxyDeviceReady(
	callerCtx context.Context,
	deviceCtx context.Context,
	windowStatusSource proxyDeviceWindowStatusSource,
	timeoutChannel <-chan time.Time,
) bool {
	return waitForProxyDeviceWindow(
		callerCtx,
		deviceCtx,
		windowStatusSource,
		timeoutChannel,
		windowReady,
	)
}

// The window holds its minimum.
func windowReady(windowStatus *sdk.WindowStatus) bool {
	return windowStatus != nil && windowStatus.MinSatisfied
}

// The window can carry a new flow: below its minimum it still routes through
// the providers it holds.
func windowRoutable(windowStatus *sdk.WindowStatus) bool {
	return windowStatus != nil && (windowStatus.MinSatisfied || 0 < windowStatus.ProviderStateAdded)
}

// waitForProxyDeviceWindow is waitForProxyDeviceReady for any window state:
// only a status that satisfies want returns true.
func waitForProxyDeviceWindow(
	callerCtx context.Context,
	deviceCtx context.Context,
	windowStatusSource proxyDeviceWindowStatusSource,
	timeoutChannel <-chan time.Time,
	want func(*sdk.WindowStatus) bool,
) bool {
	ready := make(chan struct{}, 1)
	sub := windowStatusSource.AddWindowStatusChangeListener(&windowStatusChangeListener{
		callback: func(windowStatus *sdk.WindowStatus) {
			if want(windowStatus) {
				select {
				case ready <- struct{}{}:
				default:
				}
			}
		},
	})
	defer sub.Close()

	if want(windowStatusSource.GetWindowStatus()) {
		return true
	}

	select {
	case <-ready:
		return true
	case <-deviceCtx.Done():
		return false
	case <-callerCtx.Done():
		return false
	case <-timeoutChannel:
		return false
	}
}

// conforms to `sdk.WindowStatusChangeListener`
type windowStatusChangeListener struct {
	callback func(*sdk.WindowStatus)
}

func (self *windowStatusChangeListener) WindowStatusChanged(windowStatus *sdk.WindowStatus) {
	self.callback(windowStatus)
}

// Active reports whether both owning lifecycles remain live. Window readiness
// is deliberately not a liveness gate: quality/rotation/provider loss can make
// MinSatisfied false temporarily, and the multi-window must keep refilling
// forever under the same hosted device. Recreating it on the next request
// cancels that retry machinery and creates the production recreation loop.
func (self *ProxyDevice) Active() bool {
	if self.ctx == nil {
		return false
	}
	select {
	case <-self.ctx.Done():
		return false
	default:
	}
	deviceState := self.proxyDeviceState()
	return deviceState != nil && !deviceState.GetDone()
}

// UpdateActivity records user traffic, holding the device against the idle
// reaper for its hold (usedIdleTimeout) from now on. The device's first
// traffic, and the first traffic after a gap of proxyDeviceActivityWakeGap,
// also wake any window that waits for a user (connect NoteUserActivity), so a
// window the cold hold kept at one exit, or whose refill the idle hold kept,
// expands at once. False once the device is done.
func (self *ProxyDevice) UpdateActivity() bool {
	return self.recordActivity(true)
}

// Records an open of the live device. It is activity, as user traffic is: it
// holds the device and wakes its windows for the dial that follows. It is not
// traffic, so a device opened again and again that carries nothing keeps the
// shorter ProxyDeviceUnusedIdleTimeout. False once the device is done.
func (self *ProxyDevice) noteOpen() bool {
	return self.recordActivity(false)
}

// Records activity now, and marks the device as having carried user traffic
// when it is traffic. The mark is read before it is written, so the packet
// path writes it once per device rather than once per packet, and the one
// write runs firstTraffic.
func (self *ProxyDevice) recordActivity(userTraffic bool) bool {
	select {
	case <-self.ctx.Done():
		return false
	default:
		firstTraffic := false
		if userTraffic && !self.carriedTraffic.Load() && self.carriedTraffic.CompareAndSwap(false, true) {
			firstTraffic = true
			if self.firstTraffic != nil {
				self.firstTraffic()
			}
		}
		nowNanos := time.Now().UnixNano()
		previousNanos := self.lastActivityNanos.Swap(nowNanos)
		if proxyDeviceActivityWakesWindows(previousNanos, nowNanos, firstTraffic) && self.deviceLocal != nil {
			self.deviceLocal.NoteUserActivity()
		}
		return true
	}
}

// Whether activity at `nowNanos`, after the previous at `previousNanos`, may
// end a window's wait: it is the device's first user traffic, which the cold
// hold waits for however soon it follows the open that built the device, or it
// ends a gap long enough that a window may be waiting for it.
func proxyDeviceActivityWakesWindows(previousNanos int64, nowNanos int64, firstTraffic bool) bool {
	return firstTraffic || int64(proxyDeviceActivityWakeGap) <= nowNanos-previousNanos
}

// Whether the device had activity, user traffic or an open, at or after `since`.
func (self *ProxyDevice) userActivitySince(since time.Time) bool {
	return since.UnixNano() <= self.lastActivityNanos.Load()
}

// The windows' read of the device's record of user traffic: whether the
// device in `activityDevice` moved user traffic at or after `since`. Before
// the device is stored, while it is being created, it reads as active, so no
// window holds its refill for a device still forming.
func proxyDeviceUserActivitySince(activityDevice *atomic.Pointer[ProxyDevice]) func(since time.Time) bool {
	return func(since time.Time) bool {
		device := activityDevice.Load()
		return device == nil || device.userActivitySince(since)
	}
}

// Points the windows of the device in `activityDevice` at its own records:
//   - of user activity, which the tun's upkeep (the DoH keepalive pings it
//     sends through the device) never refreshes; until the device exists they
//     read as active;
//   - of whether it has carried user traffic, which its opens do not set:
//     until it has, its windows hold one exit between them (connect's cold
//     hold), so a device opened and never used builds one window client and
//     its contracts instead of every exit of its windows (server
//     docs/DB-GROWTH-1217.md, L1). Its first traffic expands them at once
//     (recordActivity).
func setProxyDeviceWindowActivity(deviceLocalSettings *sdk.DeviceLocalSettings, activityDevice *atomic.Pointer[ProxyDevice]) {
	deviceLocalSettings.UserActivitySince = proxyDeviceUserActivitySince(activityDevice)
	deviceLocalSettings.UserTrafficCarried = proxyDeviceUserTrafficCarried(activityDevice)
}

// The windows' read of whether the device in `activityDevice` has carried
// user traffic since it opened, for the cold hold. Opens are not traffic.
// Before the device is stored, while it is being created, it has carried
// none, so its windows form cold.
func proxyDeviceUserTrafficCarried(activityDevice *atomic.Pointer[ProxyDevice]) func() bool {
	return func() bool {
		device := activityDevice.Load()
		return device != nil && device.carriedTraffic.Load()
	}
}

func (self *ProxyDevice) isDone() bool {
	select {
	case <-self.ctx.Done():
		return true
	default:
		return false
	}
}

// Idle closes by whether the device had carried user traffic: "used" after
// ProxyDeviceIdleTimeout, "unused" after ProxyDeviceUnusedIdleTimeout. Both
// series exist from the start, so a fleet with no unused close shows a zero.
var proxyDeviceIdleClosesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "devices_closed_idle_total",
		Help:      "Proxy devices closed for idleness, by whether they had carried user traffic since they opened (used, held the full idle hold past their last activity) or not (unused, held the shorter unused hold)",
	},
	[]string{"use"},
)

var proxyDeviceIdleClosesUsedCounter = proxyDeviceIdleClosesCounter.WithLabelValues("used")
var proxyDeviceIdleClosesUnusedCounter = proxyDeviceIdleClosesCounter.WithLabelValues("unused")

func init() {
	prometheus.MustRegister(proxyDeviceIdleClosesCounter)
}

// The hold past its last activity of the device once it has carried user
// traffic: ProxyDeviceIdleTimeout, or FreeProxyDeviceIdleTimeout for a free
// device when that is shorter.
func (self *ProxyDevice) usedIdleTimeout() time.Duration {
	idleTimeout := self.settings.ProxyDeviceIdleTimeout
	if self.freePlan && 0 < self.settings.FreeProxyDeviceIdleTimeout {
		idleTimeout = min(idleTimeout, self.settings.FreeProxyDeviceIdleTimeout)
	}
	return idleTimeout
}

// Cancels the device once it has been idle for its hold: usedIdleTimeout past
// its last activity, or ProxyDeviceUnusedIdleTimeout when that is shorter and
// the device has carried no user traffic since it opened. True when the
// device is done, by this call or before it.
func (self *ProxyDevice) CancelIfIdle() bool {
	done, _ := self.cancelIfIdle()
	return done
}

// CancelIfIdle, and whether this call closed the device having carried no
// user traffic.
func (self *ProxyDevice) cancelIfIdle() (done bool, closedUnused bool) {
	select {
	case <-self.ctx.Done():
		return true, false
	default:
	}

	idle := time.Since(time.Unix(0, self.lastActivityNanos.Load()))
	carriedTraffic := self.carriedTraffic.Load()
	idleTimeout := self.usedIdleTimeout()
	if !carriedTraffic && 0 < self.settings.ProxyDeviceUnusedIdleTimeout {
		idleTimeout = min(idleTimeout, self.settings.ProxyDeviceUnusedIdleTimeout)
	}
	if idleTimeout <= idle {
		self.cancel()
		if carriedTraffic {
			proxyDeviceIdleClosesUsedCounter.Inc()
		} else {
			proxyDeviceIdleClosesUnusedCounter.Inc()
		}
		return true, !carriedTraffic
	}
	return false, false
}

func (self *ProxyDevice) Done() <-chan struct{} {
	return self.ctx.Done()
}

// TODO connect device remote control connection

func (self *ProxyDevice) Cancel() {
	self.cancel()
}

// Called by the owner, never from a receive callback: cancellation stops new
// traffic, then joins finish before the tunnel nat mappings are released
// exactly once.
func (self *ProxyDevice) Close() error {
	self.closeOnce.Do(func() {
		if self.cancel != nil {
			self.cancel()
		}
		if self.hostedEvaluationPoolSub != nil {
			self.hostedEvaluationPoolSub.Close()
		}
		self.setup.closed()
		self.route.close()
		// No receive state lock may be held while callbacks drain.
		if self.closeDeviceLocalForTest != nil {
			self.closeDeviceLocalForTest()
		} else if self.deviceLocal != nil {
			_ = self.deviceLocal.CloseAndWait(context.Background())
		}
		// after the window's last snapshot write
		self.windowIdentityStore.deviceClosed()
		if self.localControl != nil {
			self.localControl.Close()
		}
		if self.tun != nil {
			self.closeErr = self.tun.Close()
		}
		self.unmapTunnelNatAddresses()
	})
	return self.closeErr
}
