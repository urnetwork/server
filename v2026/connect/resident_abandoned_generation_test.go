// A resident generation can be advertised by its record and still never be
// installed: a nomination that won the reservation is abandoned when the
// transport that asked for it leaves before its resident is published, a
// retired resident's record outlives its map entry, and a move arrival can lose
// to a sibling transport's reservation. A connecting client opens several h1
// connections at once and closes all but one within milliseconds, so the
// transport that wins a reservation is often one that is about to close. These
// controls force each of those orderings with the exchange's test hooks, a
// synthetic Redis command transport (resident_move_arrival_test.go) and no
// sockets, and check that the client's other transports are neither held nor
// routed to a generation that can no longer serve them.
package connect

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A sibling transport that read the reservation of a nomination in flight
// waits for it on its accepted exchange handshake. When that nomination is
// abandoned, the generation can never be installed: the abandonment itself
// wakes the handshake, which is refused, so the sibling re-reads the record
// and nominates at once instead of being held for ExchangeResidentWaitTimeout
// with the client left without a resident. Nothing else wakes the handshake
// here, so an abandonment that only stopped counting the generation as in
// flight, without waking its waiters, still holds it.
func TestExchangeRefusesTheHandshakeOfAnAbandonedNomination(t *testing.T) {
	fixture := newResidentMoveArrivalFixture(t)
	exchange := fixture.exchange
	// neither backstop of the wait ends a held handshake during the test
	exchange.settings.ExchangeResidentWaitTimeout = time.Hour
	exchange.settings.ExchangeResidentPollTimeout = time.Hour

	// the nominating transport replaces the client's stale record, as a
	// reconnect does, and its construction holds once the reservation is
	// written and before its resident is published
	clientId, instanceId := fixture.current.ClientId, fixture.current.InstanceId
	constructing := make(chan *Resident, 1)
	releaseConstructionChannel := make(chan struct{})
	releaseConstruction := sync.OnceFunc(func() { close(releaseConstructionChannel) })
	defer releaseConstruction()
	exchange.beforeResidentProfileForTest = func(resident *Resident) {
		constructing <- resident
		select {
		case <-releaseConstructionChannel:
		case <-fixture.ctx.Done():
		}
	}
	// each entry of an accepted handshake into the missing-resident wait
	waitEntries := make(chan struct{}, 8)
	exchange.afterResidentMissingForTest = func() {
		select {
		case waitEntries <- struct{}{}:
		default:
		}
	}

	callerCtx, cancelCaller := context.WithCancel(fixture.ctx)
	defer cancelCaller()
	nominated := make(chan bool, 1)
	go func() {
		nominated <- exchange.NominateLocalResidentWithContext(callerCtx, clientId, instanceId, &fixture.current.ResidentId)
	}()
	var reserved *Resident
	select {
	case reserved = <-constructing:
	case <-fixture.ctx.Done():
		t.Fatal("the nomination did not reach its construction")
	}
	record := model.GetResidentForClient(fixture.ctx, clientId, 0)
	if record == nil || record.ResidentId != reserved.residentId || exchange.localResident(clientId) != nil {
		t.Fatal("the held nomination is not between its reservation and its publication")
	}

	// the sibling read the reservation and dials its exchange
	peerConn, exchangeConn := net.Pipe()
	defer peerConn.Close()
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		exchange.handleExchangeConnection(exchangeConn)
	}()
	header := &ExchangeHeader{
		Version:    1,
		ClientId:   clientId,
		ResidentId: reserved.residentId,
		Op:         ExchangeOpTransport,
	}
	if err := NewDefaultExchangeBuffer(exchange.settings).WriteHeader(fixture.ctx, peerConn, header); err != nil {
		t.Fatal(err)
	}
	select {
	case <-waitEntries:
	case <-handlerDone:
		t.Fatal("the handshake for a nomination in flight did not wait for it")
	case <-fixture.ctx.Done():
		t.Fatal("the handshake did not reach the missing-resident wait")
	}
	// the change notification the held handshake waits on
	var residentChanged chan struct{}
	func() {
		exchange.stateLock.Lock()
		defer exchange.stateLock.Unlock()
		residentChanged = exchange.residentChanges[clientId]
	}()
	if residentChanged == nil {
		t.Fatal("the held handshake waits on no change notification")
	}

	// the nominating transport leaves before its resident is published
	cancelCaller()
	releaseConstruction()
	select {
	case ok := <-nominated:
		if ok {
			t.Fatal("an abandoned nomination installed its resident")
		}
	case <-fixture.ctx.Done():
		t.Fatal("the abandoned nomination did not return")
	}

	// the abandonment has returned, and it alone must have woken the held
	// handshake: unwoken, the handshake is held for ExchangeResidentWaitTimeout
	select {
	case <-residentChanged:
	default:
		t.Fatal("the abandoned nomination did not wake the handshake held for it")
	}
	select {
	case <-handlerDone:
	case <-waitEntries:
		t.Fatal("the handshake for an abandoned nomination waited again")
	case <-fixture.ctx.Done():
		t.Fatal("the woken handshake for an abandoned nomination did not end")
	}
	// the sibling reads the end of the handshake, not an echoed header
	if _, err := NewReceiveOnlyExchangeBuffer(exchange.settings).ReadHeader(fixture.ctx, peerConn); err == nil {
		t.Fatal("the handshake for an abandoned nomination was answered")
	}
}

// A generation neither installed nor in flight here can never be installed:
// its resident retired before its record was removed, its nomination was
// abandoned, or another process wrote it. Its handshake is refused without
// entering the wait, as a handshake for a superseded generation already is.
func TestExchangeRefusesAResidentGenerationNotInFlightWithoutWaiting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	exchangeCtx, exchangeCancel := context.WithCancel(ctx)
	defer exchangeCancel()
	settings := DefaultExchangeSettings()
	settings.ExchangeResidentWaitTimeout = time.Hour
	settings.ExchangeResidentPollTimeout = time.Hour
	settings.ExchangeReadHeaderTimeout = time.Second
	settings.ExchangeWriteHeaderTimeout = time.Second

	waitEntered := make(chan struct{})
	var waitEnteredOnce sync.Once
	exchange := &Exchange{
		ctx:             exchangeCtx,
		cancel:          exchangeCancel,
		settings:        settings,
		residents:       map[server.Id]*Resident{},
		residentChanges: map[server.Id]chan struct{}{},
		connections:     map[server.Id]map[server.Id]context.CancelFunc{},
		afterResidentMissingForTest: func() {
			waitEnteredOnce.Do(func() { close(waitEntered) })
		},
	}

	peerConn, exchangeConn := net.Pipe()
	defer peerConn.Close()
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		exchange.handleExchangeConnection(exchangeConn)
	}()
	header := &ExchangeHeader{
		Version:    1,
		ClientId:   server.NewId(),
		ResidentId: server.NewId(),
		Op:         ExchangeOpTransport,
	}
	if err := NewDefaultExchangeBuffer(settings).WriteHeader(ctx, peerConn, header); err != nil {
		t.Fatal(err)
	}
	select {
	case <-handlerDone:
	case <-waitEntered:
		t.Fatal("a generation not in flight entered the missing-resident wait")
	case <-ctx.Done():
		t.Fatal("the handshake for a generation not in flight neither ended nor waited")
	}
}

// A transport arriving by a move whose takeover matched the intent but missed,
// because a sibling transport's reservation replaced the record between this
// transport's read and its own reservation, routes by the record as it is
// now: to the sibling's generation. Forwarding to the moved resident the
// record no longer names would keep it from the sibling's resident, and from
// the intent once an abandoned sibling puts the moved resident's record back.
func TestResidentTransportRoutesByTheCurrentRecordAfterAMissedTakeover(t *testing.T) {
	fixture := newResidentMoveArrivalFixture(t)
	fixture.publish(t, fixture.intent)
	exchange := fixture.exchange
	clientId, instanceId := fixture.current.ClientId, fixture.current.InstanceId

	// the moved resident as this transport reads it, and the sibling's
	// reservation of the same instance on this exchange
	moved := *fixture.current
	moved.ResidentInternalPorts = []int{1}
	sibling := model.NetworkClientResident{
		ClientId:              clientId,
		InstanceId:            instanceId,
		ResidentId:            server.NewId(),
		ResidentHost:          exchange.host,
		ResidentService:       "connect",
		ResidentBlock:         "synthetic",
		ResidentInternalPorts: []int{2},
	}
	var siblingBytes bytes.Buffer
	if err := gob.NewEncoder(&siblingBytes).Encode(&sibling); err != nil {
		t.Fatal(err)
	}
	// the sibling's reservation lands right after this transport's first read
	lookupCount := 0
	lookup := func(context.Context, server.Id, server.Id, time.Duration) *model.NetworkClientResident {
		lookupCount += 1
		if lookupCount == 1 {
			fixture.redis.stateLock.Lock()
			fixture.redis.valueKVs[fmt.Sprintf("ncr_%s", clientId)] = siblingBytes.String()
			fixture.redis.stateLock.Unlock()
			current := moved
			return &current
		}
		current := sibling
		return &current
	}

	transport := NewResidentTransport(fixture.ctx, exchange, clientId, instanceId)
	dialedAddresses := make(chan string, 1)
	exchange.settings.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		select {
		case dialedAddresses <- address:
		default:
		}
		// one routing decision is the test; the transport stops here
		transport.Cancel()
		return nil, errors.New("synthetic exchange dial")
	}
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		transport.runWithResidentLookup(lookup)
	}()
	var dialedAddress string
	select {
	case dialedAddress = <-dialedAddresses:
	case <-fixture.ctx.Done():
		t.Fatal("the transport did not route after its takeover")
	}
	select {
	case <-runDone:
	case <-fixture.ctx.Done():
		t.Fatal("the transport did not stop")
	}

	if siblingAddress := fmt.Sprintf("%s:%d", sibling.ResidentHost, sibling.ResidentInternalPorts[0]); dialedAddress != siblingAddress {
		t.Fatalf("after its takeover missed, the transport routed to %s, the moved resident, not to the sibling's generation at %s", dialedAddress, siblingAddress)
	}
	// the missed takeover consumed nothing: the sibling may still need it
	fixture.requireIntent(t, fixture.intent)
	if exchange.localResident(clientId) != nil {
		t.Fatal("a missed takeover installed a resident")
	}
}

// A transport arriving by a move whose takeover a sibling transport's arrival
// held, and that re-reads the record only after the sibling was abandoned and
// its cleanup put the moved resident's record back, takes over by the intent
// the cleanup kept. Routed by that record, it forwards to the moved resident
// for as long as the moved resident serves: nothing retries an advisory move,
// and the client stays on its source.
func TestResidentTransportTakesOverAfterTheArrivalThatHeldItWasAbandoned(t *testing.T) {
	fixture := newResidentMoveArrivalFixture(t)
	fixture.publish(t, fixture.intent)
	exchange := fixture.exchange
	clientId, instanceId := fixture.current.ClientId, fixture.current.InstanceId
	// both the moved resident and a resident of this exchange are routable
	exchange.hostToServicePorts = map[int]int{2: 2}
	moved := fixture.writeRoutableRecord(t)

	// the sibling's construction holds once its reservation is written; any
	// later construction passes
	siblingReserved := make(chan struct{})
	releaseSiblingChannel := make(chan struct{})
	releaseSibling := sync.OnceFunc(func() { close(releaseSiblingChannel) })
	defer releaseSibling()
	var holdSiblingOnce sync.Once
	exchange.beforeResidentProfileForTest = func(resident *Resident) {
		holds := false
		holdSiblingOnce.Do(func() { holds = true })
		if !holds {
			return
		}
		close(siblingReserved)
		select {
		case <-releaseSiblingChannel:
		case <-fixture.ctx.Done():
		}
	}
	siblingCtx, cancelSibling := context.WithCancel(fixture.ctx)
	defer cancelSibling()
	siblingArrived := make(chan bool, 1)

	// this transport reads the moved resident's record before the sibling's
	// reservation, and reads it again only after the sibling's cleanup
	lookupCount := 0
	lookup := func(ctx context.Context, clientId server.Id, instanceId server.Id, ttl time.Duration) *model.NetworkClientResident {
		lookupCount += 1
		switch lookupCount {
		case 1:
			current := model.GetResidentForClientWithInstance(ctx, clientId, instanceId, ttl)
			go func() {
				siblingArrived <- exchange.takeOverMovedResident(siblingCtx, clientId, instanceId, current, false)
			}()
			select {
			case <-siblingReserved:
			case <-fixture.ctx.Done():
			}
			return current
		case 2:
			// the sibling leaves before its resident is published
			cancelSibling()
			releaseSibling()
			select {
			case arrived := <-siblingArrived:
				if arrived {
					t.Error("the abandoned sibling arrived")
				}
			case <-fixture.ctx.Done():
			}
		}
		return model.GetResidentForClientWithInstance(ctx, clientId, instanceId, ttl)
	}

	transport := NewResidentTransport(fixture.ctx, exchange, clientId, instanceId)
	dialedAddresses := make(chan string, 1)
	exchange.settings.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		select {
		case dialedAddresses <- address:
		default:
		}
		// one routing decision is the test; the transport stops here
		transport.Cancel()
		return nil, errors.New("synthetic exchange dial")
	}
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		transport.runWithResidentLookup(lookup)
	}()
	var dialedAddress string
	select {
	case dialedAddress = <-dialedAddresses:
	case <-fixture.ctx.Done():
		t.Fatal("the transport did not route")
	}
	select {
	case <-runDone:
	case <-fixture.ctx.Done():
		t.Fatal("the transport did not stop")
	}
	if lookupCount < 2 {
		t.Fatal("the transport routed before the sibling's cleanup")
	}

	if movedAddress := fmt.Sprintf("%s:%d", moved.ResidentHost, moved.ResidentInternalPorts[0]); dialedAddress == movedAddress {
		t.Fatalf("after the arrival that held its takeover was abandoned, the transport forwarded to the moved resident at %s instead of taking over", dialedAddress)
	}
	if localAddress := fmt.Sprintf("%s:%d", exchange.host, 2); dialedAddress != localAddress {
		t.Fatalf("the transport routed to %s, not to its own resident at %s", dialedAddress, localAddress)
	}
	resident := exchange.localResident(clientId)
	if resident == nil || resident.IsDone() || resident.arrivedMoveId != fixture.intent.MoveId {
		t.Fatal("the transport did not take over by the intent the abandoned sibling kept")
	}
	fixture.requireIntent(t, nil)
	if fixture.redis.restores != 1 {
		t.Fatalf("the abandoned sibling restored %d records, want the one it replaced", fixture.redis.restores)
	}
}

// The transport's nomination reads the moved resident's record, and a
// sibling's arrival reserves the record before the transport's compare-and-set
// (the expiry read is the one command between them). The sibling is then
// abandoned and puts the record back. The transport's takeover was held, not
// refused, and it takes over by the intent when it tries again.
func TestResidentTransportTakesOverAfterItsCompareAndSetLostToAnAbandonedArrival(t *testing.T) {
	fixture := newResidentMoveArrivalFixture(t)
	fixture.publish(t, fixture.intent)
	exchange := fixture.exchange
	clientId, instanceId := fixture.current.ClientId, fixture.current.InstanceId
	exchange.hostToServicePorts = map[int]int{2: 2}
	moved := fixture.writeRoutableRecord(t)

	// the sibling's construction holds once its reservation is written; any
	// later construction passes
	siblingReserved := make(chan struct{})
	releaseSiblingChannel := make(chan struct{})
	releaseSibling := sync.OnceFunc(func() { close(releaseSiblingChannel) })
	defer releaseSibling()
	var holdSiblingOnce sync.Once
	exchange.beforeResidentProfileForTest = func(resident *Resident) {
		holds := false
		holdSiblingOnce.Do(func() { holds = true })
		if !holds {
			return
		}
		close(siblingReserved)
		select {
		case <-releaseSiblingChannel:
		case <-fixture.ctx.Done():
		}
	}
	siblingCtx, cancelSibling := context.WithCancel(fixture.ctx)
	defer cancelSibling()
	siblingArrived := make(chan bool, 1)
	// the sibling reserves at the transport's expiry read, after its read of
	// the record and before its compare-and-set
	var siblingStarted atomic.Bool
	fixture.redis.beforeCommand = func(ctx context.Context, command redis.Cmder) {
		if command.Name() != "pexpiretime" || !siblingStarted.CompareAndSwap(false, true) {
			return
		}
		current := moved
		go func() {
			siblingArrived <- exchange.takeOverMovedResident(siblingCtx, clientId, instanceId, &current, false)
		}()
		select {
		case <-siblingReserved:
		case <-fixture.ctx.Done():
		}
	}

	// the transport reads the record again only after the sibling's cleanup
	lookupCount := 0
	lookup := func(ctx context.Context, clientId server.Id, instanceId server.Id, ttl time.Duration) *model.NetworkClientResident {
		lookupCount += 1
		if lookupCount == 2 {
			// the sibling leaves before its resident is published
			cancelSibling()
			releaseSibling()
			select {
			case arrived := <-siblingArrived:
				if arrived {
					t.Error("the abandoned sibling arrived")
				}
			case <-fixture.ctx.Done():
			}
		}
		return model.GetResidentForClientWithInstance(ctx, clientId, instanceId, ttl)
	}

	transport := NewResidentTransport(fixture.ctx, exchange, clientId, instanceId)
	dialedAddresses := make(chan string, 1)
	exchange.settings.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
		select {
		case dialedAddresses <- address:
		default:
		}
		// one routing decision is the test; the transport stops here
		transport.Cancel()
		return nil, errors.New("synthetic exchange dial")
	}
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		transport.runWithResidentLookup(lookup)
	}()
	var dialedAddress string
	select {
	case dialedAddress = <-dialedAddresses:
	case <-fixture.ctx.Done():
		t.Fatal("the transport did not route")
	}
	select {
	case <-runDone:
	case <-fixture.ctx.Done():
		t.Fatal("the transport did not stop")
	}
	if !siblingStarted.Load() || lookupCount < 2 {
		t.Fatalf("the sibling did not reserve between the read and the compare-and-set: started=%t reads=%d", siblingStarted.Load(), lookupCount)
	}

	if movedAddress := fmt.Sprintf("%s:%d", moved.ResidentHost, moved.ResidentInternalPorts[0]); dialedAddress == movedAddress {
		t.Fatalf("after its compare-and-set lost to an abandoned arrival, the transport forwarded to the moved resident at %s instead of taking over", dialedAddress)
	}
	if localAddress := fmt.Sprintf("%s:%d", exchange.host, 2); dialedAddress != localAddress {
		t.Fatalf("the transport routed to %s, not to its own resident at %s", dialedAddress, localAddress)
	}
	resident := exchange.localResident(clientId)
	if resident == nil || resident.IsDone() || resident.arrivedMoveId != fixture.intent.MoveId {
		t.Fatal("the transport did not take over by the intent the abandoned sibling kept")
	}
	fixture.requireIntent(t, nil)
	if fixture.redis.restores != 1 {
		t.Fatalf("the abandoned sibling restored %d records, want the one it replaced", fixture.redis.restores)
	}
}
