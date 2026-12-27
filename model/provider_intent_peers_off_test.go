// The count of intent connections on networks whose peers are off
// (CountProviderIntentConnection), and the gates of such a network
// (AdmitNetworkPeer, the creation refusal, NetworkDeviceRoom): held to its plan's
// limit like any other, but for a network on an Embed plan, whose ordinary
// clients stay unchecked (owner decision 1539).
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Turns the network's peers off: one more recently signed-in top-level client
// than the peer limit, none of them a provider install.
func testingTurnProviderIntentNetworkPeersOff(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	for range NetworkPeersMaxRecentClients + 1 {
		Testing_CreateDevice(ctx, networkId, server.NewId(), server.NewId(), "synthetic", "synthetic")
	}
	Testing_ClearNetworkPeersEnabledCache()
	if NetworkPeersEnabled(ctx, networkId) {
		t.Fatal("the network's peers are still on")
	}
}

// Marks the client a provider install, as a create with provide intent does.
func testingMarkProviderInstall(ctx context.Context, clientId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_client_provider_intent (client_id, create_time) VALUES ($1, $2)`,
			clientId,
			server.NowUtc(),
		))
	})
}

// With peers off an intent connection is recorded and counted by the provider
// intent rules: normal while failed, exempt while pending. With peers on
// nothing is recorded, since the peer registry counts the network's clients.
func TestCountProviderIntentConnectionOnlyWithPeersOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()

		peersOnNetworkId := testingProviderIntentNetwork(ctx)
		peersOnClientId := server.NewId()
		Testing_CreateDevice(ctx, peersOnNetworkId, server.NewId(), peersOnClientId, "synthetic", "synthetic")
		connect.AssertEqual(t, CountProviderIntentConnection(ctx, peersOnNetworkId, peersOnClientId, time.Hour), false)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, peersOnNetworkId), 0)

		networkId := testingProviderIntentNetwork(ctx)
		testingTurnProviderIntentNetworkPeersOff(t, ctx, networkId)
		failedId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), failedId, "synthetic", "synthetic")
		testingSetProviderIntentState(t, ctx, networkId, failedId, &ProviderIntentState{
			Status:      ProviderIntentStatusNormal,
			AttemptTime: now,
			CheckTime:   now.Add(DefaultProviderIntentSettings().AttemptAllowance),
		}, 0, now)
		pendingId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), pendingId, "synthetic", "synthetic")
		testingSetProviderIntentState(t, ctx, networkId, pendingId, newProviderIntentAttempt(now), time.Hour, now)

		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, failedId, time.Hour), true)
		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, pendingId, time.Hour), true)
		normalCount, exemptCount := GetNetworkConnectedClientCounts(ctx, networkId)
		connect.AssertEqual(t, normalCount, 1)
		connect.AssertEqual(t, exemptCount, 1)

		// a renewal changes nothing
		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, failedId, time.Hour), true)
		normalCount, exemptCount = GetNetworkConnectedClientCounts(ctx, networkId)
		connect.AssertEqual(t, normalCount, 1)
		connect.AssertEqual(t, exemptCount, 1)
	})
}

// A client still live in the peer registry (its network's peers were on when
// it connected) is counted there and not recorded a second time.
func TestCountProviderIntentConnectionSkipsLivePeer(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := testingProviderIntentNetwork(ctx)
		peerId := testingProviderIntentConnectedClient(ctx, networkId)
		testingTurnProviderIntentNetworkPeersOff(t, ctx, networkId)

		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, peerId, time.Hour), false)
		normalCount, exemptCount := GetNetworkConnectedClientCounts(ctx, networkId)
		connect.AssertEqual(t, normalCount, 1)
		connect.AssertEqual(t, exemptCount, 0)
	})
}

// A network that signed in more devices than its peer list holds is held to its
// plan's number of connected devices like any other (owner decisions 1530 and
// 1539), on Free and on Pro: the one past it is refused at its connection, a
// create says why, a device connected already passes, and one that leaves frees
// its place. Each counts from its gate on, once, and none is listed.
func TestDeviceLimitHoldsPastThePeerList(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(4, 6)()

		for _, plan := range []struct {
			pro   bool
			limit int
		}{{pro: false, limit: 4}, {pro: true, limit: 6}} {
			networkId := server.NewId()
			userId := server.NewId()
			Testing_CreateNetwork(ctx, networkId, "many"+networkId.String(), userId)
			if plan.pro {
				now := server.NowUtc()
				testingAddTierBalance(t, ctx, networkId, true, now.Add(-time.Hour), now.Add(time.Hour))
				UpdateProNetwork(ctx, networkId)
			}
			userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
			clientIds := []server.Id{}
			for i := range NetworkPeersMaxRecentClients + 1 {
				result, err := AuthNetworkClient(&AuthNetworkClientArgs{Description: "synthetic"}, userSession)
				connect.AssertEqual(t, err, nil)
				if result.Error != nil {
					t.Fatalf("sign-in %d was refused: %s", i, result.Error.Message)
				}
				clientIds = append(clientIds, *result.ClientId)
			}
			Testing_ClearNetworkPeersEnabledCache()
			connect.AssertEqual(t, NetworkPeersEnabled(ctx, networkId), false)
			category, registered := NetworkPeerRegistryCategory(ctx, networkId, NetworkPeerCategoryClient, false)
			connect.AssertEqual(t, category, NetworkPeerCategoryUnlisted)
			connect.AssertEqual(t, registered, true)

			for i, clientId := range clientIds[:plan.limit] {
				connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientId, false, time.Hour).Added, true)
				connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), i+1)
				// its registration takes the hold over
				connect.AssertEqual(t, AddNetworkUnlistedPeer(ctx, networkId, clientId, time.Hour), true)
				connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), i+1)
				connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), i+1)
			}
			room := NetworkDeviceRoom(ctx, networkId, nil)
			connect.AssertEqual(t, room.Fits(1), false)
			connect.AssertEqual(t, room.Limit, int64(plan.limit))
			connect.AssertEqual(t, room.Connected, int64(plan.limit))

			next := clientIds[plan.limit]
			refused := AdmitNetworkPeer(ctx, next, false, time.Hour)
			connect.AssertEqual(t, refused.Admitted, false)
			connect.AssertEqual(t, refused.Limit, plan.limit)
			connect.AssertEqual(t, refused.ConnectedCount, plan.limit)
			connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), plan.limit)
			refusal := networkConcurrentClientLimitRefusal(ctx, networkId)
			if refusal == nil {
				t.Fatal("a create past the limit is not told of it")
			}
			connect.AssertEqual(t, refusal.LimitKey, sidecar.QuotaLimitKeyConcurrentClients)
			connect.AssertEqual(t, refusal.UpgradeRequired, !plan.pro)

			// connected already: never thrown out by the limit
			connect.AssertEqual(t, AdmitNetworkPeer(ctx, clientIds[0], false, time.Hour).Admitted, true)
			_, peers := GetNetworkPeers(ctx, networkId)
			connect.AssertEqual(t, len(peers), 0)

			RemoveNetworkUnlistedPeer(ctx, networkId, clientIds[0])
			connect.AssertEqual(t, AdmitNetworkPeer(ctx, next, false, time.Hour).Added, true)
		}
	})
}

// A device counts once when its network's peer list comes back on, or when two
// processes hold different answers of it for a while: the listed registration
// takes the unlisted one's place, and the unlisted one leaves a listed one alone.
func TestDeviceCountsOnceAsThePeerListComesBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := testingProviderIntentNetwork(ctx)
		testingTurnProviderIntentNetworkPeersOff(t, ctx, networkId)
		clientId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")

		connect.AssertEqual(t, AddNetworkUnlistedPeer(ctx, networkId, clientId, time.Hour), true)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 1)
		registerTestPeer(t, ctx, networkId, clientId)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 1)
		_, peers := GetNetworkPeers(ctx, networkId)
		connect.AssertEqual(t, len(peers), 1)

		connect.AssertEqual(t, AddNetworkUnlistedPeer(ctx, networkId, clientId, time.Hour), false)
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 1)
	})
}

// A network on an Embed plan is as it was: past the peer list's size its clients
// are neither counted nor refused, whatever its allowance is, and only its create
// cap holds it (owner decision 1539). A hosted proxy is no exception.
func TestDeviceLimitLeavesALargeEmbedNetworkAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		testingTurnProviderIntentNetworkPeersOff(t, ctx, networkId)
		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(ctx, networkId, 2), nil)

		for _, category := range []NetworkPeerCategory{NetworkPeerCategoryClient, NetworkPeerCategoryProxy, NetworkPeerCategoryIsolated, NetworkPeerCategorySidecar} {
			_, registered := NetworkPeerRegistryCategory(ctx, networkId, category, false)
			connect.AssertEqual(t, registered, false)
			// with its peers on it is counted as any network's
			registryCategory, registered := NetworkPeerRegistryCategory(ctx, networkId, category, true)
			connect.AssertEqual(t, registryCategory, category)
			connect.AssertEqual(t, registered, true)
		}
		category, registered := NetworkPeerRegistryCategory(ctx, networkId, NetworkPeerCategoryProvider, false)
		connect.AssertEqual(t, category, NetworkPeerCategoryProvider)
		connect.AssertEqual(t, registered, true)

		for range 5 {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
			admission := AdmitNetworkPeer(ctx, clientId, false, time.Hour)
			connect.AssertEqual(t, admission.Admitted, true)
			connect.AssertEqual(t, admission.Added, false)
		}
		connect.AssertEqual(t, GetNetworkConnectedCount(ctx, networkId), 0)
		connect.AssertEqual(t, NetworkConcurrentClientsExceeded(ctx, networkId), false)
		room := NetworkDeviceRoom(ctx, networkId, nil)
		connect.AssertEqual(t, room.Limit, int64(-1))
		connect.AssertEqual(t, room.Fits(1000), true)
	})
}

// With the counted providers of a network on an Embed plan whose peers are off at
// its limit, an ordinary client is neither refused at connection nor at creation,
// while a provider install without intent is checked like on any network. Without
// the Embed row the ordinary client is refused too.
func TestPeersOffGatesOfAnEmbedPlanCheckOnlyProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		now := server.NowUtc()
		networkId := testingProviderIntentNetwork(ctx)
		testingTurnProviderIntentNetworkPeersOff(t, ctx, networkId)
		connect.AssertEqual(t, SetNetworkTopLevelClientLimit(ctx, networkId, 1), nil)

		failedId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), failedId, "synthetic", "synthetic")
		testingSetProviderIntentState(t, ctx, networkId, failedId, &ProviderIntentState{
			Status:      ProviderIntentStatusNormal,
			AttemptTime: now,
			CheckTime:   now.Add(DefaultProviderIntentSettings().AttemptAllowance),
		}, 0, now)
		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, failedId, time.Hour), true)
		connect.AssertEqual(t, GetNetworkEnforceableConnectedCount(ctx, networkId), 1)

		ordinaryId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), ordinaryId, "synthetic", "synthetic")
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, ordinaryId, false), true)
		connect.AssertEqual(t, NetworkConcurrentClientsExceeded(ctx, networkId), false)

		installId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), installId, "synthetic", "synthetic")
		testingMarkProviderInstall(ctx, installId)
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, installId, false), false)

		ClearNetworkTopLevelClientLimit(ctx, networkId)
		connect.AssertEqual(t, CanConnectNetworkPeer(ctx, ordinaryId, false), false)
		connect.AssertEqual(t, NetworkConcurrentClientsExceeded(ctx, networkId), true)
	})
}
