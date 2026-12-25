package connect

// The mover's resident snapshot reuses its storage (resident_move.go
// ResidentMoveCandidatesInto, move_exchange.go MoveCandidates): each tick's
// snapshot reads the residents into the last tick's candidates, so it no
// longer allocates a candidate per resident (about 5 MB at 30k residents,
// every 10 s). The snapshot still reflects each tick's residents exactly and
// keeps no resident past its tick.

import (
	"context"
	"net/netip"
	"sync"
	"testing"

	connectlib "github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// An exchange whose residents run until the test ends, each on one shared
// client, and the cancel of each.
type residentMoveScratchTestExchange struct {
	exchange *Exchange
	client   *connectlib.Client
	cancels  map[server.Id]context.CancelFunc
}

func newResidentMoveScratchTestExchange(t testing.TB) *residentMoveScratchTestExchange {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	client := connectlib.NewClient(ctx, connectlib.NewId(), connectlib.NewNoContractClientOob(), connectlib.DefaultClientSettingsWithBufferSize(0))
	t.Cleanup(func() {
		cancel()
		_ = client.CloseAndWait(context.Background())
	})
	return &residentMoveScratchTestExchange{
		exchange: &Exchange{residents: map[server.Id]*Resident{}},
		client:   client,
		cancels:  map[server.Id]context.CancelFunc{},
	}
}

// Adds a resident with a transport on each of the families, 4 or 6.
func (self *residentMoveScratchTestExchange) addResident(ipFamilies ...uint8) *Resident {
	ctx, cancel := context.WithCancel(context.Background())
	resident := &Resident{
		ctx:        ctx,
		client:     self.client,
		clientId:   server.NewId(),
		residentId: server.NewId(),
		transports: map[*clientTransport]bool{},
	}
	for _, ipFamily := range ipFamilies {
		resident.transports[residentMoveScratchTestTransport(ipFamily)] = true
	}
	self.exchange.stateLock.Lock()
	defer self.exchange.stateLock.Unlock()
	self.exchange.residents[resident.clientId] = resident
	self.cancels[resident.clientId] = cancel
	return resident
}

// An H1 transport of the family, from a documentation address.
func residentMoveScratchTestTransport(ipFamily uint8) *clientTransport {
	clientIp := netip.MustParseAddr("192.0.2.10")
	if ipFamily == 6 {
		clientIp = netip.MustParseAddr("2001:db8::10")
	}
	return &clientTransport{edge: ResidentTransportEdge{
		ResidentMoveVersion: residentMoveTargetVersion,
		Carrier:             ResidentCarrierH1,
		IpFamily:            ipFamily,
		ClientIp:            clientIp,
	}}
}

// The transports' families of a candidate, counted.
func residentMoveScratchTestFamilies(candidate ResidentMoveCandidate) map[uint8]int {
	families := map[uint8]int{}
	for _, transport := range candidate.Transports {
		families[transport.IpFamily] += 1
	}
	return families
}

// The allocations of one run: the fewest of 100 runs. The count is the whole
// process's, and a goroutine an earlier test left running only adds to it (66
// for the 65 below in a full run of the package).
func residentMoveScratchTestAllocs(run func()) float64 {
	fewest := testing.AllocsPerRun(1, run)
	for range 99 {
		fewest = min(fewest, testing.AllocsPerRun(1, run))
	}
	return fewest
}

// After its first tick, the mover's snapshot allocates only the mover's own
// candidates: one per resident and their list. Before, each tick also
// allocated a list of the residents, the snapshot's candidates and each
// candidate's transports, grown once per transport: 163 allocations for the
// 64 residents here, against at most 65 now.
func TestExchangeMoveCandidatesReuseTheSnapshotStorage(t *testing.T) {
	fixture := newResidentMoveScratchTestExchange(t)
	const residentCount = 64
	for i := range residentCount {
		if i%2 == 0 {
			fixture.addResident(4)
		} else {
			fixture.addResident(4, 6)
		}
	}
	dependencies := &exchangeMoveDependencies{exchange: fixture.exchange}
	if candidates := dependencies.MoveCandidates(); len(candidates) != residentCount {
		t.Fatalf("the first snapshot has %d candidates, want %d", len(candidates), residentCount)
	}
	allocations := residentMoveScratchTestAllocs(func() {
		if candidates := dependencies.MoveCandidates(); len(candidates) != residentCount {
			t.Fatalf("a snapshot has %d candidates, want %d", len(candidates), residentCount)
		}
	})
	if residentCount+1 < allocations {
		t.Fatalf("a tick's snapshot of %d residents allocated %v times, want at most %d (the mover's candidates)", residentCount, allocations, residentCount+1)
	}

	// the exchange's snapshot itself allocates nothing once its storage holds
	// the residents
	var scratch ResidentMoveCandidateScratch
	fixture.exchange.ResidentMoveCandidatesInto(&scratch)
	if allocations := residentMoveScratchTestAllocs(func() {
		fixture.exchange.ResidentMoveCandidatesInto(&scratch)
	}); allocations != 0 {
		t.Fatalf("a snapshot into its own storage allocated %v times, want 0", allocations)
	}
}

// Each snapshot into reused storage is the residents of that snapshot alone:
// an ended resident is gone, each resident has its transports of now, not
// those its slot held before, and the storage past the snapshot keeps no
// candidate. The storage holds no resident between snapshots.
func TestResidentMoveCandidatesIntoReflectsEachSnapshot(t *testing.T) {
	fixture := newResidentMoveScratchTestExchange(t)
	a := fixture.addResident(4, 6)
	b := fixture.addResident(4)
	c := fixture.addResident(6, 6, 4)
	var scratch ResidentMoveCandidateScratch

	byClientId := func(candidates []ResidentMoveCandidate) map[server.Id]ResidentMoveCandidate {
		candidateByClientIds := map[server.Id]ResidentMoveCandidate{}
		for _, candidate := range candidates {
			if _, ok := candidateByClientIds[candidate.ClientId]; ok {
				t.Fatalf("client %s twice in one snapshot", candidate.ClientId)
			}
			candidateByClientIds[candidate.ClientId] = candidate
		}
		return candidateByClientIds
	}
	assertNoResidentKept := func() {
		t.Helper()
		for i, resident := range scratch.residents[:cap(scratch.residents)] {
			if resident != nil {
				t.Fatalf("the storage keeps resident %d after the snapshot", i)
			}
		}
	}

	first := byClientId(fixture.exchange.ResidentMoveCandidatesInto(&scratch))
	if len(first) != 3 || len(first[a.clientId].Transports) != 2 || len(first[b.clientId].Transports) != 1 || len(first[c.clientId].Transports) != 3 {
		t.Fatalf("the first snapshot = %+v", first)
	}
	assertNoResidentKept()

	// c ends; a loses its IPv4 transport; b gains an IPv6 one
	fixture.cancels[c.clientId]()
	func() {
		a.stateLock.Lock()
		defer a.stateLock.Unlock()
		for transport := range a.transports {
			if transport.edge.IpFamily == 4 {
				delete(a.transports, transport)
			}
		}
	}()
	func() {
		b.stateLock.Lock()
		defer b.stateLock.Unlock()
		b.transports[residentMoveScratchTestTransport(6)] = true
	}()

	candidates := fixture.exchange.ResidentMoveCandidatesInto(&scratch)
	second := byClientId(candidates)
	if _, ok := second[c.clientId]; ok || len(second) != 2 {
		t.Fatalf("the second snapshot has %d candidates, the ended resident among them: %t", len(second), ok)
	}
	if families := residentMoveScratchTestFamilies(second[a.clientId]); len(second[a.clientId].Transports) != 1 || families[6] != 1 {
		t.Fatalf("a's transports = %+v, want its IPv6 one alone", second[a.clientId].Transports)
	}
	if families := residentMoveScratchTestFamilies(second[b.clientId]); len(second[b.clientId].Transports) != 2 || families[4] != 1 || families[6] != 1 {
		t.Fatalf("b's transports = %+v, want IPv4 and IPv6", second[b.clientId].Transports)
	}
	for i, candidate := range scratch.candidates[len(candidates):cap(scratch.candidates)] {
		if candidate.ClientId != (server.Id{}) || candidate.Transports != nil || candidate.ForwardSocketTopHost != "" {
			t.Fatalf("the storage past the snapshot keeps candidate %d: %+v", len(candidates)+i, candidate)
		}
	}
	assertNoResidentKept()

	// the snapshot without storage of its own is the same
	if fresh := byClientId(fixture.exchange.ResidentMoveCandidates()); len(fresh) != 2 ||
		len(fresh[a.clientId].Transports) != 1 || len(fresh[b.clientId].Transports) != 2 {
		t.Fatalf("a snapshot in new storage = %+v", fresh)
	}
}

// The mover's snapshots may be taken from more than one goroutine while
// residents change: each sees every resident once with a consistent set of
// transports. Run with -race.
func TestExchangeMoveCandidatesConcurrentSnapshots(t *testing.T) {
	fixture := newResidentMoveScratchTestExchange(t)
	const residentCount = 16
	residents := make([]*Resident, residentCount)
	for i := range residents {
		residents[i] = fixture.addResident(4)
	}
	dependencies := &exchangeMoveDependencies{exchange: fixture.exchange}
	var wait sync.WaitGroup
	stop := make(chan struct{})
	wait.Go(func() {
		extra := residentMoveScratchTestTransport(6)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			resident := residents[i%residentCount]
			func() {
				resident.stateLock.Lock()
				defer resident.stateLock.Unlock()
				if resident.transports[extra] {
					delete(resident.transports, extra)
				} else {
					resident.transports[extra] = true
				}
			}()
		}
	})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for range 100 {
				candidates := dependencies.MoveCandidates()
				if len(candidates) != residentCount {
					t.Errorf("a snapshot has %d candidates, want %d", len(candidates), residentCount)
					return
				}
				for _, candidate := range candidates {
					if !candidate.Ipv4 || !candidate.DirectCarrier {
						t.Errorf("candidate %s lost its IPv4 H1 transport: %+v", candidate.ClientId, candidate)
						return
					}
				}
			}
		})
	}
	readers.Wait()
	close(stop)
	wait.Wait()
}

// A tick's snapshot of 10,000 residents, as the mover takes it.
func BenchmarkExchangeMoveCandidates(b *testing.B) {
	fixture := newResidentMoveScratchTestExchange(b)
	for i := range 10_000 {
		if i%2 == 0 {
			fixture.addResident(4)
		} else {
			fixture.addResident(4, 6)
		}
	}
	dependencies := &exchangeMoveDependencies{exchange: fixture.exchange}
	dependencies.MoveCandidates()
	b.ReportAllocs()
	for b.Loop() {
		dependencies.MoveCandidates()
	}
}
