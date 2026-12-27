package model

// concurrent_clients' gate counts and adds in one step (QD-1480): gates that run before any
// of their connections registers, one after another or all at once, never admit more than the
// limit; a client already counted passes at the limit; a failed connect's release frees its
// slot, and keeps a newer connection's hold; a registration takes the hold over, so a client
// counts once; and every exemption the gate had still holds. DB-backed (postgres + redis):
// run through .stack/server-test.sh.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// A network and count top-level device clients of it, none connected, with its peers on.
func testingPeerAdmissionClients(t testing.TB, ctx context.Context, count int) (server.Id, []server.Id) {
	t.Helper()
	networkId := server.NewId()
	Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("admission%s", networkId), server.NewId())
	clientIds := []server.Id{}
	for range count {
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
		clientIds = append(clientIds, clientId)
	}
	Testing_ClearNetworkPeersEnabledCache()
	return networkId, clientIds
}

// The client's score in the network's hosted proxy registry, its hold or its registration
// there, or 0 for none.
func testingPeerHoldScore(t testing.TB, ctx context.Context, networkId server.Id, clientId server.Id) (score int64) {
	t.Helper()
	server.Redis(ctx, func(r server.RedisClient) {
		value, err := r.ZScore(ctx, networkPeerConnectedProxyKey(networkId), string(clientId.Bytes())).Result()
		if err == server.RedisNil {
			return
		}
		if err != nil {
			panic(err)
		}
		score = int64(value)
	})
	return
}

// The root cause, in order: every gate runs before any of their connections registers, as
// nominations inside one announce window do. The gate used to read the count and write
// nothing, so all twelve passed here; it now adds each client it admits as it counts, so the
// fourth and every later one is refused, with the limit full and nothing added.
func TestNetworkPeerGatesBeforeAnyRegistrationNeverPassLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(3, 3)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 12)

		for index, clientId := range clientIds {
			admission := AdmitNetworkPeer(ctx, clientId, false, time.Hour)
			if index < 3 {
				connect.AssertEqual(t, admission.Admitted, true)
				connect.AssertEqual(t, admission.Added, true)
				connect.AssertEqual(t, admission.ConnectedCount, index)
				connect.AssertEqual(t, *admission.NetworkId, networkId)
			} else {
				connect.AssertEqual(t, admission.Admitted, false)
				connect.AssertEqual(t, admission.Added, false)
				connect.AssertEqual(t, admission.NetworkId == nil, true)
				connect.AssertEqual(t, admission.Limit, 3)
				connect.AssertEqual(t, admission.ConnectedCount, 3)
				connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, clientId), int64(0))
			}
		}
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 3)
		// the read-only gate decides the same, and writes nothing
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, clientIds[3], false), false)
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, clientIds[0], false), true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 3)
	})
}

// N+k gates of one network released together by one barrier, round after round on a fresh
// network, against a limit of N: each round admits exactly N, the network counts exactly N,
// and every refusal found the limit full. Run it under -race.
func TestNetworkPeerConcurrentGatesNeverPassLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		limit := 3
		count := 12
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(limit, limit)()

		for round := range 8 {
			networkId, clientIds := testingPeerAdmissionClients(t, ctx, count)
			admissions := make([]*NetworkPeerAdmission, len(clientIds))
			start := make(chan struct{})
			var group sync.WaitGroup
			for index, clientId := range clientIds {
				group.Go(func() {
					<-start
					admissions[index] = AdmitNetworkPeer(ctx, clientId, false, time.Hour)
				})
			}
			close(start)
			group.Wait()

			admitted := 0
			for _, admission := range admissions {
				if admission.Admitted {
					admitted += 1
					connect.AssertEqual(t, admission.Added, true)
				} else {
					connect.AssertEqual(t, admission.ConnectedCount, limit)
				}
			}
			if admitted != limit {
				t.Fatalf("round %d: %d of %d gates admitted against a limit of %d", round, admitted, count, limit)
			}
			connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), limit)
		}
	})
}

// A client already counted is no new connection and passes at the limit: a registered client
// with nothing written, a held one with its hold kept at the later expiry, and a hosted
// proxy's registration kept the same way; a new client is still refused.
func TestNetworkPeerGatePassesAReconnectAtTheLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(3, 3)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 4)
		registered, held, proxy, refused := clientIds[0], clientIds[1], clientIds[2], clientIds[3]

		registerTestPeer(t, ctx, networkId, registered)
		AddNetworkProxyPeer(ctx, networkId, proxy, time.Hour)
		heldAdmission := AdmitNetworkPeer(ctx, held, false, time.Hour)
		connect.AssertEqual(t, heldAdmission.Added, true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 3)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, refused, false, time.Hour).Admitted, false)

		// the registered client passes and holds nothing
		reconnect := AdmitNetworkPeer(ctx, registered, false, time.Hour)
		connect.AssertEqual(t, reconnect.Admitted, true)
		connect.AssertEqual(t, reconnect.Added, false)
		connect.AssertEqual(t, reconnect.NetworkId == nil, true)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, registered), int64(0))

		// the held client passes, its hold kept at the later expiry
		replacing := AdmitNetworkPeer(ctx, held, false, 2*time.Hour)
		connect.AssertEqual(t, replacing.Admitted, true)
		connect.AssertEqual(t, replacing.Added, false)
		connect.AssertEqual(t, heldAdmission.HoldExpiryMs < replacing.HoldExpiryMs, true)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, held), replacing.HoldExpiryMs)
		// a shorter one keeps the later expiry it holds
		shorter := AdmitNetworkPeer(ctx, held, false, time.Hour)
		connect.AssertEqual(t, shorter.Admitted && !shorter.Added, true)
		connect.AssertEqual(t, shorter.HoldExpiryMs, replacing.HoldExpiryMs)

		// a hosted proxy's re-nomination passes, its registration kept the same way
		proxyReconnect := AdmitNetworkPeer(ctx, proxy, false, 2*time.Hour)
		connect.AssertEqual(t, proxyReconnect.Admitted && !proxyReconnect.Added, true)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, proxy), proxyReconnect.HoldExpiryMs)

		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 3)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, refused, false, time.Hour).Admitted, false)
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, held, false), true)
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, refused, false), false)
	})
}

// A connect that fails after its gate releases the hold the gate added, and the slot is the
// next client's; a release keeps a hold a newer connection of the client wrote since; a
// re-nomination's admission, which added nothing, releases nothing; and two gates of one
// client in the same millisecond keep distinct expiries, so neither's removal takes the
// other's hold.
func TestNetworkPeerGateReleaseOfAFailedConnect(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 3)

		failed := AdmitNetworkPeer(ctx, clientIds[0], false, time.Hour)
		connect.AssertEqual(t, failed.Admitted && failed.Added, true)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientIds[1], false, time.Hour).Admitted, false)
		ReleaseNetworkPeerAdmission(ctx, failed)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 0)
		next := AdmitNetworkPeer(ctx, clientIds[1], false, time.Hour)
		connect.AssertEqual(t, next.Admitted && next.Added, true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 1)

		// a newer connection of the same client kept the hold at a later expiry: the
		// failed one's release leaves it, and the newer one's, which added nothing,
		// releases nothing
		renominated := AdmitNetworkPeer(ctx, clientIds[1], false, 2*time.Hour)
		connect.AssertEqual(t, renominated.Admitted && !renominated.Added, true)
		ReleaseNetworkPeerAdmission(ctx, next)
		ReleaseNetworkPeerAdmission(ctx, renominated)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
		RemoveNetworkPeerHold(ctx, networkId, clientIds[1], renominated.HoldExpiryMs)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 0)

		// two gates of one client on the same clock, as two transports of one client
		// nominate at once within a millisecond: the second keeps the hold a millisecond
		// later, so the first's removal, its nomination having lost, keeps the second's
		now := server.NowUtc()
		expiryMs := now.Add(time.Hour).UnixMilli()
		gate := func() []int64 {
			var values []int64
			server.Redis(ctx, func(r server.RedisClient) {
				var err error
				values, err = networkPeerAdmitScript.Run(
					ctx,
					r,
					networkPeerAdmitKeys(networkId),
					string(clientIds[2].Bytes()),
					now.UnixMilli(),
					now.UnixMilli()+1,
					1,
					expiryMs,
					int64(3600),
					providerIntentExemptBuildLimit,
					int64(64),
					0,
					int64(3600),
				).Int64Slice()
				if err != nil {
					panic(err)
				}
			})
			return values
		}
		first := gate()
		second := gate()
		connect.AssertEqual(t, first[0] == 1 && first[1] == 1 && first[2] == expiryMs, true)
		connect.AssertEqual(t, second[0] == 1 && second[1] == 0 && second[2] == expiryMs+1, true)
		RemoveNetworkPeerHold(ctx, networkId, clientIds[2], first[2])
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
		RemoveNetworkPeerHold(ctx, networkId, clientIds[2], second[2])
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 0)
	})
}

// Each registration takes the hold over, so a client counts once from its gate through its
// registration: a listed client's and a provider install's registration remove the hold, and
// a hosted proxy's writes over it; a resident's close after that removes nothing. A hold
// left beside a registration, as a registration by a binary without the gate leaves one, goes
// at the client's next gate.
func TestNetworkPeerRegistrationTakesOverTheHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(4, 4)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 4)
		listed, install, proxy, stale := clientIds[0], clientIds[1], clientIds[2], clientIds[3]

		// a listed client: held, then registered at its announce
		listedAdmission := AdmitNetworkPeer(ctx, listed, false, time.Hour)
		connect.AssertEqual(t, listedAdmission.Added, true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
		registerTestPeer(t, ctx, networkId, listed)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, listed), int64(0))
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 1)
		RemoveNetworkPeerHold(ctx, networkId, listed, listedAdmission.HoldExpiryMs)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
		_, peers := GetNetworkPeers(ctx, networkId)
		connect.AssertEqual(t, len(peers), 1)

		// a provider install: held, then registered apart
		installAdmission := AdmitNetworkPeer(ctx, install, false, time.Hour)
		connect.AssertEqual(t, installAdmission.Added, true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 2)
		AddNetworkProviderPeer(ctx, networkId, install, time.Minute)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, install), int64(0))
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 2)
		RemoveNetworkPeerHold(ctx, networkId, install, installAdmission.HoldExpiryMs)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 2)

		// a hosted proxy: its hold is the start of its registration, which its first
		// poll writes over
		proxyAdmission := AdmitNetworkPeer(ctx, proxy, false, time.Hour)
		connect.AssertEqual(t, proxyAdmission.Added, true)
		AddNetworkProxyPeer(ctx, networkId, proxy, time.Minute)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 3)
		RemoveNetworkPeerHold(ctx, networkId, proxy, proxyAdmission.HoldExpiryMs)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 3)

		// a registration that left the hold beside it counts the client twice, until
		// the client's next gate removes the hold
		staleAdmission := AdmitNetworkPeer(ctx, stale, false, time.Hour)
		connect.AssertEqual(t, staleAdmission.Added, true)
		server.Redis(ctx, func(r server.RedisClient) {
			r.ZAdd(ctx, networkPeerConnectedKey(networkId), redis.Z{
				Score:  float64(server.NowUtc().Add(time.Hour).UnixMilli()),
				Member: string(stale.Bytes()),
			})
		})
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 5)
		reconnect := AdmitNetworkPeer(ctx, stale, false, time.Hour)
		connect.AssertEqual(t, reconnect.Admitted && !reconnect.Added, true)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, stale), int64(0))
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 4)
	})
}

// Every exemption the gate had still holds, and writes nothing: enforcement dark, with no
// I/O; a client that is not top level; an unknown client; a connection with provide intent,
// judged by its intent state; a network without a limit. An exchange whose peers are off
// registers no client: there the gate holds nothing and only checks, refusing a full network's
// clients. A network whose peers are off is held to its limit as any other, but on an Embed
// plan, whose provider installs alone are checked (owner decision 1539).
func TestNetworkPeerGateKeepsItsExemptions(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 4)
		occupant, ordinary, intent, overLimit := clientIds[0], clientIds[1], clientIds[2], clientIds[3]
		child := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_client (client_id, network_id, device_id, source_client_id, description, create_time, auth_time)
					SELECT $1, network_id, device_id, client_id, 'synthetic', $3, $3
					FROM network_client WHERE client_id = $2
				`,
				child,
				ordinary,
				server.NowUtc(),
			))
		})

		// dark: admitted, nothing held, and no I/O
		defer Testing_SetEnforceConcurrentClients(false)()
		attempts, stop := server.DenyPostgresForTest(t)
		for _, clientId := range []server.Id{occupant, ordinary, child} {
			admission := AdmitNetworkPeer(ctx, clientId, false, time.Hour)
			connect.AssertEqual(t, admission.Admitted && admission.NetworkId == nil, true)
		}
		stop()
		connect.AssertEqual(t, attempts(), uint64(0))
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 0)

		// enforced, the one slot taken
		Testing_SetEnforceConcurrentClients(true)
		occupantResident := registerTestPeer(t, ctx, networkId, occupant)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, ordinary, false, time.Hour).Admitted, false)

		// a client that is not top level, and an unknown client, pass and hold nothing
		for _, clientId := range []server.Id{child, server.NewId()} {
			admission := AdmitNetworkPeer(ctx, clientId, false, time.Hour)
			connect.AssertEqual(t, admission.Admitted && admission.NetworkId == nil, true)
		}

		// provide intent: judged by the intent state, holding nothing
		now := server.NowUtc()
		testingSetProviderIntentState(t, ctx, networkId, intent, &ProviderIntentState{
			Status:       ProviderIntentStatusPending,
			AttemptTime:  now,
			GraceEndTime: now.Add(time.Hour),
			CheckTime:    now.Add(time.Hour),
		}, time.Hour, now)
		pending := AdmitNetworkPeer(ctx, intent, true, time.Hour)
		connect.AssertEqual(t, pending.Admitted && pending.NetworkId == nil, true)
		testingSetProviderIntentState(t, ctx, networkId, overLimit, &ProviderIntentState{
			Status:      ProviderIntentStatusOverLimit,
			AttemptTime: now,
			CheckTime:   now.Add(DefaultProviderIntentSettings().AttemptAllowance),
		}, time.Hour, now)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, overLimit, true, time.Hour).Admitted, false)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 1)

		// no limit: admitted with nothing counted or held
		restoreLimit := Testing_SetConcurrentClientsLimit(0, 0)
		unlimited := AdmitNetworkPeer(ctx, ordinary, false, time.Hour)
		connect.AssertEqual(t, unlimited.Admitted && unlimited.NetworkId == nil, true)
		connect.AssertEqual(t, unlimited.ConnectedCount, -1)
		restoreLimit()

		// an exchange with peers off: checks only, refusing a full network, and
		// admitting with room, holding nothing
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, ordinary, false, 0).Admitted, false)
		RemoveNetworkPeer(ctx, networkId, occupant, occupantResident.ResidentId)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 0)
		checked := AdmitNetworkPeer(ctx, ordinary, false, 0)
		connect.AssertEqual(t, checked.Admitted && checked.NetworkId == nil, true)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, ordinary), int64(0))

		// a network with peers off is counted and held as any other
		networkPeersEnabledCache.Put(networkId, false)
		defer Testing_ClearNetworkPeersEnabledCache()
		counted := AdmitNetworkPeer(ctx, ordinary, false, time.Hour)
		connect.AssertEqual(t, counted.Admitted && counted.Added, true)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, ordinary), counted.HoldExpiryMs)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, occupant, false, time.Hour).Admitted, false)
		RemoveNetworkPeerHold(ctx, networkId, ordinary, counted.HoldExpiryMs)

		// on an Embed plan: admitted with nothing held, whatever the exchange
		defer Testing_ClearNetworkClientLimitCache()
		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(ctx, networkId, 1), nil)
		off := AdmitNetworkPeer(ctx, ordinary, false, time.Hour)
		connect.AssertEqual(t, off.Admitted && off.NetworkId == nil, true)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, ordinary), int64(0))
		// its count holds providers alone, so with the one slot taken an ordinary client still
		// passes and holds nothing, while a provider install is refused
		AddNetworkProxyPeer(ctx, networkId, occupant, time.Hour)
		full := AdmitNetworkPeer(ctx, ordinary, false, time.Hour)
		connect.AssertEqual(t, full.Admitted && full.NetworkId == nil, true)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, ordinary), int64(0))
		install := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), install, "synthetic", "synthetic")
		testingMarkProviderInstall(ctx, install)
		connect.AssertEqual(t, AdmitNetworkPeer(ctx, install, false, time.Hour).Admitted, false)
		connect.AssertEqual(t, testingPeerHoldScore(t, ctx, networkId, install), int64(0))
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 1)
	})
}

// The gate removes a bounded batch of expired entries of the hosted proxy registry as it
// holds, at most PruneLimit, and none past it; expired entries never count.
func TestNetworkPeerGatePrunesABoundedBatch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(2, 2)()
		defer Testing_SetNetworkPeerAdmissionSettings(&NetworkPeerAdmissionSettings{PruneLimit: 2})()
		networkId, clientIds := testingPeerAdmissionClients(t, ctx, 1)

		expiredMs := server.NowUtc().Add(-time.Minute).UnixMilli()
		server.Redis(ctx, func(r server.RedisClient) {
			for range 3 {
				r.ZAdd(ctx, networkPeerConnectedProxyKey(networkId), redis.Z{
					Score:  float64(expiredMs),
					Member: string(server.NewId().Bytes()),
				})
			}
		})
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 0)
		admission := AdmitNetworkPeer(ctx, clientIds[0], false, time.Hour)
		connect.AssertEqual(t, admission.Admitted && admission.Added, true)
		var remaining int64
		server.Redis(ctx, func(r server.RedisClient) {
			var err error
			remaining, err = r.ZCard(ctx, networkPeerConnectedProxyKey(networkId)).Result()
			if err != nil {
				panic(err)
			}
		})
		// one expired entry and the hold
		connect.AssertEqual(t, remaining, int64(2))
	})
}
