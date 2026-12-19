// Package edgeplacement chooses the edge a platform-hosted client dials
// (connect/MOVE.md §13): the hosted proxy's windows and the provider probes.
//
// These clients run on the platform, so they read the load model the mover
// reads -- the `{connect_load}` table every connect process publishes
// (model/connect_move_load.go) and the vault `services.yml` edge inventory --
// instead of leaving their edge to DNS. route53 answers one weighted record
// per query and large resolvers cache it, so a whole host of clients lands on
// whichever edge the cache held (MOVE.md §1). A client placed where the mover
// would send it never needs the move.
//
// An `EdgePlacement` keeps a snapshot of the model that its own goroutine
// refreshes every `LoadRefreshInterval`, and answers each
// `PlatformPlacementTargets` from that snapshot without blocking (select.go
// has the policy). It answers none, so the client resolves the name as
// before, for a host other than the platform host of the inventory's domain,
// while the control's `placement` is off, before the first read, and once the
// snapshot is older than `ModelMaxAge`. An address whose dial failed is held
// for `FailHold` for every client of the process.
//
// A process that runs on an edge host and sets `LocalHost` places its clients
// on that host while the balance allows it, and prefers the host's own address
// for its dials of the api (local.go). The control's `localPlacement` turns
// that off.
//
// Safe for concurrent use.
package edgeplacement

import (
	"context"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

type EdgePlacementSettings struct {
	// The code switch. The control's `placement` can only turn it off.
	EnablePlacement bool
	// How often the load table and the control are read. Ten seconds, the
	// mover's tick: the arrivals between two reads follow one snapshot.
	// Non-positive reads once.
	LoadRefreshInterval time.Duration
	// Bounds one read of the load table and the control.
	LoadReadTimeout time.Duration
	// A load record older than this, by the Redis clock, is ignored. Sixty
	// seconds, the mover's `MoveLoadStaleTimeout`: three missed publishes.
	LoadStaleTimeout time.Duration
	// How often the inventory is reloaded from the vault. Five minutes, the
	// mover's: a new edge host takes arrivals without a deploy.
	InventoryRefreshInterval time.Duration
	// A snapshot older than this places nothing: placement does not act on a
	// model it cannot refresh. Two minutes, a dozen failed reads.
	// Non-positive never ages.
	ModelMaxAge time.Duration
	// The band around the fleet mean, the mover's `MoveBalanceTolerance`.
	Tolerance float64
	// Hosts at or above this CPU busy fraction take no arrivals while a host
	// with headroom is below it. 0.8 keeps arrivals off a host near
	// saturation, where open transactions stall (MOVE.md §1).
	MaxCpu float64
	// How long an address whose dial failed is not offered. Two minutes: a
	// broken interface costs each client of the process at most one failed
	// dial per hold, and a repaired one is offered again soon. Non-positive
	// holds none.
	FailHold time.Duration

	// The code switch of the local preference (local.go). The control's
	// `localPlacement` can only turn it off.
	EnableLocalPlacement bool
	// The host this process runs on, its WARP_HOST, whose connect and api its
	// clients prefer (local.go). Empty prefers none. Only for a process whose
	// clients dial h1: the lb splits udp by address alone, so the h3 dials of
	// one host to itself would land on one connect block.
	LocalHost string
	// The part of the fleet mean below the band's upper edge over which the
	// local host's share of its process's arrivals falls from all to none.
	// 0.02, a fifth of the band: in a simulation of the fleet of 2026-12-02 it
	// ended a swing of up to 4% of a host's residents around the edge, and cost
	// 2 to 5 points of local share where a host is full and none elsewhere.
	// Non-positive has no taper.
	LocalTaper float64
	// How long the local host is not preferred after a dial to it failed.
	// Thirty seconds: a restarted connect block is preferred again soon, and
	// with the doubling below a lasting fault costs each process a dial every
	// LocalFailHoldMax. Non-positive never holds it.
	LocalFailHold time.Duration
	// The longest hold: a failure soon after a hold doubles the next one up to
	// this. Ten minutes: one failed dial in ten minutes is nothing to a
	// process that makes one a second. Non-positive does not bound it.
	LocalFailHoldMax time.Duration
	// A failure this long after the last hold ended is a new fault, held for
	// LocalFailHold. Ten minutes, the longest hold.
	LocalFailHoldReset time.Duration
}

func DefaultEdgePlacementSettings() *EdgePlacementSettings {
	return &EdgePlacementSettings{
		EnablePlacement:          true,
		LoadRefreshInterval:      10 * time.Second,
		LoadReadTimeout:          5 * time.Second,
		LoadStaleTimeout:         60 * time.Second,
		InventoryRefreshInterval: 5 * time.Minute,
		ModelMaxAge:              2 * time.Minute,
		Tolerance:                0.10,
		MaxCpu:                   0.8,
		FailHold:                 2 * time.Minute,

		EnableLocalPlacement: true,
		LocalTaper:           0.02,
		LocalFailHold:        30 * time.Second,
		LocalFailHoldMax:     10 * time.Minute,
		LocalFailHoldReset:   10 * time.Minute,
	}
}

// Where the placement reads the model. Tests replace it.
type placementStore interface {
	loads(ctx context.Context) ([]*model.ConnectMoveLoad, time.Time, error)
	control(ctx context.Context, ceiling model.ConnectMoveControlCeiling) (*model.ConnectMoveControl, error)
	inventory() (*server.ServicesLbInventory, error)
	// the addresses of this host's own interfaces
	ownAddresses() (map[netip.Addr]bool, error)
}

// The model in Redis and the vault.
type modelPlacementStore struct{}

func (modelPlacementStore) ownAddresses() (map[netip.Addr]bool, error) {
	return interfaceAddresses()
}

func (modelPlacementStore) loads(ctx context.Context) ([]*model.ConnectMoveLoad, time.Time, error) {
	return model.GetConnectMoveLoads(ctx)
}

func (modelPlacementStore) control(ctx context.Context, ceiling model.ConnectMoveControlCeiling) (*model.ConnectMoveControl, error) {
	return model.GetConnectMoveControl(ctx, ceiling)
}

func (modelPlacementStore) inventory() (*server.ServicesLbInventory, error) {
	resource, err := server.Vault.SimpleResource("services.yml")
	if err != nil {
		return nil, err
	}
	servicesYamlBytes, err := resource.BytesE()
	if err != nil {
		return nil, err
	}
	return server.ParseServicesLbInventory(servicesYamlBytes)
}

// math/rand/v2's top-level functions, which are safe for concurrent use.
type globalPlacementRandom struct{}

func (globalPlacementRandom) Float64() float64 {
	return rand.Float64()
}

func (globalPlacementRandom) IntN(n int) int {
	return rand.IntN(n)
}

// One read of the model.
type placementSnapshot struct {
	// the local clock at the read
	readTime time.Time
	// the control's placement
	placement bool
	// the platform host of the inventory's domain, lowercase
	platformHost string
	// the api host of the inventory's domain, lowercase
	apiHost string
	fleet   *placementFleet
	// the local host (local.go), nil for a process without one
	local *placementLocal
	// the control's localPlacement
	localPlacement bool
}

// Chooses the edge for platform-hosted clients. Implements
// connect.PlatformPlacement. See the package header.
type EdgePlacement struct {
	ctx      context.Context
	cancel   context.CancelFunc
	settings *EdgePlacementSettings
	store    placementStore
	random   placementRandom
	now      func() time.Time

	snapshot atomic.Pointer[placementSnapshot]

	// owned by the loop: the last good inventory and when it is next reloaded,
	// and the addresses of this host's interfaces, read with it
	inventory         *server.ServicesLbInventory
	nextInventoryTime time.Time
	ownAddresses      map[netip.Addr]bool

	stateLock sync.Mutex
	// held address to the end of its hold
	heldIps map[netip.Addr]time.Time
	// the hold of the local preference
	localHold placementLocalHold
}

var _ connect.PlatformPlacement = (*EdgePlacement)(nil)
var _ connect.PlatformPlacementFallback = (*EdgePlacement)(nil)
var _ connect.DialPreference = (*EdgePlacement)(nil)

// Reads the model once before it returns, within LoadReadTimeout, so the
// first clients are placed, then every LoadRefreshInterval until ctx ends or
// Close.
func NewEdgePlacement(ctx context.Context, settings *EdgePlacementSettings) *EdgePlacement {
	placement := newEdgePlacementWithStore(ctx, settings, modelPlacementStore{}, globalPlacementRandom{}, time.Now)
	placement.tick()
	go server.HandleError(placement.run)
	return placement
}

// The placement over an explicit store, random source and clock, without its
// loop. Tests drive its reads directly.
func newEdgePlacementWithStore(
	ctx context.Context,
	settings *EdgePlacementSettings,
	store placementStore,
	random placementRandom,
	now func() time.Time,
) *EdgePlacement {
	cancelCtx, cancel := context.WithCancel(ctx)
	return &EdgePlacement{
		ctx:      cancelCtx,
		cancel:   cancel,
		settings: settings,
		store:    store,
		random:   random,
		now:      now,
		heldIps:  map[netip.Addr]time.Time{},
	}
}

// Stops reading the model. The last snapshot keeps answering until it ages.
func (self *EdgePlacement) Close() {
	self.cancel()
}

// Reads the model every LoadRefreshInterval after the constructor's first
// read. A non-positive interval keeps the first read.
func (self *EdgePlacement) run() {
	defer self.cancel()
	if self.settings.LoadRefreshInterval <= 0 {
		return
	}
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(self.settings.LoadRefreshInterval):
		}
		self.tick()
	}
}

// One pass of the loop: reloads the inventory when it is due, keeping the last
// good one while a reload fails and retrying it each pass, then reads the
// model. Nothing is read before an inventory loads. Called only by the loop.
func (self *EdgePlacement) tick() {
	now := self.now()
	if self.inventory == nil || !now.Before(self.nextInventoryTime) {
		if loaded, err := self.store.inventory(); err == nil {
			self.inventory = loaded
			self.nextInventoryTime = now.Add(self.settings.InventoryRefreshInterval)
			// a failed read keeps the addresses of the last one: none before
			// the first, which prefers no address
			if ownAddresses, err := self.store.ownAddresses(); err == nil {
				self.ownAddresses = ownAddresses
			} else if glog.V(1) {
				glog.Infof("[placement]interface read failed; keeping the last (%s)\n", err)
			}
		} else {
			placementReadsCounter.WithLabelValues(placementReadInventoryFailed).Inc()
			if glog.V(1) {
				glog.Infof("[placement]inventory load failed; keeping the last (%s)\n", err)
			}
		}
	}
	if self.inventory != nil {
		self.refresh(self.inventory)
	}
}

// Reads the control and the load table once and replaces the snapshot. A
// failed read keeps the last snapshot, which ages out after ModelMaxAge.
func (self *EdgePlacement) refresh(inventory *server.ServicesLbInventory) {
	readCtx, readCancel := context.WithTimeout(self.ctx, self.settings.LoadReadTimeout)
	defer readCancel()
	control, err := self.store.control(readCtx, model.ConnectMoveControlCeiling{
		EnablePlacement:      self.settings.EnablePlacement,
		EnableLocalPlacement: self.settings.EnableLocalPlacement,
		Tolerance:            self.settings.Tolerance,
	})
	if err != nil {
		placementReadsCounter.WithLabelValues(placementReadControlFailed).Inc()
		if glog.V(1) {
			glog.Infof("[placement]control read failed (%s)\n", err)
		}
		return
	}
	loads, nodeTime, err := self.store.loads(readCtx)
	if err != nil {
		placementReadsCounter.WithLabelValues(placementReadLoadFailed).Inc()
		if glog.V(1) {
			glog.Infof("[placement]load read failed (%s)\n", err)
		}
		return
	}
	fleet := computePlacementFleet(
		loads,
		nodeTime,
		self.settings.LoadStaleTimeout,
		inventory,
		control.EvacuateHosts,
		self.settings.Tolerance,
	)
	platformHost := ""
	apiHost := ""
	if inventory.Domain != "" {
		platformHost = "connect." + strings.ToLower(inventory.Domain)
		apiHost = "api." + strings.ToLower(inventory.Domain)
	}
	self.snapshot.Store(&placementSnapshot{
		readTime:       self.now(),
		placement:      control.Placement,
		platformHost:   platformHost,
		apiHost:        apiHost,
		fleet:          fleet,
		local:          computePlacementLocal(fleet, inventory, self.settings.LocalHost, self.ownAddresses),
		localPlacement: control.LocalPlacement,
	})
	placementReadsCounter.WithLabelValues(placementReadOk).Inc()
	placementHostsGauge.Set(float64(len(fleet.hosts)))
}

// Whether the address is held, as of now. Call with stateLock.
func (self *EdgePlacement) heldWithLock(address netip.Addr, now time.Time) bool {
	endTime, ok := self.heldIps[address]
	if !ok {
		return false
	}
	if !now.Before(endTime) {
		delete(self.heldIps, address)
		return false
	}
	return true
}

// The fresh snapshot, or nil.
func (self *EdgePlacement) freshSnapshot(now time.Time) *placementSnapshot {
	snapshot := self.snapshot.Load()
	if snapshot == nil {
		return nil
	}
	if 0 < self.settings.ModelMaxAge && self.settings.ModelMaxAge < now.Sub(snapshot.readTime) {
		return nil
	}
	return snapshot
}

func normalizePlacementName(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

// The fresh snapshot that places for `host`, or why there is none.
func (self *EdgePlacement) placingSnapshot(host string, now time.Time) (*placementSnapshot, string) {
	snapshot := self.freshSnapshot(now)
	if snapshot == nil {
		return nil, placementMissModel
	}
	if !snapshot.placement {
		return nil, placementMissOff
	}
	if snapshot.platformHost == "" || normalizePlacementName(host) != snapshot.platformHost {
		return nil, placementMissHost
	}
	return snapshot, ""
}

// The local host's addresses for an arrival, or why it takes none: one of the
// placementLocal outcomes, empty for a process without a local host.
func (self *EdgePlacement) localTargets(snapshot *placementSnapshot, now time.Time) ([]netip.Addr, string) {
	local := snapshot.local
	if local == nil {
		return nil, ""
	}
	if !snapshot.localPlacement {
		return nil, placementLocalOff
	}
	if local.miss != "" {
		return nil, local.miss
	}
	if share, miss := local.share(snapshot.fleet, self.settings.MaxCpu, self.settings.LocalTaper); share <= 0 || share < 1 && share <= self.random.Float64() {
		return nil, miss
	}
	targetIps, held := self.localAddresses(local, now)
	if held {
		return nil, placementLocalHeld
	}
	if len(targetIps) == 0 {
		return nil, placementLocalAbsent
	}
	return targetIps, placementLocalTaken
}

// The local host's preferable addresses for one dial, at most one per family,
// or that its preference is held.
func (self *EdgePlacement) localAddresses(local *placementLocal, now time.Time) (targetIps []netip.Addr, held bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.localHold.held(now) {
		return nil, true
	}
	return local.chooseAddresses(func(address netip.Addr) bool {
		return self.heldWithLock(address, now)
	}, self.random), false
}

// connect.PlatformPlacement: one host's addresses for an arrival, at most one
// per family, or none. The process's own host takes it while the local
// preference allows (local.go), else the fleet's draw does (select.go), over
// the other hosts while the local host's preference is held.
func (self *EdgePlacement) PlatformPlacementTargets(host string) []netip.Addr {
	now := self.now()
	snapshot, miss := self.placingSnapshot(host, now)
	if snapshot == nil {
		placementMissesCounter.WithLabelValues(miss).Inc()
		return nil
	}
	localIps, localOutcome := self.localTargets(snapshot, now)
	if localOutcome != "" {
		placementLocalCounter.WithLabelValues(localOutcome).Inc()
	}
	if 0 < len(localIps) {
		placementsCounter.WithLabelValues(snapshot.local.host.host).Inc()
		return localIps
	}
	fleet := snapshot.fleet
	if localOutcome == placementLocalHeld {
		fleet = fleet.without(snapshot.local.host)
	}
	chosenHost, interfaces := self.chooseHost(fleet, now)
	if chosenHost == nil {
		placementMissesCounter.WithLabelValues(placementMissNoHost).Inc()
		return nil
	}
	targetIps := choosePlacementAddresses(interfaces, self.random)
	if len(targetIps) == 0 {
		placementMissesCounter.WithLabelValues(placementMissNoHost).Inc()
		return nil
	}
	placementsCounter.WithLabelValues(chosenHost.host).Inc()
	return targetIps
}

// A host of the fleet for one arrival and the interfaces it can be dialed on,
// nil for none (choosePlacementHost).
func (self *EdgePlacement) chooseHost(fleet *placementFleet, now time.Time) (*placementHost, []placementInterface) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return choosePlacementHost(fleet, self.settings.MaxCpu, func(address netip.Addr) bool {
		return self.heldWithLock(address, now)
	}, self.random)
}

// connect.PlatformPlacementFallback: for a dial of the process's own host, one
// other host's addresses, drawn as an arrival's are. A dial of any other host
// has no fallback and fails as before. A client that keeps its placement dials
// the local host for hours, so the address is judged by the inventory, whether
// or not the host takes arrivals now.
func (self *EdgePlacement) PlatformPlacementFallbacks(host string, targetIps []netip.Addr) []netip.Addr {
	now := self.now()
	snapshot, _ := self.placingSnapshot(host, now)
	if snapshot == nil || !snapshot.isLocal(targetIps) {
		return nil
	}
	chosenHost, interfaces := self.chooseHost(snapshot.fleet.without(snapshot.local.host), now)
	if chosenHost == nil {
		return nil
	}
	return choosePlacementAddresses(interfaces, self.random)
}

// Whether any of the addresses is the process's own host's.
func (self *placementSnapshot) isLocal(targetIps []netip.Addr) bool {
	if self == nil || self.local == nil {
		return false
	}
	return slices.ContainsFunc(targetIps, func(targetIp netip.Addr) bool {
		return self.local.addresses[targetIp.Unmap()]
	})
}

// connect.PlatformPlacementFallback: a dial of the local host reached its
// fallback instead.
func (self *EdgePlacement) PlatformPlacementFellBack(host string, targetIps []netip.Addr, err error) {
	placementLocalFallbacksCounter.WithLabelValues(placementFailureCause(err)).Inc()
	self.PlatformPlacementFailed(host, targetIps)
}

// connect.PlatformPlacement: holds each address for FailHold, and the local
// preference when one is the local host's.
func (self *EdgePlacement) PlatformPlacementFailed(host string, targetIps []netip.Addr) {
	now := self.now()
	snapshot := self.snapshot.Load()
	local := snapshot.isLocal(targetIps)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if local && self.localHold.failed(now, self.settings) {
			placementLocalHoldsCounter.Inc()
		}
		if self.settings.FailHold <= 0 {
			return
		}
		for _, targetIp := range targetIps {
			self.heldIps[targetIp.Unmap()] = now.Add(self.settings.FailHold)
		}
	}()
	for _, targetIp := range targetIps {
		failedHost := placementUnknownHost
		if snapshot != nil {
			if addressHost, ok := snapshot.fleet.addressHosts[targetIp.Unmap()]; ok {
				failedHost = addressHost
			}
		}
		placementFailuresCounter.WithLabelValues(failedHost).Inc()
	}
}

// connect.DialPreference: the process's own host's address for a dial of the
// api name, none for any other name. The api's requests are few and no load
// record describes the api, so the balance rules do not apply; everything else
// of the local preference does, the control and the hold included.
func (self *EdgePlacement) PreferredDialAddrs(host string) []netip.Addr {
	now := self.now()
	snapshot := self.snapshot.Load()
	if snapshot == nil || snapshot.local == nil || snapshot.apiHost == "" || normalizePlacementName(host) != snapshot.apiHost {
		return nil
	}
	preferredIps, outcome := func() ([]netip.Addr, string) {
		if self.freshSnapshot(now) == nil {
			return nil, placementApiModel
		}
		if !snapshot.placement || !snapshot.localPlacement {
			return nil, placementLocalOff
		}
		if snapshot.local.miss != "" {
			return nil, snapshot.local.miss
		}
		preferredIps, held := self.localAddresses(snapshot.local, now)
		if held {
			return nil, placementLocalHeld
		}
		return preferredIps, ""
	}()
	if outcome != "" {
		placementApiDialsCounter.WithLabelValues(outcome).Inc()
	}
	return preferredIps
}

// connect.DialPreference: counts a preferred api dial, and holds the local
// preference, the windows' too, when it did not connect: one front serves both
// names.
func (self *EdgePlacement) PreferredDialEnded(host string, addr netip.Addr, err error) {
	if err == nil {
		placementApiDialsCounter.WithLabelValues(placementLocalTaken).Inc()
		return
	}
	placementApiDialsCounter.WithLabelValues(placementFailureCause(err)).Inc()
	self.PlatformPlacementFailed(host, []netip.Addr{addr})
}
