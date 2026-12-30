// The address group cap of the failed providers' exemption, end to end through
// a connect handler: where the control allows it, a declared provider that
// failed qualification keeps its connection over its network's client limit
// only as one of the first few failed providers of its network in its address
// group (model.ProviderIntentAddressGroup); past them its connection gets the
// client limit exceeded close, on H1 and H3.
package connect

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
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

// Allows failed providers' exemptions on the connect groups until the returned
// restore.
func testingAllowProviderFailedExempt(t testing.TB, connectGroups string) func() {
	t.Helper()
	if _, err := model.SetProviderFailedExemptControl(context.Background(), connectGroups, 100); err != nil {
		t.Fatal(err)
	}
	return func() {
		model.RemoveProviderFailedExemptControl(context.Background())
	}
}

// Through H1: twenty failed providers of a network at its client limit connect
// from one /29 and one from another /29. Exactly the group's exemptions keep
// their connections and every other provider of the shared /29 gets the client
// limit exceeded close, while the provider alone in its /29 keeps its
// connection. Without the cap all twenty of the shared /29 would be served.
func TestConnectFailedProvidersOfOneSitePastTheGroupCapGetTheH1Close(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(1, 1)()
		defer testingAllowProviderFailedExempt(t, testingProviderIntentConnectGroup)()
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
		// another /29 of the one network the test environment has a location for:
		// a served connection looks its address up
		otherWs := testServer.dialH1From(t, otherByJwt, "192.0.2.9:40000")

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
		defer testingAllowProviderFailedExempt(t, testingProviderIntentConnectGroup)()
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
		connect.AssertEqual(t, testingReadQuicClientLimitExceededText(t, h3.conn), clientLimitExceededProviderCloseText)
		connect.AssertEqual(t, model.GetProviderIntentState(ctx, testServer.networkId, clientId).Status, model.ProviderIntentStatusOverLimit)

		// the overrides are restored only after the connections that read them
		testServer.closeAndWaitForIdle(t)
	})
}

// A connect group the control doesn't name closes every failed provider of a
// network at its limit, and so does every group while the control is off.
func TestConnectFailedProviderOnAnUnlistedConnectGroupGetsTheClose(t *testing.T) {
	for _, connectGroups := range []string{"g2,g3", ""} {
		server.DefaultTestEnv().Run(t, func(t testing.TB) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			defer model.Testing_SetEnforceConcurrentClients(true)()
			defer model.Testing_SetConcurrentClientsLimit(1, 1)()
			if connectGroups != "" {
				defer testingAllowProviderFailedExempt(t, connectGroups)()
			}
			testServer := newProviderIntentTestServer(t, ctx)
			testServer.connectOrdinaryClient()

			_, byJwt := testServer.createFailedProvider()
			ws := testServer.dialH1From(t, byJwt, "192.0.2.1:40000")
			testingReadClientLimitExceededControl(t, ws)
			testingRequireClientLimitExceededCloseText(t, ws, clientLimitExceededProviderCloseText)

			testServer.closeAndWaitForIdle(t)
		})
	}
}

// The close says why. Only its text differs by cause: clients hold their dials
// for code 4001 and reason 1 alone, so neither may change.
func TestClientLimitExceededCloseTextSaysWhy(t *testing.T) {
	connect.AssertEqual(t, clientLimitExceededCloseTextOf(clientLimitKickCauseConcurrentClientLimit), connect.ClientLimitCloseText)
	text := clientLimitExceededCloseTextOf(clientLimitKickCauseProviderIntent)
	if !strings.HasPrefix(text, connect.ClientLimitCloseText+": ") {
		t.Fatalf("the text no longer begins with the signal's: %q", text)
	}
	// a control frame carries at most 125 bytes, two of them the code
	if 123 < len(text) {
		t.Fatalf("%d bytes don't fit a close frame", len(text))
	}
	connect.AssertEqual(t, clientLimitExceededControlMessage(), []byte{3, 0, 0, 0, 1})
	connect.AssertEqual(t, clientLimitExceededCloseCode, connect.ClientLimitCloseCode)
	connect.AssertEqual(t, closeReasonClientLimitExceeded, connect.TransportCloseReasonClientLimitExceeded)
}

// The failed connections gauge follows a connection through its slots and
// drops it when it ends.
func TestProviderIntentFailedConnectionsGaugeFollowsTheSlot(t *testing.T) {
	check := newTestingProviderIntentCheck(t.Context(), &testingProviderIntentStore{})
	groupExempt := providerIntentFailedConnectionsGauge.WithLabelValues(connectTransportH1, providerIntentFailedSlotGroupExempt)
	normal := providerIntentFailedConnectionsGauge.WithLabelValues(connectTransportH1, providerIntentFailedSlotNormal)
	groupExemptBefore, normalBefore := testutil.ToFloat64(groupExempt), testutil.ToFloat64(normal)
	for _, step := range []struct {
		state       *model.ProviderIntentState
		groupExempt float64
		normal      float64
	}{
		{state: &model.ProviderIntentState{Status: model.ProviderIntentStatusPending}},
		{state: &model.ProviderIntentState{Status: model.ProviderIntentStatusNormal, GroupExempt: true}, groupExempt: 1},
		{state: &model.ProviderIntentState{Status: model.ProviderIntentStatusNormal, GroupExempt: true}, groupExempt: 1},
		{state: &model.ProviderIntentState{Status: model.ProviderIntentStatusNormal}, normal: 1},
		{state: &model.ProviderIntentState{Status: model.ProviderIntentStatusQualified}},
		{state: &model.ProviderIntentState{Status: model.ProviderIntentStatusNormal}, normal: 1},
	} {
		check.trackFailedSlot(step.state)
		connect.AssertEqual(t, testutil.ToFloat64(groupExempt), groupExemptBefore+step.groupExempt)
		connect.AssertEqual(t, testutil.ToFloat64(normal), normalBefore+step.normal)
	}
	check.Close()
	check.Close()
	connect.AssertEqual(t, testutil.ToFloat64(groupExempt), groupExemptBefore)
	connect.AssertEqual(t, testutil.ToFloat64(normal), normalBefore)
}
