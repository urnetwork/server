//go:build sidecar_pending

package connect

// The admission of computers with `ur` alone at the exchange (DESIGN.md 20.7, 20.8; owner
// decision 1515): nominations of a network's sidecar clients that run together never admit
// more than its plan's devices, however they interleave, and the connected sidecar set
// counts those admitted and refuses nobody. The owner row is MG0's, so these run under -tags
// sidecar_pending, through .stack/server-test.sh.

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
func testingSidecarAdmissionExchange(t testing.TB, ctx context.Context) *Exchange {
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

// count top-level clients of a new network, each a declared sidecar's own client.
func testingSidecarAdmissionClients(t testing.TB, ctx context.Context, count int) (server.Id, []server.Id) {
	t.Helper()
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("admission%s", networkId), server.NewId())
	clientIds := []server.Id{}
	for range count {
		clientId := server.NewId()
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_client_owner (client_id, admin_refused, strict_exp, declares_no_egress)
					VALUES ($1, true, true, true)
				`,
				clientId,
			))
		})
		clientIds = append(clientIds, clientId)
	}
	model.Testing_ClearNetworkPeersEnabledCache()
	return networkId, clientIds
}

// The e2e case's shape at the exchange: twelve computers with `ur` alone of one network
// nominate at once against a limit of three. Exactly three are nominated and counted, and
// each other one is refused as over the limit, and is in neither count. The gate counts and
// adds in one step: a connection registers only at its announce or its resident's poll, long
// after all twelve have asked. A smaller number for sidecar_clients refuses none of the three.
func TestExchangeSidecarClientNominationsNeverPastLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		limit := 3
		count := 12
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(limit, limit)()
		defer model.Testing_SetEnforceSidecarLimits(true)()
		defer model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{"sidecar_clients": 1})()
		model.Testing_ForgetSidecarClientMarks()
		exchange := testingSidecarAdmissionExchange(t, ctx)
		networkId, clientIds := testingSidecarAdmissionClients(t, ctx, count)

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
		for index, ok := range nominated {
			if ok {
				nominatedCount += 1
			}
			connect.AssertEqual(t, limited[index], !ok)
		}
		connect.AssertEqual(t, nominatedCount, limit)
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), limit)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(limit))
	})
}

// A nomination that fails after its gates added the client releases what each added: here the
// client's resident record already names the same instance, so NominateResident refuses,
// and the network's one place is free again for the next computer.
func TestExchangeSidecarClientFailedNominationReleasesItsEntry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceSidecarLimits(true)()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		model.Testing_ForgetSidecarClientMarks()
		exchange := testingSidecarAdmissionExchange(t, ctx)
		networkId, clientIds := testingSidecarAdmissionClients(t, ctx, 2)

		instanceId := server.NewId()
		standing := &model.NetworkClientResident{
			ClientId:        clientIds[0],
			InstanceId:      instanceId,
			ResidentId:      server.NewId(),
			ResidentHost:    "127.0.0.1",
			ResidentService: "connect",
			ResidentBlock:   "sidecar-admission",
		}
		if !model.NominateResident(ctx, nil, standing, exchange.settings.ExchangeResidentTtl) {
			t.Fatal("the standing resident record was not written")
		}
		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[0], instanceId, nil), false)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(0))
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 0)

		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[1], server.NewId(), nil), true)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(1))
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
	})
}

// A resident's poll, while it holds a transport: an entry lost while its last write was
// live and one that lapsed are each put back, however many are connected and whatever number
// a file gives sidecar_clients, and the poll answers true, so the resident stays.
func TestResidentPollPutsBackALostAndALapsedSidecarEntry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceSidecarLimits(true)()
		defer model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{"sidecar_clients": 1})()
		model.Testing_ForgetSidecarClientMarks()
		settings := DefaultExchangeSettingsWithBufferSize(4)
		networkId, clientIds := testingSidecarAdmissionClients(t, ctx, 1)
		occupant := server.NewId()

		poll := func(heldExpiryMs int64) (bool, int64) {
			resident := newResidentCallbackLifecycleFixture(t, ctx, settings)
			resident.clientId, resident.residentId, resident.instanceId = clientIds[0], server.NewId(), server.NewId()
			resident.sidecarCountNetworkId = &networkId
			resident.sidecarCountExpiryMs.Store(heldExpiryMs)
			send, receive, detach, err := resident.AddTransport()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				detach()
				if err := resident.CloseAndWait(context.Background()); err != nil {
					t.Error(err)
				}
				returnQueuedPooledMessages(send)
				returnQueuedPooledMessages(receive)
			}()
			nominee := &model.NetworkClientResident{
				ClientId:        resident.clientId,
				InstanceId:      resident.instanceId,
				ResidentId:      resident.residentId,
				ResidentHost:    "127.0.0.1",
				ResidentService: "connect",
				ResidentBlock:   "sidecar-admission",
			}
			if !model.NominateResident(ctx, nil, nominee, settings.ExchangeResidentTtl) {
				t.Fatal("resident nomination failed")
			}
			held := resident.exchange.refreshResidentRegistration(resident)
			model.RemoveResidentForClient(ctx, resident.clientId, resident.residentId)
			return held, resident.sidecarCountExpiryMs.Load()
		}

		// lost while live, another in the set: put back
		model.Testing_AddNetworkSidecarClient(ctx, networkId, occupant, time.Hour)
		held, expiryMs := poll(server.NowUtc().Add(time.Hour).UnixMilli())
		connect.AssertEqual(t, held, true)
		connect.AssertEqual(t, server.NowUtc().UnixMilli() < expiryMs, true)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(2))

		// lapsed, another in the set: put back
		model.RemoveNetworkSidecarClient(ctx, networkId, clientIds[0], expiryMs)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(1))
		held, expiryMs = poll(server.NowUtc().Add(-time.Second).UnixMilli())
		connect.AssertEqual(t, held, true)
		connect.AssertEqual(t, server.NowUtc().UnixMilli() < expiryMs, true)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(2))

		// lapsed, the set gone: put back
		server.Redis(ctx, func(r server.RedisClient) {
			r.Del(ctx, fmt.Sprintf("{sq_%s}connected_sidecar", networkId))
		})
		held, expiryMs = poll(server.NowUtc().Add(-time.Second).UnixMilli())
		connect.AssertEqual(t, held, true)
		connect.AssertEqual(t, server.NowUtc().UnixMilli() < expiryMs, true)
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(1))
	})
}

// A resident replaced by a newer nomination of its client, as a reconnect replaces one,
// keeps the client's entry through its cleanup: the newer gate kept the entry at a later
// expiry, and the replaced resident's close removes only the entry its own last write
// left. The network's one place stays the client's the same way, and a further computer is
// still refused, where a close's removal by client id would let it in.
func TestExchangeReplacedSidecarResidentKeepsItsSuccessorsEntry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceSidecarLimits(true)()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		model.Testing_ForgetSidecarClientMarks()
		exchange := testingSidecarAdmissionExchange(t, ctx)
		networkId, clientIds := testingSidecarAdmissionClients(t, ctx, 2)
		cleaned := make(chan *Resident, 4)
		exchange.afterResidentCleanupForTest = func(resident *Resident) {
			cleaned <- resident
		}

		instanceId := server.NewId()
		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[0], instanceId, nil), true)
		replaced := exchange.testingResident(clientIds[0])
		if replaced == nil {
			t.Fatal("the first resident was not published")
		}
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(1))

		connect.AssertEqual(t, exchange.NominateLocalResident(clientIds[0], instanceId, &replaced.residentId), true)
		select {
		case resident := <-cleaned:
			if resident != replaced {
				t.Fatal("a resident other than the replaced one was cleaned up")
			}
		case <-time.After(exchange.settings.ExchangeResidentTtl):
			t.Fatal("the replaced resident was never cleaned up")
		}
		connect.AssertEqual(t, model.GetNetworkSidecarConnectedCount(ctx, networkId), int64(1))
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
		nominated, limited, _ := exchange.nominateLocalResident(ctx, clientIds[1], server.NewId(), nil, residentNominationArgs{})
		connect.AssertEqual(t, nominated, false)
		connect.AssertEqual(t, limited, true)
	})
}
