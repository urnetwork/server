package connect

// concurrent_clients' admission at the exchange (QD-1480): nominations of one network that run
// together never admit more than its limit, however they interleave; a nomination that fails
// after its gate frees its slot; a replaced resident keeps its successor's hold; a resident
// whose client never registered frees its slot as it closes; and its heartbeat's registration
// takes the hold over, so the client counts once. DB-backed (postgres + redis): run through
// .stack/server-test.sh.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// An exchange of its own, with no listener, whose nominations build residents in process.
func testingPeerAdmissionExchange(t testing.TB, ctx context.Context) *Exchange {
	t.Helper()
	exchangeSettings := DefaultExchangeSettings()
	exchangeSettings.KeyEventDelivery.Enabled = false
	exchange := NewExchange(
		ctx,
		"host0",
		"test",
		"test",
		map[int]int{},
		map[string]string{"host0": "127.0.0.1"},
		exchangeSettings,
	)
	endExchangeBeforeTeardown(t, exchange)
	return exchange
}

// count top-level device clients of a new network, with its peers on.
func testingPeerAdmissionClients(t testing.TB, ctx context.Context, count int) (server.Id, []server.Id) {
	t.Helper()
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("peeradmission%s", networkId), server.NewId())
	clientIds := []server.Id{}
	for range count {
		clientId := server.NewId()
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
		clientIds = append(clientIds, clientId)
	}
	model.Testing_ClearNetworkPeersEnabledCache()
	return networkId, clientIds
}

// The resident the exchange holds for clientId, nil for none.
func testingPeerAdmissionResident(exchange *Exchange, clientId server.Id) *Resident {
	exchange.stateLock.Lock()
	defer exchange.stateLock.Unlock()
	return exchange.residents[clientId]
}

// Waits for the cleanup of the resident, which the test's hook sends, failing past the
// exchange's resident ttl.
func testingPeerAdmissionCleanup(t testing.TB, exchange *Exchange, cleaned <-chan *Resident, resident *Resident) {
	t.Helper()
	select {
	case cleanedResident := <-cleaned:
		if cleanedResident != resident {
			t.Fatal("a resident other than the closed one was cleaned up")
		}
	case <-time.After(exchange.settings.ExchangeResidentTtl):
		t.Fatal("the resident was never cleaned up")
	}
}

// Twelve devices of one network nominate at once against a limit of three. Exactly three are
// nominated and counted, and each other one is refused for the limit. Before the gate
// counted and added in one step, every nomination here passed: each read the count before
// any of them was in it, since a connection was counted only from its announce or its
// resident's poll. Run it under -race.
func TestExchangeConcurrentClientNominationsNeverPastLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		limit := 3
		count := 12
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(limit, limit)()
		exchange := testingPeerAdmissionExchange(t, ctx)
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, count)

		nominated := make([]bool, count)
		limited := make([]bool, count)
		start := make(chan struct{})
		var group sync.WaitGroup
		for index, clientId := range clientIds {
			group.Go(func() {
				<-start
				nominated[index], limited[index], _ = exchange.nominateLocalResident(ctx, clientId, server.NewId(), nil, residentNominationArgs{})
			})
		}
		close(start)
		group.Wait()

		nominatedCount := 0
		for index := range clientIds {
			if nominated[index] {
				nominatedCount += 1
			} else {
				connect.AssertEqual(t, limited[index], true)
			}
		}
		connect.AssertEqual(t, nominatedCount, limit)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), limit)
	})
}

// A nomination that fails after its gate added the client's hold releases it: here the
// client's resident record already names the same instance, so NominateResident refuses, and
// the network's one slot is free again for the next client.
func TestExchangeConcurrentClientFailedNominationReleasesItsHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		exchange := testingPeerAdmissionExchange(t, ctx)
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 2)

		instanceId := server.NewId()
		standing := &model.NetworkClientResident{
			ClientId:        clientIds[0],
			InstanceId:      instanceId,
			ResidentId:      server.NewId(),
			ResidentHost:    "127.0.0.1",
			ResidentService: "connect",
			ResidentBlock:   "peer-admission",
		}
		if !model.NominateResident(ctx, nil, standing, exchange.settings.ExchangeResidentTtl) {
			t.Fatal("the standing resident record was not written")
		}
		nominated, limited, _ := exchange.nominateLocalResident(ctx, clientIds[0], instanceId, nil, residentNominationArgs{})
		connect.AssertEqual(t, nominated, false)
		connect.AssertEqual(t, limited, false)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 0)

		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[1], server.NewId(), nil), true)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
	})
}

// A resident replaced by a newer nomination of its client, as a reconnect replaces one,
// keeps the client's hold through its cleanup: the newer gate kept the hold at a later
// expiry, and the replaced resident's close removes only the hold its own gate left. The
// network's one slot stays the client's, and a further client is still refused.
func TestExchangeReplacedResidentKeepsItsSuccessorsHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		exchange := testingPeerAdmissionExchange(t, ctx)
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 2)
		cleaned := make(chan *Resident, 4)
		exchange.afterResidentCleanupForTest = func(resident *Resident) {
			cleaned <- resident
		}

		instanceId := server.NewId()
		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[0], instanceId, nil), true)
		replaced := testingPeerAdmissionResident(exchange, clientIds[0])
		if replaced == nil {
			t.Fatal("the first resident was not published")
		}
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 1)

		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[0], instanceId, &replaced.residentId), true)
		testingPeerAdmissionCleanup(t, exchange, cleaned, replaced)
		replacing := testingPeerAdmissionResident(exchange, clientIds[0])
		connect.AssertEqual(t, replaced.peerHoldExpiryMs < replacing.peerHoldExpiryMs, true)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
		nominated, limited, _ := exchange.nominateLocalResident(ctx, clientIds[1], server.NewId(), nil, residentNominationArgs{})
		connect.AssertEqual(t, nominated, false)
		connect.AssertEqual(t, limited, true)
	})
}

// A resident whose client never registered, as a connection gone in its announce window,
// frees the client's slot as it closes, and the next client connects.
func TestExchangeResidentCloseFreesAnUnregisteredClientsHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		exchange := testingPeerAdmissionExchange(t, ctx)
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 2)
		cleaned := make(chan *Resident, 4)
		exchange.afterResidentCleanupForTest = func(resident *Resident) {
			cleaned <- resident
		}

		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[0], server.NewId(), nil), true)
		resident := testingPeerAdmissionResident(exchange, clientIds[0])
		if resident == nil {
			t.Fatal("the resident was not published")
		}
		connect.AssertEqual(t, resident.peerHoldNetworkId != nil && 0 < resident.peerHoldExpiryMs, true)
		_, limited, _ := exchange.nominateLocalResident(ctx, clientIds[1], server.NewId(), nil, residentNominationArgs{})
		connect.AssertEqual(t, limited, true)

		resident.Cancel()
		testingPeerAdmissionCleanup(t, exchange, cleaned, resident)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 0)
		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[1], server.NewId(), nil), true)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
	})
}

// The resident's heartbeat registers its client, which takes the gate's hold over: the
// client is listed and counts once, its hold gone, and the network's one slot stays its own.
// Its close then removes the registration, and the slot is free.
func TestResidentHeartbeatRegistrationTakesOverTheHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		exchange := testingPeerAdmissionExchange(t, ctx)
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 2)
		cleaned := make(chan *Resident, 4)
		exchange.afterResidentCleanupForTest = func(resident *Resident) {
			cleaned <- resident
		}

		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[0], server.NewId(), nil), true)
		resident := testingPeerAdmissionResident(exchange, clientIds[0])
		if resident == nil {
			t.Fatal("the resident was not published")
		}
		send, receive, detach, err := resident.AddTransport()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			returnQueuedPooledMessages(send)
			returnQueuedPooledMessages(receive)
		}()

		if !exchange.refreshResidentRegistration(resident) {
			t.Fatal("the heartbeat dropped a current resident")
		}
		_, peers := model.GetNetworkPeers(ctx, networkId)
		connect.AssertEqual(t, len(peers), 1)
		connect.AssertEqual(t, model.GetNetworkConnectedCount(ctx, networkId), 1)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
		_, limited, _ := exchange.nominateLocalResident(ctx, clientIds[1], server.NewId(), nil, residentNominationArgs{})
		connect.AssertEqual(t, limited, true)

		detach()
		resident.Cancel()
		testingPeerAdmissionCleanup(t, exchange, cleaned, resident)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 0)
	})
}
