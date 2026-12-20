// Declared providers and the network's client limit, end to end through a
// connect handler (owner decision 2026-12-19): a connection that declares
// provide intent is never closed by the client limit, whatever its client's
// qualification, while a connection without declared intent over the limit
// still is. Before, an intent client that failed qualification with no normal
// slot free got the client limit exceeded close on every dial, and its
// provider held off its dials for 15 to 20 minutes after each.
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

// Requires that an H1 connection serves: its first message is a heartbeat or
// a test, never the client limit exceeded close. The writer starts only after
// the connection's provider intent check started, so a close the check
// decided is the first message.
func testingRequireH1ConnectionServes(t testing.TB, ws *websocket.Conn, name string) {
	t.Helper()
	ws.SetReadDeadline(time.Now().Add(30 * time.Second))
	messageType, message, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("%s: the connection closed: %s", name, err)
	}
	if messageType == websocket.BinaryMessage && len(message) == 5 && message[0] == byte(transportControlClose) {
		t.Fatalf("%s: the platform sent the client limit exceeded close", name)
	}
}

// A network at its client limit of one ordinary client keeps every declared
// provider connection over H1: a provider that failed qualification, one whose
// record an earlier release wrote over the limit, a new provider and a
// qualified one. The providers stay out of the network's normal count, and a
// connection without declared intent is still refused with the close.
func TestConnectDeclaredProvidersKeepTheirH1ConnectionsOverTheClientLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		testServer := newProviderIntentTestServer(t, ctx)

		// the network's one normal slot is taken
		testServer.connectOrdinaryClient()
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, testServer.networkId), 1)

		now := server.NowUtc()
		allowance := model.DefaultProviderIntentSettings().AttemptAllowance
		providerStates := []struct {
			name  string
			state *model.ProviderIntentState
		}{
			{
				name: "failed qualification",
				state: &model.ProviderIntentState{
					Status:      model.ProviderIntentStatusNormal,
					AttemptTime: now,
					CheckTime:   now.Add(allowance),
				},
			},
			{
				name: "over the limit by an earlier release",
				state: &model.ProviderIntentState{
					Status:      model.ProviderIntentStatusOverLimit,
					AttemptTime: now,
					CheckTime:   now.Add(allowance),
				},
			},
			{
				name: "qualified",
				state: &model.ProviderIntentState{
					Status:      model.ProviderIntentStatusQualified,
					AttemptTime: now.Add(-2 * time.Hour),
					CheckTime:   now.Add(4 * time.Hour),
				},
			},
			{
				name:  "new",
				state: nil,
			},
		}
		for _, providerState := range providerStates {
			clientId, byJwt := testServer.createClient()
			if providerState.state != nil {
				model.Testing_SetProviderIntentState(ctx, testServer.networkId, clientId, providerState.state, 0)
			}
			ws := testServer.dialH1(t, byJwt, true)
			testingRequireH1ConnectionServes(t, ws, providerState.name)
		}

		// the providers do not count toward the limit
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, testServer.networkId), 1)

		// a connection without declared intent over the limit is still closed
		_, byJwt := testServer.createClient()
		ws := testServer.dialH1(t, byJwt, false)
		testingReadClientLimitExceededControl(t, ws)
		testingRequireClientLimitExceededClose(t, ws)

		// the overrides are restored only after the connections that read them
		testServer.closeAndWaitForIdle(t)
	})
}

// The same over H3: a provider that failed qualification, at its network's
// client limit, keeps its connection, while a connection without declared
// intent gets the QUIC application close 4001.
func TestConnectDeclaredProviderKeepsItsH3ConnectionOverTheClientLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		testServer := newProviderIntentTestServer(t, ctx)

		testServer.connectOrdinaryClient()
		clientId, byJwt := testServer.createClient()
		now := server.NowUtc()
		model.Testing_SetProviderIntentState(ctx, testServer.networkId, clientId, &model.ProviderIntentState{
			Status:      model.ProviderIntentStatusNormal,
			AttemptTime: now,
			CheckTime:   now.Add(model.DefaultProviderIntentSettings().AttemptAllowance),
		}, 0)

		// the writer starts after the check started, so its first frame orders
		// the read after it
		h3 := testServer.dialH3(t, byJwt, true)
		h3.stream.SetReadDeadline(time.Now().Add(30 * time.Second))
		if _, err := h3.framer.Read(h3.stream); err != nil {
			t.Fatalf("the provider's h3 connection closed: %s", err)
		}
		connect.AssertEqual(t, model.GetNetworkEnforceableConnectedCount(ctx, testServer.networkId), 1)

		_, ordinaryByJwt := testServer.createClient()
		ordinary := testServer.dialH3(t, ordinaryByJwt, false)
		testingRequireQuicClientLimitExceeded(t, ordinary.conn)

		// the overrides are restored only after the connections that read them
		testServer.closeAndWaitForIdle(t)
	})
}
