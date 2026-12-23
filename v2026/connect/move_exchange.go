package connect

// The mover's view of an exchange (MOVE.md §5.4, §5.5): the residents it
// selects from, the counts its load record carries, the edge inventory, the
// move primitives it drives, the target breaker and the DB guard's pool
// reading. The connect service starts the mover and the load publisher beside
// its exchange (StartExchangeMover), and makes the Redis move control the
// drain's switch for drain moves (D14).
//
// Alt embeds an exchange for the clients that reach the platform through it,
// and starts neither: its hosts are not edges of the inventory, so they are
// never targets, and its clients are on alt by design.

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The inventory has not loaded yet, so the mover loads again at its next tick.
var errMoveInventoryNotLoaded = errors.New("the edge inventory is not loaded")

// What the mover needs from one exchange. Implements MoveResidents,
// MoveLoadSource, MoveInventoryLoader, MoveExecutor, MoveTargetBreaker and
// MoveDbWait.
type exchangeMoveDependencies struct {
	exchange *Exchange
	dbWait   *moveDbPoolWait

	// the snapshot storage MoveCandidates reuses every tick; held while a
	// snapshot is read into the mover's candidates
	residentCandidatesLock    sync.Mutex
	residentCandidatesScratch ResidentMoveCandidateScratch
}

// The local residents, from the exchange's snapshot. Probes leave themselves
// out: they declare no move capability (qualityprobe/providertunnel). The
// candidates copy what they need from the snapshot, so the snapshot's storage
// is reused by the next call.
func (self *exchangeMoveDependencies) MoveCandidates() []*MoveCandidate {
	self.residentCandidatesLock.Lock()
	defer self.residentCandidatesLock.Unlock()
	residentCandidates := self.exchange.ResidentMoveCandidatesInto(&self.residentCandidatesScratch)
	candidates := make([]*MoveCandidate, 0, len(residentCandidates))
	for _, residentCandidate := range residentCandidates {
		ipv4, ipv6 := residentCandidate.IpFamilies()
		affinityHost := self.affinityHost(residentCandidate.ForwardSocketTopHost)
		affinityByteCount := uint64(0)
		if affinityHost != "" {
			affinityByteCount = residentCandidate.ForwardSocketTopByteCount
		}
		candidates = append(candidates, &MoveCandidate{
			ClientId:          residentCandidate.ClientId,
			ResidentStartTime: residentCandidate.CreateTime,
			LastPayloadTime:   residentCandidate.ForwardActivityTime,
			MoveVersion:       int(residentCandidate.ResidentMoveVersion),
			DirectCarrier:     residentCandidate.DirectCarrier(),
			OpenStreamCount:   residentCandidate.StreamCount,
			Ipv4:              ipv4,
			Ipv6:              ipv6,
			ArrivedByMove:     residentCandidate.ArrivedByMove,
			MoveOutstanding:   residentCandidate.MoveOutstanding,
			ProvideIntent:     residentCandidate.ProvideIntent(),
			SocketByteCount:   residentCandidate.ForwardSocketByteCount,
			AffinityHost:      affinityHost,
			AffinityByteCount: affinityByteCount,
		})
	}
	return candidates
}

// The inventory host of the destination exchanges on warpHost, a resident
// record's host, for an affinity move; empty when that is this process's own
// host, which the forwards already reach without the LAN, or a host the
// inventory does not know, which no move can target.
func (self *exchangeMoveDependencies) affinityHost(warpHost string) string {
	if warpHost == "" || warpHost == self.exchange.host {
		return ""
	}
	edgeInventory := self.exchange.EdgeInventory()
	if edgeInventory == nil {
		return ""
	}
	inventoryHost, ok := edgeInventory.WarpHost(warpHost)
	if !ok || inventoryHost.Host == self.exchange.MoveHost() {
		return ""
	}
	return inventoryHost.Host
}

// The exchange's counts, and whether it drains.
func (self *exchangeMoveDependencies) MoveLoadCounts() MoveLoadCounts {
	residents, providerResidents, transports := self.exchange.ResidentMoveLoadCounts()
	return MoveLoadCounts{
		Residents:         residents,
		ProviderResidents: providerResidents,
		Transports:        transports,
		Draining:          self.exchange.IsDraining(),
	}
}

// The exchange's edge inventory, which reloads itself from the vault
// `services.yml` and already leaves out transparent interfaces. An inventory
// not loaded yet is an error, so the mover loads again at its next tick.
func (self *exchangeMoveDependencies) LoadMoveInventory(ctx context.Context) (map[string]MoveInventoryHost, error) {
	edgeInventory := self.exchange.EdgeInventory()
	if edgeInventory == nil {
		return nil, errMoveInventoryNotLoaded
	}
	edgeHosts := edgeInventory.Hosts()
	if edgeHosts == nil {
		return nil, errMoveInventoryNotLoaded
	}
	inventory := map[string]MoveInventoryHost{}
	for _, edgeHost := range edgeHosts {
		inventoryHost := MoveInventoryHost{
			MoveWeight: edgeHost.MoveWeight,
		}
		for _, edgeInterface := range edgeHost.Interfaces {
			inventoryHost.Interfaces = append(inventoryHost.Interfaces, MoveInventoryInterface{
				Name:      edgeInterface.Interface,
				Ipv4:      edgeInterface.Ipv4,
				Ipv6:      edgeInterface.Ipv6,
				DnsWeight: edgeInterface.DnsWeight,
			})
		}
		inventory[edgeHost.Host] = inventoryHost
	}
	return inventory, nil
}

// Sends the mover's move through the exchange's move primitive, with the
// mover's move id, which also keys the client's cooldown.
func (self *exchangeMoveDependencies) SendMove(ctx context.Context, request *MoveRequest) error {
	kind := model.ResidentMoveKindAdvisory
	if request.Kind == protocol.ResidentMoveKind_ResidentMoveKindCompulsory {
		kind = model.ResidentMoveKindCompulsory
	}
	_, err := self.exchange.SendResidentMove(ctx, ResidentMove{
		MoveId:      request.MoveId,
		ClientId:    request.ClientId,
		Kind:        kind,
		TargetHost:  request.TargetHost,
		Targets:     request.Targets,
		MigrateTime: request.MigrateTime,
	})
	return err
}

// The exchange's target breaker.
func (self *exchangeMoveDependencies) TargetBreakerOpen(ctx context.Context, address netip.Addr) bool {
	return self.exchange.TargetBreakerOpen(ctx, address)
}

// The mean acquire wait of this process's main Postgres pool since the last
// tick.
func (self *exchangeMoveDependencies) PoolAcquireWait() time.Duration {
	return self.dbWait.PoolAcquireWait()
}

// Starts the mover and the load publisher beside the connect service's
// exchange, hears its arrivals for arrival-time moves (D9), makes the Redis
// move control the drain's switch for drain moves (D14), and gives the drain
// the fleet's pool acquire wait from the load table for its back-pressure
// (drainFleetPoolAcquireWait). A drain that cannot read the control keeps the
// code switches, since its clients must still leave; one that cannot read the
// load table does not pause.
//
// The mover and the publisher start once the edge inventory's first load
// ends, so the process keys its load record by its inventory host name
// (Exchange.MoveHost) from its first publish and the table joins the
// inventory. The returned stop ends both, and the publisher removes its
// record as it ends. The connect service stops them only after its drain, so
// through the drain the fleet reads this process as draining.
func StartExchangeMover(ctx context.Context, exchange *Exchange) func() {
	return startExchangeMover(ctx, exchange, newProcMoveCpuSampler(), nil)
}

// StartExchangeMover with the publisher's CPU sampler. Tests fix the sampler,
// since a host without /proc/stat measures no host CPU and is never a target.
// started, when not nil, gets the mover once it runs, so a test can wait on
// its ticks (Mover.ticks).
func startExchangeMover(ctx context.Context, exchange *Exchange, sampler moveCpuSampler, started func(*Mover)) func() {
	settings := exchange.settings
	moverCtx, moverCancel := context.WithCancel(ctx)
	dependencies := &exchangeMoveDependencies{
		exchange: exchange,
		dbWait:   newMoveDbPoolWait(),
	}
	exchange.SetDrainMovesAllowed(func(ctx context.Context) bool {
		control, err := model.GetConnectMoveControl(ctx, moveControlCeiling(settings))
		if err != nil {
			if glog.V(1) {
				glog.Infof("[move]drain control read failed; the code switches decide (%s)\n", err)
			}
			return true
		}
		return control.DrainMoves
	})
	exchange.SetDrainFleetPoolAcquireWait(func(ctx context.Context) (time.Duration, bool) {
		loads, nodeTime, err := moveModelStore{}.getLoads(ctx)
		if err != nil {
			if glog.V(1) {
				glog.Infof("[move]drain pool wait read failed; the drain does not pause (%s)\n", err)
			}
			return 0, false
		}
		return drainFleetPoolAcquireWait(loads, nodeTime, settings.MoveLoadStaleTimeout)
	})
	go server.HandleError(func() {
		if edgeInventory := exchange.EdgeInventory(); edgeInventory != nil {
			select {
			case <-moverCtx.Done():
				return
			case <-edgeInventory.Loaded():
			}
		}
		identity := MoveProcessIdentity{
			Host:       exchange.MoveHost(),
			Block:      exchange.block,
			ExchangeId: exchange.ExchangeId(),
		}
		startMoveLoadPublisher(newMoveLoadPublisherWithStore(
			moverCtx,
			identity,
			settings,
			dependencies,
			sampler,
			moveModelStore{},
		))
		mover := NewMover(moverCtx, identity, settings, &MoverDependencies{
			Residents:     dependencies,
			LoadSource:    dependencies,
			Inventory:     dependencies,
			Executor:      dependencies,
			TargetBreaker: dependencies,
			DbWait:        dependencies,
		})
		select {
		case <-moverCtx.Done():
			return
		default:
			exchange.SetResidentArrivalListener(mover.OnResidentArrival)
		}
		if started != nil {
			started(mover)
		}
	})
	return func() {
		exchange.SetResidentArrivalListener(nil)
		moverCancel()
	}
}

// The fleet's Postgres pool acquire wait a drain pauses on
// (DrainDbWaitPauseThreshold): the median of the waits in the records, fresh
// within staleTimeout of nodeTime, of the processes that are not draining. The
// median, so one hot process or a few new ones that read no wait yet do not
// decide it. On 2026-12-21 the processes' one-minute mean waits had a median
// of 2-9 ms in ordinary hours and 100-460 ms while a block's drain stalled the
// database. False when no such record carries a wait (builds before the field,
// or a non-positive staleTimeout, which leaves every record out, as the
// mover's fleet load does).
func drainFleetPoolAcquireWait(loads []*model.ConnectMoveLoad, nodeTime time.Time, staleTimeout time.Duration) (time.Duration, bool) {
	waits := []time.Duration{}
	for _, load := range loads {
		if load.Draining || load.PoolAcquireWait < 0 || staleTimeout <= 0 || staleTimeout < nodeTime.Sub(load.Time) {
			continue
		}
		waits = append(waits, load.PoolAcquireWait)
	}
	if len(waits) == 0 {
		return 0, false
	}
	slices.Sort(waits)
	return waits[len(waits)/2], true
}
