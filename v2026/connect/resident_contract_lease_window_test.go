// The packet allowance's 30 s freshness window and its drop on a local close
// (CPUOPT20.md §1), under a virtual clock and a counting fake lease reader.
package connect

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A lease reader whose pair closes when the test says so; it counts reads.
type residentLeaseWindowReader struct {
	reads      atomic.Int32
	open       atomic.Bool
	validUntil time.Time
}

func newResidentLeaseWindowReader(validUntil time.Time) *residentLeaseWindowReader {
	reader := &residentLeaseWindowReader{validUntil: validUntil}
	reader.open.Store(true)
	return reader
}

func (self *residentLeaseWindowReader) read(context.Context, server.Id, server.Id) residentContractAllowance {
	self.reads.Add(1)
	if !self.open.Load() {
		return residentContractAllowance{}
	}
	return residentContractAllowance{active: true, validUntil: self.validUntil}
}

// Offers one packet's check every 100 ms for a minute; returns the offsets
// from start of the admitted ones. Refreshes finish before the clock moves.
func residentLeaseWindowForward(manager *residentContractManager, source, destination server.Id, start time.Time) []time.Duration {
	var admitted []time.Duration
	for time.Since(start) < time.Minute {
		if manager.HasActiveContract(source, destination) {
			admitted = append(admitted, time.Since(start))
		}
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
	}
	return admitted
}

// One pair forwarding for a minute re-reads its lease once per 15 s refresh:
// 4 reads. With the 5 s window it read every 2.5 s, 24 times.
func TestResidentContractLeaseMinuteOfForwardingReadsFourTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, _, source, destination := residentReadControl(t)
		start := time.Now()
		reader := newResidentLeaseWindowReader(start.Add(time.Hour))
		manager.readContract = reader.read
		admitted := residentLeaseWindowForward(manager, source, destination, start)
		if len(admitted) != 600 {
			t.Fatalf("open pair admitted %d of 600 packets", len(admitted))
		}
		if got := reader.reads.Load(); got > 4 {
			t.Fatalf("a minute of forwarding made %d lease reads, want at most 4", got)
		}
		if err := manager.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
}

// A member removed by another process, with nothing local to drop the pair,
// stops the pair at its next refresh: within the 30 s window, never later.
func TestResidentContractLeaseRemovedElsewhereStopsWithinWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, _, source, destination := residentReadControl(t)
		start := time.Now()
		reader := newResidentLeaseWindowReader(start.Add(time.Hour))
		manager.readContract = reader.read
		if !manager.HasActiveContract(source, destination) {
			t.Fatal("open pair refused")
		}
		reader.open.Store(false)
		admitted := residentLeaseWindowForward(manager, source, destination, start)
		if len(admitted) == 0 {
			t.Fatal("the cached lease forwarded nothing after the remote removal")
		}
		last := admitted[len(admitted)-1]
		if 30*time.Second <= last {
			t.Fatalf("pair forwarded %s after its last contract was removed elsewhere, want under 30s", last)
		}
		if want := 15 * time.Second; last != want {
			t.Fatalf("pair stopped at %s, want its first refresh at %s", last, want)
		}
		if err := manager.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
}

// The lease's own deadline caps the 30 s freshness: a lease valid for 10 s
// admits every packet before 10 s and none from 10 s on, refreshes included.
func TestResidentContractLeaseCacheNeverOutlivesValidUntil(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, _, source, destination := residentReadControl(t)
		start := time.Now()
		validUntil := start.Add(10 * time.Second)
		reader := newResidentLeaseWindowReader(validUntil)
		var refreshes []time.Duration
		var refreshLock sync.Mutex
		manager.readContract = func(ctx context.Context, source, destination server.Id) residentContractAllowance {
			refreshLock.Lock()
			refreshes = append(refreshes, time.Since(start))
			refreshLock.Unlock()
			return reader.read(ctx, source, destination)
		}
		for time.Since(start) < time.Minute {
			admitted := manager.HasActiveContract(source, destination)
			if admitted != time.Now().Before(validUntil) {
				t.Fatalf("admitted=%v at %s, lease valid until %s", admitted, time.Since(start), validUntil.Sub(start))
			}
			func() {
				manager.stateLock.Lock()
				defer manager.stateLock.Unlock()
				for _, entry := range manager.activeContracts {
					if entry.deadline(manager.settings.ContractManagerCheckTimeout).After(validUntil) {
						t.Fatalf("cached allowance outlives its lease at %s", time.Since(start))
					}
				}
			}()
			synctest.Wait()
			time.Sleep(100 * time.Millisecond)
		}
		refreshLock.Lock()
		defer refreshLock.Unlock()
		if len(refreshes) < 2 || refreshes[1] != 5*time.Second {
			t.Fatalf("reads at %v, want the first refresh at half the lease's 10s", refreshes)
		}
		if err := manager.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
}

// A close this process applied drops the pair: the next packet re-reads at
// once, inside the pair's one-second read spacing, and is refused. When the
// pair keeps another contract (a roll), the re-read admits it.
func TestResidentContractDropRereadsNextPacket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, _, source, destination := residentReadControl(t)
		reader := newResidentLeaseWindowReader(time.Now().Add(time.Hour))
		manager.readContract = reader.read
		if !manager.HasActiveContract(source, destination) {
			t.Fatal("open pair refused")
		}
		time.Sleep(100 * time.Millisecond)
		reader.open.Store(false)
		if !manager.HasActiveContract(source, destination) || reader.reads.Load() != 1 {
			t.Fatal("fresh allowance was not served from the cache")
		}
		manager.DropContract(destination, source)
		if manager.HasActiveContract(source, destination) {
			t.Fatal("the next packet after the local close forwarded on the cache")
		}
		if got := reader.reads.Load(); got != 2 {
			t.Fatalf("lease reads=%d after the drop, want one re-read at once", got)
		}
		time.Sleep(100 * time.Millisecond)
		reader.open.Store(true)
		manager.DropContract(source, destination)
		if !manager.HasActiveContract(source, destination) || reader.reads.Load() != 3 {
			t.Fatal("a pair that keeps an open contract was refused after the drop")
		}
		if err := manager.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
}

// A read in flight when the pair is dropped may have seen the revoked member:
// it answers its own packet but caches nothing, and the next packet re-reads.
func TestResidentContractDropDuringReadCachesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, _, source, destination := residentReadControl(t)
		reader := newResidentLeaseWindowReader(time.Now().Add(time.Hour))
		started, release := make(chan struct{}), make(chan struct{})
		var held atomic.Bool
		held.Store(true)
		manager.readContract = func(ctx context.Context, source, destination server.Id) residentContractAllowance {
			allowance := reader.read(ctx, source, destination)
			if held.CompareAndSwap(true, false) {
				close(started)
				<-release
			}
			return allowance
		}
		result := make(chan bool, 1)
		go func() { result <- manager.HasActiveContract(source, destination) }()
		<-started
		reader.open.Store(false)
		manager.DropContract(source, destination)
		close(release)
		if !<-result {
			t.Fatal("the read admitted before the drop lost its own positive answer")
		}
		if len(manager.activeContracts) != 0 {
			t.Fatal("a read that straddled the drop cached its allowance")
		}
		if manager.HasActiveContract(source, destination) || reader.reads.Load() != 2 {
			t.Fatal("the next packet did not re-read the dropped pair at once")
		}
		if err := manager.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
}

// The exchange drops the pair in each local resident of it, both ends when
// both are here; another pair of the same resident keeps its allowance.
func TestExchangeContractRevocationDropsBothLocalResidents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(server.WithoutPostgres(context.Background()))
		defer cancel()
		settings := DefaultExchangeSettings()
		a := newResidentCallbackLifecycleFixture(t, ctx, settings)
		b := newResidentCallbackLifecycleFixture(t, ctx, settings)
		c := server.NewId()
		exchange := &Exchange{settings: settings, residents: map[server.Id]*Resident{a.clientId: a, b.clientId: b}}
		reader := newResidentLeaseWindowReader(time.Now().Add(time.Hour))
		for _, resident := range []*Resident{a, b} {
			resident.residentContractManager.readContract = reader.read
		}
		if !a.residentContractManager.HasActiveContract(a.clientId, b.clientId) ||
			!a.residentContractManager.HasActiveContract(a.clientId, c) ||
			!b.residentContractManager.HasActiveContract(b.clientId, a.clientId) {
			t.Fatal("open pairs refused")
		}
		exchange.dropContractAllowance(b.clientId, a.clientId)
		abPair, acPair := model.NewUnorderedTransferPair(a.clientId, b.clientId), model.NewUnorderedTransferPair(a.clientId, c)
		if a.residentContractManager.activeContracts[abPair] != nil || b.residentContractManager.activeContracts[abPair] != nil {
			t.Fatal("a local resident of the revoked pair kept its allowance")
		}
		if a.residentContractManager.activeContracts[acPair] == nil {
			t.Fatal("the revocation dropped another pair")
		}
		cancel()
		for _, resident := range []*Resident{a, b} {
			if err := resident.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
		}
	})
}

// Every resident's controller context carries its exchange's revocation
// listener, so a close its client sends drops the pair in this process.
func TestResidentControllerContextCarriesRevocationListener(t *testing.T) {
	ctx, cancel := context.WithTimeout(server.WithoutPostgres(context.Background()), 20*time.Second)
	defer cancel()
	exchange := newResidentConstructionExchange(ctx)
	defer exchange.Close()
	exchange.residentProfileForTest = func(context.Context, server.Id) (server.Id, bool, model.NetworkPeerCategory, *model.NetworkPeer, bool) {
		return server.Id{}, false, model.NetworkPeerCategory(0), nil, false
	}
	source, destination := server.NewId(), server.NewId()
	resident := NewResident(ctx, exchange, source, server.NewId(), server.NewId())
	defer func() {
		if err := resident.CloseAndWait(ctx); err != nil {
			t.Error(err)
		}
	}()
	func() {
		exchange.stateLock.Lock()
		defer exchange.stateLock.Unlock()
		exchange.residents[source] = resident
	}()
	reader := newResidentLeaseWindowReader(time.Now().Add(time.Hour))
	resident.residentContractManager.readContract = reader.read
	if !resident.residentContractManager.HasActiveContract(source, destination) {
		t.Fatal("open pair refused")
	}
	reader.open.Store(false)
	listener := model.GetContractHoleRevocationListener(resident.residentController.ctx)
	if listener == nil {
		t.Fatal("the resident controller's context has no revocation listener")
	}
	listener(source, destination)
	if resident.residentContractManager.HasActiveContract(source, destination) {
		t.Fatal("the listener did not drop the resident's allowance")
	}
}
