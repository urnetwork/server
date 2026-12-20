// The count of intent connections on networks whose peers are off
// (CountProviderIntentConnection), and the gates that leave ordinary clients of
// such a network unchecked (CanConnectNetworkPeer, the creation refusal).
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Turns the network's peers off: one more recently signed-in top-level client
// than the peer limit, none of them a provider install.
func testingTurnProviderIntentNetworkPeersOff(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	for range LimitTopLevelClientIdsPerNetwork + 1 {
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
// intent rules: exempt while its intent connection is live, failed or pending,
// and normal once it lapsed. With peers on nothing is recorded, since the peer
// registry counts the network's clients.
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
		}, time.Hour, now)
		pendingId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), pendingId, "synthetic", "synthetic")
		testingSetProviderIntentState(t, ctx, networkId, pendingId, newProviderIntentAttempt(now), time.Hour, now)
		lapsedId := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), lapsedId, "synthetic", "synthetic")
		testingSetProviderIntentState(t, ctx, networkId, lapsedId, newProviderIntentAttempt(now), 0, now)

		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, failedId, time.Hour), true)
		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, pendingId, time.Hour), true)
		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, lapsedId, time.Hour), true)
		normalCount, exemptCount := GetNetworkConnectedClientCounts(ctx, networkId)
		connect.AssertEqual(t, normalCount, 1)
		connect.AssertEqual(t, exemptCount, 2)

		// a renewal changes nothing
		connect.AssertEqual(t, CountProviderIntentConnection(ctx, networkId, failedId, time.Hour), true)
		normalCount, exemptCount = GetNetworkConnectedClientCounts(ctx, networkId)
		connect.AssertEqual(t, normalCount, 1)
		connect.AssertEqual(t, exemptCount, 2)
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

// With a network whose peers are off at its limit (a recorded intent client
// whose intent connection lapsed counts as normal), an ordinary client is
// neither refused at connection nor at creation, while a provider install
// without intent is checked like on any network.
func TestPeersOffGatesCheckOnlyProviders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		now := server.NowUtc()
		networkId := testingProviderIntentNetwork(ctx)
		testingTurnProviderIntentNetworkPeersOff(t, ctx, networkId)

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
	})
}
