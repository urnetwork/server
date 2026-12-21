// The address group cap of the failed providers' exemption, end to end through
// a connect handler (owner decision 2026-12-21): a declared provider that
// failed qualification keeps its connection over its network's client limit
// only as one of the first few failed providers of its network in its address
// group (model.ProviderIntentAddressGroup); past them its connection gets the
// client limit exceeded close, on H1 and H3, as before the exemption.
//
// The regression: with every failed provider exempt (2026-12-20), a fleet's
// failed instances all kept their connections behind the address groups of its
// established providers, and the DNS step of those providers' egress probes
// failed in proportion to the failed instances per group.
package connect

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Dials H1 WebSocket with intent and v2 header auth, from `clientAddress` as
// the ingress forwards it.
func (self *providerIntentTestServer) dialH1From(t testing.TB, byJwt string, clientAddress string) *websocket.Conn {
	t.Helper()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+byJwt)
	header.Set("X-UR-AppVersion", "0.0.0")
	header.Set("X-UR-InstanceId", server.NewId().String())
	header.Set("X-UR-TransportVersion", "2")
	header.Set("X-UR-Forwarded-For", clientAddress)
	header.Set(HeaderProvideIntent, "1")
	ws, _, err := websocket.DefaultDialer.DialContext(self.ctx, "ws://"+self.h1Address+"/", header)
	if err != nil {
		t.Fatalf("dial h1 from %s: %s", clientAddress, err)
	}
	t.Cleanup(func() {
		ws.Close()
	})
	return ws
}

// The first message of an H1 connection: closed when it is the client limit
// exceeded close, else served (a heartbeat or a test). The writer starts only
// after the connection's provider intent check started, so a close the check
// decided is the first message.
func testingReadH1FirstMessage(ws *websocket.Conn) (closed bool, err error) {
	ws.SetReadDeadline(time.Now().Add(30 * time.Second))
	messageType, message, err := ws.ReadMessage()
	if err != nil {
		return false, err
	}
	ws.SetReadDeadline(time.Time{})
	closed = messageType == websocket.BinaryMessage && len(message) == 5 && message[0] == byte(transportControlClose)
	return closed, nil
}

// The 12-21 overcrowding, through H1: twenty failed providers of a network at
// its client limit connect from one /29 and one from another /29. Exactly the
// group's exemptions keep their connections and every other provider of the
// shared /29 gets the client limit exceeded close, while the provider alone in
// its /29 keeps its connection. With every failed provider exempt, all twenty
// of the shared /29 were served.
func TestConnectFailedProvidersOfOneSitePastTheGroupCapGetTheH1Close(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		testServer := newProviderIntentTestServer(t, ctx)

		// the network's one normal slot is taken
		testServer.connectOrdinaryClient()

		siteCount := 20
		wss := []*websocket.Conn{}
		for i := range siteCount {
			_, byJwt := testServer.createFailedProvider()
			wss = append(wss, testServer.dialH1From(t, byJwt, fmt.Sprintf("192.0.2.%d:%d", 1+i%6, 40000+i)))
		}
		_, otherByJwt := testServer.createFailedProvider()
		otherWs := testServer.dialH1From(t, otherByJwt, "198.51.100.9:40000")

		// the served connections' first messages come with their heartbeats
		closeds := make([]bool, len(wss))
		errs := make([]error, len(wss))
		var wg sync.WaitGroup
		for i, ws := range wss {
			wg.Add(1)
			go func() {
				defer wg.Done()
				closeds[i], errs[i] = testingReadH1FirstMessage(ws)
			}()
		}
		wg.Wait()
		closedCount := 0
		for i := range wss {
			if errs[i] != nil {
				t.Fatalf("shared site provider %d: the connection ended without a message: %s", i, errs[i])
			}
			if closeds[i] {
				closedCount += 1
				testingRequireClientLimitExceededClose(t, wss[i])
			}
		}
		connect.AssertEqual(t, siteCount-closedCount, model.Testing_ProviderIntentFailedExemptPerAddressGroup())
		connect.AssertEqual(t, closedCount, siteCount-model.Testing_ProviderIntentFailedExemptPerAddressGroup())

		otherClosed, err := testingReadH1FirstMessage(otherWs)
		if err != nil {
			t.Fatalf("the provider of another site: %s", err)
		}
		connect.AssertEqual(t, otherClosed, false)

		// the overrides are restored only after the connections that read them
		testServer.closeAndWaitForIdle(t)
	})
}

// The same over H3: failed providers of a network at its client limit, from one
// address group, keep their connections up to the group's exemptions, and the
// next gets the QUIC application close 4001.
func TestConnectFailedProviderPastTheGroupCapGetsTheH3Close(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		testServer := newProviderIntentTestServer(t, ctx)

		testServer.connectOrdinaryClient()
		for i := range model.Testing_ProviderIntentFailedExemptPerAddressGroup() {
			_, byJwt := testServer.createFailedProvider()
			// the writer starts after the check started, so its first frame
			// orders the read after it
			h3 := testServer.dialH3(t, byJwt, true)
			h3.stream.SetReadDeadline(time.Now().Add(30 * time.Second))
			if _, err := h3.framer.Read(h3.stream); err != nil {
				t.Fatalf("failed provider %d in the group's exemptions: the h3 connection closed: %s", i, err)
			}
		}

		clientId, byJwt := testServer.createFailedProvider()
		h3 := testServer.dialH3(t, byJwt, true)
		testingRequireQuicClientLimitExceeded(t, h3.conn)
		connect.AssertEqual(t, model.GetProviderIntentState(ctx, testServer.networkId, clientId).Status, model.ProviderIntentStatusOverLimit)

		// the overrides are restored only after the connections that read them
		testServer.closeAndWaitForIdle(t)
	})
}
