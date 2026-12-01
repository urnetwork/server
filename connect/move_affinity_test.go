// Affinity moves (move_affinity.go): who qualifies, in what order, which hosts
// may take them, and the mover's ticks over the fakes of move_test.go.
package connect

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"

	clientconnect "github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

const moveTestMiB = 1024 * 1024

// A capable resident on a direct carrier, active now, whose forwards
// delivered affinityByteCount of socketByteCount over sockets to host.
func (self *moveTestFixture) affinityCandidate(host string, affinityByteCount uint64, socketByteCount uint64) *MoveCandidate {
	candidate := self.idleCandidate()
	candidate.LastPayloadTime = self.now
	candidate.AffinityHost = host
	candidate.AffinityByteCount = affinityByteCount
	candidate.SocketByteCount = socketByteCount
	return candidate
}

func TestAffinityMoveIneligibility(t *testing.T) {
	settings := DefaultExchangeSettings()
	fixture := &moveTestFixture{now: moveTestNodeTime}
	eligible := func() *MoveCandidate {
		return fixture.affinityCandidate(moveTestCoolHost, 2*moveTestMiB, 2*moveTestMiB)
	}
	for _, c := range []struct {
		name   string
		change func(*MoveCandidate)
		want   string
	}{
		{name: "eligible", change: func(*MoveCandidate) {}, want: moveEligible},
		{name: "active is eligible", change: func(candidate *MoveCandidate) { candidate.LastPayloadTime = fixture.now }, want: moveEligible},
		{name: "young is eligible", change: func(candidate *MoveCandidate) { candidate.ResidentStartTime = fixture.now }, want: moveEligible},
		{name: "legacy", change: func(candidate *MoveCandidate) { candidate.MoveVersion = 0 }, want: moveIneligibleLegacy},
		{name: "dns carrier", change: func(candidate *MoveCandidate) { candidate.DirectCarrier = false }, want: moveIneligibleCarrier},
		{name: "streams", change: func(candidate *MoveCandidate) { candidate.OpenStreamCount = 1 }, want: moveIneligibleStreams},
		{name: "arrived by move", change: func(candidate *MoveCandidate) { candidate.ArrivedByMove = true }, want: moveIneligibleArrivedByMove},
		{name: "move outstanding", change: func(candidate *MoveCandidate) { candidate.MoveOutstanding = true }, want: moveIneligibleMoveOutstanding},
		{name: "provider", change: func(candidate *MoveCandidate) { candidate.ProvideIntent = true }, want: moveIneligibleProvider},
		{name: "no affinity host", change: func(candidate *MoveCandidate) { candidate.AffinityHost = "" }, want: moveIneligibleNoAffinity},
		{name: "small", change: func(candidate *MoveCandidate) {
			candidate.AffinityByteCount = moveTestMiB - 1
			candidate.SocketByteCount = moveTestMiB - 1
		}, want: moveIneligibleAffinitySmall},
		{name: "split over hosts", change: func(candidate *MoveCandidate) { candidate.SocketByteCount = 3 * moveTestMiB }, want: moveIneligibleAffinitySplit},
		{name: "share at the minimum", change: func(candidate *MoveCandidate) {
			candidate.AffinityByteCount = 4 * moveTestMiB
			candidate.SocketByteCount = 5 * moveTestMiB
		}, want: moveEligible},
	} {
		t.Run(c.name, func(t *testing.T) {
			candidate := eligible()
			c.change(candidate)
			if got := affinityMoveIneligibility(candidate, &settings.ExchangeMoverSettings); got != c.want {
				t.Fatalf("ineligibility = %q, want %q", got, c.want)
			}
		})
	}
}

// The most bytes first, ties by client id, at most count, the ineligible left
// out.
func TestAffinityMoveOrderTakesTheMostBytesFirst(t *testing.T) {
	settings := DefaultExchangeSettings()
	fixture := &moveTestFixture{now: moveTestNodeTime}
	small := fixture.affinityCandidate(moveTestCoolHost, 2*moveTestMiB, 2*moveTestMiB)
	large := fixture.affinityCandidate(moveTestCoolHost, 9*moveTestMiB, 9*moveTestMiB)
	middle := fixture.affinityCandidate(moveTestCoolHost, 5*moveTestMiB, 5*moveTestMiB)
	tieA := fixture.affinityCandidate(moveTestCoolHost, 3*moveTestMiB, 3*moveTestMiB)
	tieB := fixture.affinityCandidate(moveTestCoolHost, 3*moveTestMiB, 3*moveTestMiB)
	if tieB.ClientId.String() < tieA.ClientId.String() {
		tieA, tieB = tieB, tieA
	}
	provider := fixture.affinityCandidate(moveTestCoolHost, 20*moveTestMiB, 20*moveTestMiB)
	provider.ProvideIntent = true
	candidates := []*MoveCandidate{small, tieB, provider, large, tieA, middle}

	ordered := affinityMoveOrder(candidates, &settings.ExchangeMoverSettings, 4)
	want := []*MoveCandidate{large, middle, tieA, tieB}
	if !slices.Equal(ordered, want) {
		t.Fatalf("order = %v, want %v", ordered, want)
	}
	if got := affinityMoveOrder(candidates, &settings.ExchangeMoverSettings, 0); len(got) != 0 {
		t.Fatalf("count 0 ordered %d", len(got))
	}
}

// A host inside the band takes affinity moves up to the band's upper edge;
// balance targets stop at the mean.
func TestAffinityMoveTargetsReachTheBandEdge(t *testing.T) {
	// mean 50, band edge 55 per core, 10 cores each
	fleet := computeMoveFleetLoad([]*model.ConnectMoveLoad{
		moveTestLoad("own.example", "g1", 500, 10, 0.5),
		moveTestLoad("below-mean.example", "g1", 450, 10, 0.5),
		moveTestLoad("in-band.example", "g1", 530, 10, 0.5),
		moveTestLoad("above-band.example", "g1", 560, 10, 0.5),
		moveTestLoad("busy.example", "g1", 460, 10, 0.9),
	}, moveTestNodeTime, time.Minute, nil, nil)
	inventory := map[string]MoveInventoryHost{}
	for i, host := range []string{"own.example", "below-mean.example", "in-band.example", "above-band.example", "busy.example"} {
		inventory[host] = moveTestInventoryHost(netip.AddrFrom4([4]byte{192, 0, 2, byte(10 + i)}).String(), "")
	}
	targets := affinityMoveTargets(fleet, "own.example", 0.10, 0.75, inventory, moveTestNoBreaker)
	got := map[string]float64{}
	for _, target := range targets {
		got[target.host] = target.deficit
	}
	want := map[string]float64{"below-mean.example": 550 - 450, "in-band.example": 550 - 530}
	if len(got) != len(want) {
		t.Fatalf("targets = %v, want %v", got, want)
	}
	for host, room := range want {
		if deficit, ok := got[host]; !ok || deficit < room-1e-9 || room+1e-9 < deficit {
			t.Fatalf("targets = %v, want %v", got, want)
		}
	}
	balance := moveTargets(fleet, "own.example", 0.75, inventory, moveTestNoBreaker)
	if len(balance) != 1 || balance[0].host != "below-mean.example" {
		t.Fatalf("balance targets changed: %v", balance)
	}
}

// On a host the balance leaves alone, the clients whose forwards deliver most
// of their socket payload to one other host move there, as advisory moves,
// the most bytes first, active ones included. Each reserves the budget from
// this host to that one and starts the client's cooldown with its move id.
func TestMoverAffinityMovesClientsToTheirDestinationHost(t *testing.T) {
	// 500 and 500 residents on 10 cores each: both in the band, so the
	// balance has nothing to do
	fixture := newMoveTestFixture(t, 500, 500)
	first := fixture.affinityCandidate(moveTestCoolHost, 8*moveTestMiB, 8*moveTestMiB)
	second := fixture.affinityCandidate(moveTestCoolHost, 4*moveTestMiB, 4*moveTestMiB)
	provider := fixture.affinityCandidate(moveTestCoolHost, 30*moveTestMiB, 30*moveTestMiB)
	provider.ProvideIntent = true
	split := fixture.affinityCandidate(moveTestCoolHost, 2*moveTestMiB, 8*moveTestMiB)
	small := fixture.affinityCandidate(moveTestCoolHost, moveTestMiB/2, moveTestMiB/2)
	arrived := fixture.affinityCandidate(moveTestCoolHost, 16*moveTestMiB, 16*moveTestMiB)
	arrived.ArrivedByMove = true
	idle := fixture.idleCandidate()
	fixture.residents.candidates = append(fixture.residents.candidates, idle, small, second, provider, split, arrived, first)

	sentBefore := moveTestSent(moveKindAdvisory, moveTriggerAffinity, moveTestCoolHost)
	if outcome := fixture.mover.tick(); outcome != moverTickMoved {
		t.Fatalf("outcome = %s", outcome)
	}
	requests := fixture.executor.sentRequests()
	if len(requests) != 2 || requests[0].ClientId != first.ClientId || requests[1].ClientId != second.ClientId {
		t.Fatalf("moved %v, want the two eligible clients, the most bytes first", requests)
	}
	for _, request := range requests {
		if request.Kind != protocol.ResidentMoveKind_ResidentMoveKindAdvisory || request.TargetHost != moveTestCoolHost {
			t.Errorf("request %+v", request)
		}
		if !slices.Equal(request.Targets, []netip.Addr{netip.MustParseAddr("192.0.2.20"), netip.MustParseAddr("2001:db8::20")}) {
			t.Errorf("targets = %v", request.Targets)
		}
		if fixture.store.cooldowns[request.ClientId] != request.MoveId ||
			fixture.store.cooldownTtls[request.ClientId] != fixture.settings.MoveClientCooldown {
			t.Errorf("client %s cooldown is not its move's", request.ClientId)
		}
	}
	if delta := moveTestSent(moveKindAdvisory, moveTriggerAffinity, moveTestCoolHost) - sentBefore; delta != 2 {
		t.Errorf("affinity moves sent counter rose %v", delta)
	}
	if len(fixture.store.reservations) != 2 || fixture.store.reservations[0].sourceHost != moveTestOwnHost ||
		fixture.store.reservations[0].targetHost != moveTestCoolHost {
		t.Errorf("reservations = %+v", fixture.store.reservations)
	}

	// the cooldown holds them on the next tick, and nothing else qualifies
	if outcome := fixture.mover.tick(); outcome != moverTickNoCandidate {
		t.Fatalf("second tick outcome = %s", outcome)
	}
	if len(fixture.executor.sentRequests()) != 2 {
		t.Fatal("a cooling client moved again")
	}
}

// A target takes affinity moves only while it has room below the band's upper
// edge, so affinity alone never makes it a balance source. A host past the
// edge is no target at all.
func TestMoverAffinityStopsAtTheBandEdge(t *testing.T) {
	// mean 55.25, band edge 60.775: cool at 60.5 has 2.75 residents of room
	fixture := newMoveTestFixture(t, 500, 605)
	for range 5 {
		fixture.residents.candidates = append(fixture.residents.candidates, fixture.affinityCandidate(moveTestCoolHost, 2*moveTestMiB, 2*moveTestMiB))
	}
	if outcome := fixture.mover.tick(); outcome != moverTickMoved {
		t.Fatalf("outcome = %s", outcome)
	}
	if sent := len(fixture.executor.sentRequests()); sent != 3 {
		t.Fatalf("sent %d moves into 2.75 residents of room, want 3", sent)
	}

	// cool past the edge: no target
	past := newMoveTestFixture(t, 500, 700)
	past.residents.candidates = append(past.residents.candidates, past.affinityCandidate(moveTestCoolHost, 2*moveTestMiB, 2*moveTestMiB))
	if outcome := past.mover.tick(); outcome != moverTickNoTarget {
		t.Fatalf("outcome past the edge = %s", outcome)
	}
	if len(past.executor.sentRequests()) != 0 {
		t.Fatal("moved onto a host past the band's edge")
	}
}

// A host above the band runs its balance moves, which take only idle residents;
// the active clients affinity would place stay until the host is in the band.
func TestMoverAffinityLeavesASourceHostToTheBalance(t *testing.T) {
	fixture := newMoveTestFixture(t, 1000, 200)
	idle := fixture.addIdleCandidates(3)
	active := fixture.affinityCandidate(moveTestCoolHost, 8*moveTestMiB, 8*moveTestMiB)
	fixture.residents.candidates = append(fixture.residents.candidates, active)
	affinityBefore := moveTestSent(moveKindAdvisory, moveTriggerAffinity, moveTestCoolHost)
	if outcome := fixture.mover.tick(); outcome != moverTickMoved {
		t.Fatalf("outcome = %s", outcome)
	}
	for _, request := range fixture.executor.sentRequests() {
		if request.ClientId == active.ClientId {
			t.Fatal("a source host moved an active client")
		}
		if !slices.ContainsFunc(idle, func(candidate *MoveCandidate) bool { return candidate.ClientId == request.ClientId }) {
			t.Errorf("moved %s, not an idle balance candidate", request.ClientId)
		}
	}
	if delta := moveTestSent(moveKindAdvisory, moveTriggerAffinity, moveTestCoolHost) - affinityBefore; delta != 0 {
		t.Errorf("a source host counted %v affinity moves", delta)
	}
}

// Dry run counts affinity moves as would-send and sends nothing; the setting
// turns them off, which leaves an in-band host in the band.
func TestMoverAffinityDryRunAndSetting(t *testing.T) {
	fixture := newMoveTestFixture(t, 500, 500)
	fixture.store.setControl(map[string]string{model.ConnectMoveControlFieldMode: "dry_run"})
	fixture.residents.candidates = append(fixture.residents.candidates, fixture.affinityCandidate(moveTestCoolHost, 2*moveTestMiB, 2*moveTestMiB))
	wouldBefore := moveTestWouldSend(moveKindAdvisory, moveTriggerAffinity, moveTestCoolHost)
	if outcome := fixture.mover.tick(); outcome != moverTickMoved {
		t.Fatalf("dry run outcome = %s", outcome)
	}
	if len(fixture.executor.sentRequests()) != 0 || len(fixture.store.cooldowns) != 0 {
		t.Fatal("dry run sent a move or started a cooldown")
	}
	if delta := moveTestWouldSend(moveKindAdvisory, moveTriggerAffinity, moveTestCoolHost) - wouldBefore; delta != 1 {
		t.Errorf("would-send rose %v", delta)
	}

	off := newMoveTestFixture(t, 500, 500)
	off.settings.EnableAffinityMoves = false
	off.residents.candidates = append(off.residents.candidates, off.affinityCandidate(moveTestCoolHost, 2*moveTestMiB, 2*moveTestMiB))
	if outcome := off.mover.tick(); outcome != moverTickInBand {
		t.Fatalf("outcome with affinity moves off = %s", outcome)
	}
}

// The snapshot reads what each forward delivered to sockets since the last
// snapshot, by the host it reached: the host that took the most, and the
// total, which counts payload whose host is no longer known.
func TestResidentMoveCandidateReadsForwardSocketPayloadByHost(t *testing.T) {
	forward := func(host string, byteCount uint64) *ResidentForward {
		forward := &ResidentForward{}
		if host != "" {
			forward.socketHost.Store(&host)
		}
		forward.socketByteCount.Store(byteCount)
		return forward
	}
	toB := forward("edge-b", 3*moveTestMiB)
	toC := forward("edge-c", moveTestMiB)
	inProcess := forward("", moveTestMiB/2)
	resident := &Resident{forwards: map[server.Id]*ResidentForward{
		server.NewId(): toB,
		server.NewId(): toC,
		server.NewId(): inProcess,
	}}
	candidate := resident.moveCandidate()
	if candidate.ForwardSocketTopHost != "edge-b" || candidate.ForwardSocketTopByteCount != 3*moveTestMiB ||
		candidate.ForwardSocketByteCount != 4*moveTestMiB+moveTestMiB/2 {
		t.Fatalf("first snapshot = %s %d of %d", candidate.ForwardSocketTopHost, candidate.ForwardSocketTopByteCount, candidate.ForwardSocketByteCount)
	}
	// only what was delivered since
	if candidate := resident.moveCandidate(); candidate.ForwardSocketByteCount != 0 || candidate.ForwardSocketTopHost != "" {
		t.Fatalf("a second snapshot read old bytes: %+v", candidate)
	}
	toC.socketByteCount.Add(2 * moveTestMiB)
	toB.socketByteCount.Add(moveTestMiB / 4)
	candidate = resident.moveCandidate()
	if candidate.ForwardSocketTopHost != "edge-c" || candidate.ForwardSocketTopByteCount != 2*moveTestMiB {
		t.Fatalf("third snapshot = %s %d", candidate.ForwardSocketTopHost, candidate.ForwardSocketTopByteCount)
	}
}

// The mover's candidate names the inventory host of the destination exchanges,
// as a resident record names them by WARP_HOST, with or without the services
// domain; never this process's host, which its forwards reach without the LAN,
// nor a host the inventory does not know.
func TestExchangeAffinityHostIsAnotherInventoryHost(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exchange := newResidentMoveTestExchange(ctx, t, "alpha-edge-0")
	dependencies := &exchangeMoveDependencies{exchange: exchange}
	for warpHost, want := range map[string]string{
		"alpha-edge-1":                   "alpha-edge-1",
		"alpha-edge-1.synthetic.example": "alpha-edge-1",
		"alpha-edge-0":                   "",
		exchange.host:                    "",
		"unknown-edge":                   "",
		"":                               "",
	} {
		if got := dependencies.affinityHost(warpHost); got != want {
			t.Errorf("affinity host of %q = %q, want %q", warpHost, got, want)
		}
	}
}

// A forward counts the payload it delivers to an exchange socket, and the
// host of the resident record it dialed, which the snapshot reads.
func TestResidentForwardCountsSocketPayloadForAffinity(t *testing.T) {
	warmForwardDemandPool()
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultExchangeSettingsWithBufferSize(4)
		settings.ForwardBufferSize = 4
		settings.ExchangePingTimeout = time.Hour
		settings.ExchangeReadTimeout = time.Hour
		settings.ExchangeReadHeaderTimeout = time.Minute
		settings.ExchangeWriteHeaderTimeout = time.Minute
		forward := NewResidentForward(context.Background(), &Exchange{settings: settings, host: "edge-a"}, server.NewId())

		const payload = "one forwarded packet"
		delivered := make(chan struct{})
		settings.DialContext = func(context.Context, string, string) (net.Conn, error) {
			local, remote := net.Pipe()
			go func() {
				defer close(delivered)
				defer remote.Close()
				buffer := NewDefaultExchangeBuffer(settings)
				header, err := buffer.ReadHeader(context.Background(), remote)
				if err != nil {
					t.Error(err)
					return
				}
				if err := buffer.WriteHeader(context.Background(), remote, header); err != nil {
					t.Error(err)
					return
				}
				message, err := buffer.ReadMessage(remote)
				if err != nil {
					t.Error(err)
					return
				}
				clientconnect.MessagePoolReturn(message)
			}()
			return local, nil
		}
		forward.send.sendForTest(clientconnect.MessagePoolCopy([]byte(payload)))
		done := make(chan struct{})
		go func() {
			defer close(done)
			forward.runWithResidentLookup(func(context.Context, server.Id, time.Duration) *model.NetworkClientResident {
				return &model.NetworkClientResident{ResidentId: server.NewId(), ResidentHost: "edge-b", ResidentInternalPorts: []int{1}}
			})
		}()
		<-delivered
		forward.Cancel()
		<-done
		synctest.Wait()

		host, byteCount := forward.takeSocketAffinity()
		if host != "edge-b" || byteCount != uint64(len(payload)) {
			t.Fatalf("affinity = %q %d, want edge-b %d", host, byteCount, len(payload))
		}
		if host, byteCount := forward.takeSocketAffinity(); byteCount != 0 {
			t.Fatalf("a second read took %q %d again", host, byteCount)
		}
	})
}
