package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

func TestSidecarAvailabilityHandlerUsesOnlyTheAuthenticatedNetwork(t *testing.T) {
	defer model.Testing_SetSidecarStage2Live(false)()
	networkId, otherNetworkId := server.NewId(), server.NewId()
	config := fmt.Sprintf(`sidecar:
  availability: {enabled: true}
  preview_networks: [%q]
  evs: {enabled: true, networks: [%q]}
`, networkId, networkId)
	defer server.Testing_PushSidecarConfig(config)()
	path := "/sidecar/availability?network_id="
	enrollmentLinked := server.SidecarMg0Linked() && server.SidecarMg1Linked()

	for _, test := range []struct {
		networkId server.Id
		queryId   server.Id
		body      string
	}{
		{networkId: networkId, queryId: otherNetworkId, body: `{"v":1,"available":true,"reason":"","components":["evs"]}`},
		{networkId: otherNetworkId, queryId: networkId, body: `{"v":1,"available":false,"reason":"not_preview","components":[]}`},
	} {
		want := test.body
		if !enrollmentLinked {
			want = `{"v":1,"available":false,"reason":"gate_closed","components":[]}`
		}
		// the account's sign-in, and a device's own, which is all that some apps keep
		account := session.NewByJwt(test.networkId, server.NewId(), "test", false, false)
		for name, byJwt := range map[string]*session.ByJwt{"account": account, "device": account.Client(server.NewId(), server.NewId())} {
			w := serveAvailabilityWithSession(path+test.queryId.String(), &session.ClientSession{ByJwt: byJwt})
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != want {
				t.Errorf("%s: status %d, headers %v, body %q, want %s", name, w.Code, w.Header(), w.Body.String(), want)
			}
		}
	}
}

func TestSidecarAvailabilityHandlerRefusesOtherCredentialClasses(t *testing.T) {
	networkId, userId := server.NewId(), server.NewId()
	network := session.NewByJwt(networkId, userId, "test", false, false)
	// a token that names a client and no device, and the other way round
	clientAlone, deviceAlone := network.Client(server.NewId(), server.NewId()), network.Client(server.NewId(), server.NewId())
	clientAlone.DeviceId, deviceAlone.ClientId = nil, nil
	keyClient := network.Client(server.NewId(), server.NewId())
	strict := network.Client(server.NewId(), server.NewId())
	strict.SetStrictExp(true)
	keyId := server.NewId()
	keyDerived := *network
	keyDerived.ApiKeyId = &keyId
	keyClient.ApiKeyId = &keyId
	lagGuest := *network
	lagGuest.LagGuest = true

	for _, test := range []struct {
		name          string
		clientSession *session.ClientSession
	}{
		{name: "client without a device", clientSession: &session.ClientSession{ByJwt: clientAlone}},
		{name: "device without a client", clientSession: &session.ClientSession{ByJwt: deviceAlone}},
		{name: "API key's client", clientSession: &session.ClientSession{ByJwt: keyClient}},
		{name: "sidecar", clientSession: &session.ClientSession{ByJwt: strict}},
		{name: "API key", clientSession: &session.ClientSession{ByJwt: network, ApiKeyAuthenticated: true, ApiKeyId: &keyId}},
		{name: "API key-derived JWT", clientSession: &session.ClientSession{ByJwt: &keyDerived}},
		{name: "admin token", clientSession: &session.ClientSession{ByJwt: network, UnsignedIdentity: true, AdminCommand: &session.AdminCommandUse{}}},
		{name: "OAuth client", clientSession: &session.ClientSession{ByJwt: network, UnsignedIdentity: true, OauthClient: &session.OauthClientUse{}}},
		{name: "lag guest", clientSession: &session.ClientSession{ByJwt: &lagGuest}},
	} {
		w := serveAvailabilityWithSession("/sidecar/availability", test.clientSession)
		if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != "A network sign-in token is required." {
			t.Errorf("%s: status %d, body %q", test.name, w.Code, w.Body.String())
		}
	}
}

func TestSidecarAvailabilityHandlerRequiresAuthentication(t *testing.T) {
	w := httptest.NewRecorder()
	GetSidecarAvailability(w, httptest.NewRequest(http.MethodGet, "/sidecar/availability", nil))
	if w.Code != http.StatusUnauthorized || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d, headers %v, body %q", w.Code, w.Header(), w.Body.String())
	}
}

// Runs the handler's authenticated callback and real JSON/error formatter with
// a local session standing in for the result of credential validation.
func serveAvailabilityWithSession(path string, clientSession *session.ClientSession) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	router.WrapNoAuth(func(_ *session.ClientSession) (*model.SidecarAvailabilityResult, error) {
		return getSidecarAvailability(clientSession)
	}, w, r)
	return w
}
