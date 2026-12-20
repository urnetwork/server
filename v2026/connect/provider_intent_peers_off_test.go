// Provider intent on a network whose peers are off (model.NetworkPeersEnabled:
// more recently signed-in top-level clients than the peer limit). Such a
// network registers none of its ordinary connections as peers. Its intent
// connections are recorded in its provider registry and counted apart from its
// normal clients, exempt from its client limit whatever their qualification
// (owner decision 2026-12-19); its provider installs without intent and its
// hosted proxies count as normal clients, and its ordinary connections stay
// uncounted and unchecked.
package connect

import (
	"context"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Turns the network's peers off: one more recently signed-in top-level client
// than the peer limit, none of them a provider install.
func testingTurnNetworkPeersOff(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	for range model.LimitTopLevelClientIdsPerNetwork + 1 {
		model.Testing_CreateDevice(ctx, networkId, server.NewId(), server.NewId(), "synthetic", "synthetic")
	}
	model.Testing_ClearNetworkPeersEnabledCache()
	if model.NetworkPeersEnabled(ctx, networkId) {
		t.Fatal("the network's peers are still on")
	}
}

// Creates a client whose qualification failed.
func (self *providerIntentTestServer) createFailedProvider() (clientId server.Id, byJwt string) {
	clientId, byJwt = self.createClient()
	now := server.NowUtc()
	model.Testing_SetProviderIntentState(self.ctx, self.networkId, clientId, &model.ProviderIntentState{
		Status:      model.ProviderIntentStatusNormal,
		AttemptTime: now,
		CheckTime:   now.Add(model.DefaultProviderIntentSettings().AttemptAllowance),
	}, 0)
	return
}

// Dials H1 with intent and requires the connection to be served. The writer
// starts only after the provider intent check started and recorded the
// connection, so its first message orders the caller after both: a heartbeat
// or a test, never the close.
func (self *providerIntentTestServer) requireServedProviderH1(t testing.TB, byJwt string) *websocket.Conn {
	t.Helper()
	ws := self.dialH1(t, byJwt, true)
	ws.SetReadDeadline(time.Now().Add(30 * time.Second))
	messageType, message, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("the connection closed: %s", err)
	}
	connect.AssertEqual(t, messageType, websocket.BinaryMessage)
	if len(message) == 5 && message[0] == transportControlClose {
		t.Fatal("the connection got the client limit exceeded close")
	}
	ws.SetReadDeadline(time.Time{})
	return ws
}

// A network with peers off and a limit of 2, both normal slots held by hosted
// proxy clients, with two intent clients that failed qualification connected.
func newProviderIntentPeersOffTestServer(t testing.TB, ctx context.Context) *providerIntentTestServer {
	testServer := newProviderIntentTestServer(t, ctx)
	testingTurnNetworkPeersOff(t, ctx, testServer.networkId)
	for range 2 {
		model.AddNetworkProxyPeer(ctx, testServer.networkId, server.NewId(), time.Hour)
	}
	for range 2 {
		_, byJwt := testServer.createFailedProvider()
		testServer.requireServedProviderH1(t, byJwt)
	}
	return testServer
}

// The intent clients that failed qualification are recorded and counted apart
// from the normal clients, and a third one is served with the normal slots
// full. Before, the failed ones took the normal slots and the third got the
// client limit exceeded signal.
func TestConnectProvideIntentFailedProvidersStayExemptWithPeersOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(2, 2)()
		testServer := newProviderIntentPeersOffTestServer(t, ctx)

		normalCount, exemptCount := model.GetNetworkConnectedClientCounts(ctx, testServer.networkId)
		connect.AssertEqual(t, normalCount, 2)
		connect.AssertEqual(t, exemptCount, 2)

		clientId, byJwt := testServer.createFailedProvider()
		testServer.requireServedProviderH1(t, byJwt)
		normalCount, exemptCount = model.GetNetworkConnectedClientCounts(ctx, testServer.networkId)
		connect.AssertEqual(t, normalCount, 2)
		connect.AssertEqual(t, exemptCount, 3)
		connect.AssertEqual(t, model.GetProviderIntentState(ctx, testServer.networkId, clientId).Status, model.ProviderIntentStatusNormal)
	})
}

// A qualified provider of the same network is served with its normal slots
// full, and counted as exempt.
func TestConnectProvideIntentQualifiedProviderStaysWithPeersOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(2, 2)()
		testServer := newProviderIntentPeersOffTestServer(t, ctx)

		clientId, byJwt := testServer.createClient()
		now := server.NowUtc()
		model.Testing_SetProviderIntentState(ctx, testServer.networkId, clientId, &model.ProviderIntentState{
			Status:       model.ProviderIntentStatusQualified,
			AttemptTime:  now,
			GraceEndTime: now,
			CheckTime:    now.Add(time.Hour),
		}, 0)
		testServer.requireServedProviderH1(t, byJwt)

		normalCount, exemptCount := model.GetNetworkConnectedClientCounts(ctx, testServer.networkId)
		connect.AssertEqual(t, normalCount, 2)
		connect.AssertEqual(t, exemptCount, 3)
		connect.AssertEqual(t, model.GetProviderIntentState(ctx, testServer.networkId, clientId).Status, model.ProviderIntentStatusQualified)
	})
}

// A provider not yet judged (its first intent connection starts its
// qualification, pending) is served with the normal slots full, and counted as
// exempt.
func TestConnectProvideIntentPendingProviderStaysExemptWithPeersOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(2, 2)()
		testServer := newProviderIntentPeersOffTestServer(t, ctx)

		clientId, byJwt := testServer.createClient()
		testServer.requireServedProviderH1(t, byJwt)

		normalCount, exemptCount := model.GetNetworkConnectedClientCounts(ctx, testServer.networkId)
		connect.AssertEqual(t, normalCount, 2)
		connect.AssertEqual(t, exemptCount, 3)
		connect.AssertEqual(t, model.GetProviderIntentState(ctx, testServer.networkId, clientId).Status, model.ProviderIntentStatusPending)
	})
}

// An ordinary connection (no intent, not a provider install) of the same
// network stays uncounted and unchecked: it is served with the normal slots
// full, the counts do not change, and client creation is not held against the
// counted clients either.
func TestConnectOrdinaryClientUncountedWithPeersOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(2, 2)()
		testServer := newProviderIntentPeersOffTestServer(t, ctx)

		normalCountBefore, exemptCountBefore := model.GetNetworkConnectedClientCounts(ctx, testServer.networkId)
		clientId, byJwt := testServer.createClient()
		testServer.dialH1(t, byJwt, false)
		// the connection is admitted once its resident is nominated; a refusal
		// for the client limit nominates none
		endTime := time.Now().Add(30 * time.Second)
		for model.GetResidentForClient(ctx, clientId, 0) == nil {
			if endTime.Before(time.Now()) {
				t.Fatal("the ordinary connection was not admitted")
			}
			select {
			case <-ctx.Done():
				t.Fatal("canceled")
			case <-time.After(100 * time.Millisecond):
			}
		}

		normalCount, exemptCount := model.GetNetworkConnectedClientCounts(ctx, testServer.networkId)
		connect.AssertEqual(t, normalCount, normalCountBefore)
		connect.AssertEqual(t, exemptCount, exemptCountBefore)
		connect.AssertEqual(t, model.CanConnectNetworkPeer(ctx, clientId, false), true)
		connect.AssertEqual(t, model.NetworkConcurrentClientsExceeded(ctx, testServer.networkId), false)
	})
}

// A provider install (created with provide intent) of a network whose peers
// are off is counted through a real exchange even on a connection that does
// not declare intent, as on a network with peers on. Before, its resident and
// announce registered nothing on such a network.
func TestExchangeProviderInstallCountedWithPeersOff(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		env := testing_newPeerDiscoveryEnv(ctx, t)
		defer env.Close()

		clientIdInstall, byClientJwtInstall := env.authClient(&model.AuthNetworkClientArgs{
			Description:   "provider install",
			DeviceSpec:    "install spec",
			ProvideIntent: true,
		})
		testingTurnNetworkPeersOff(t, ctx, env.networkId)

		clientInstall := env.newClient(clientIdInstall)
		defer clientInstall.Close()
		transportInstall := env.newTransport(byClientJwtInstall, server.NewId(), clientInstall.RouteManager())
		defer transportInstall.Close()

		endTime := time.Now().Add(60 * time.Second)
		for {
			normalCount, exemptCount := model.GetNetworkConnectedClientCounts(ctx, env.networkId)
			if normalCount == 1 && exemptCount == 0 {
				break
			}
			if endTime.Before(time.Now()) {
				t.Fatalf("counts = %d normal, %d exempt; want the install counted", normalCount, exemptCount)
			}
			select {
			case <-ctx.Done():
				t.Fatal("canceled")
			case <-time.After(100 * time.Millisecond):
			}
		}
		_, peers := model.GetNetworkPeers(ctx, env.networkId)
		connect.AssertEqual(t, len(peers), 0)
	})
}
