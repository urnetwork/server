package api

// End to end through the router the api serves, against the database: a real
// agent key, made by the network's root token with POST /account/api-key, does
// what its caps bound and administers nothing, and neither do the client
// tokens it mints (route_authz.go agentKeyRoutes, model/agent_key_client.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// agentKeyDbFixture is a network with an agent key beside its backend's key.
type agentKeyDbFixture struct {
	*routeAccessDbFixture
	agentKey   string
	agentKeyId server.Id
}

func newAgentKeyDbFixture(t testing.TB, ctx context.Context, policy map[string]any) *agentKeyDbFixture {
	t.Helper()
	self := &agentKeyDbFixture{routeAccessDbFixture: newRouteAccessDbFixture(t, ctx)}
	var created model.CreateApiKeyResult
	self.call(t, http.MethodPost, "/account/api-key", self.root(), map[string]any{"name": "agent", "agent": policy}, http.StatusOK, &created)
	if created.Error != nil || created.Agent == nil {
		t.Fatalf("agent key = %+v", created)
	}
	self.agentKey = created.ApiKey
	self.agentKeyId = created.Id
	return self
}

func (self *agentKeyDbFixture) agent() string {
	return "Bearer " + self.agentKey
}

// the caps of the tests' agent key: $1 a day, a $1 payment
func agentKeyDbTestCaps() map[string]any {
	return map[string]any{"spend_cap_day_usd": 1, "payment_cap_usd": 1}
}

func (self *agentKeyDbFixture) count(t testing.TB, sql string, args ...any) (count int) {
	t.Helper()
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, sql, args...).Scan(&count))
	})
	return
}

// requireClientActive requires the client's row active, or not.
func (self *agentKeyDbFixture) requireClientActive(t testing.TB, clientId server.Id, active bool, what string) {
	t.Helper()
	want := 0
	if active {
		want = 1
	}
	if count := self.count(t, `SELECT count(*) FROM network_client WHERE client_id = $1 AND active`, clientId); count != want {
		t.Fatalf("%s: client active = %d, want %d", what, count, want)
	}
}

// approvableOauthRequest is an authorization request of a client registered by
// the public route: only a sign-in stands between it and an approval.
func (self *agentKeyDbFixture) approvableOauthRequest(t testing.TB) map[string]any {
	t.Helper()
	redirectUri := "https://agent.example/callback"
	w := self.serve(http.MethodPost, "/oauth/register", "", map[string]any{
		"client_name":   "agent app",
		"redirect_uris": []string{redirectUri},
	})
	var registered struct {
		ClientId string `json:"client_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &registered); err != nil || registered.ClientId == "" {
		t.Fatalf("register: status = %d body = %q", w.Code, w.Body.String())
	}
	return map[string]any{
		"client_id":             registered.ClientId,
		"redirect_uri":          redirectUri,
		"response_type":         "code",
		"scope":                 "openid",
		"code_challenge":        strings.Repeat("a", 43),
		"code_challenge_method": "S256",
	}
}

// The admin routes that refuse a credential in an answer of their own shape:
// the session operations, which name the caller's operation, and the OAuth
// consent page's.
var agentKeyRefusalOwnShapeRoutes = map[string]bool{
	"POST /network/revoke-session":            true,
	"POST /network/revoke-other-sessions":     true,
	"GET /network/session-operations/([^/]+)": true,
	"POST /oauth/authorize":                   true,
	"POST /oauth/consent":                     true,
	"POST /oauth/device_consent":              true,
	"POST /oauth/device_approve":              true,
}

// Opens every switch and service gate that has a route answer 503 before it
// asks who calls, so that the route itself judges the credential: the wake and
// push switches, the dns and mail services, and a dns root. The answer puts
// back what stood before.
func openSwitchedRoutes(networkId server.Id) (restore func()) {
	restoreConfig := server.Testing_PushSidecarConfig(fmt.Sprintf(
		"sidecar:\n  preview_networks: [%[1]q]\n  wake: {enabled: true}\n  push: {enabled: true}\n"+
			"  dns: {enabled: true, networks: [%[1]q]}\n  mxedge: {enabled: true, networks: [%[1]q]}\n",
		networkId,
	))
	restoreRoot := model.Testing_SetDnsUserRoot(fmt.Sprintf("s%s.example.", strings.ReplaceAll(networkId.String(), "-", "")[20:]))
	return func() {
		restoreRoot()
		restoreConfig()
	}
}

// Every admin route but the key's own answers the agent key 403, and the
// network is as it was.
func TestRealAgentKeyIsRefusedOnEveryAdminRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())
		victimClientId, _ := self.mintClient(t, self.root(), nil)
		defer openSwitchedRoutes(self.networkId)()

		requests := routeAccessAdminRequests(self.routeAccessDbFixture, victimClientId)
		// the consent page answers a request that can never be approved before
		// it reads the sign-in, so the OAuth routes get one that can be: a
		// registered client. Signed out, it is asked to sign in, not refused
		oauthRequest := self.approvableOauthRequest(t)
		for _, key := range []string{"POST /oauth/authorize", "POST /oauth/consent"} {
			request := requests[key]
			request.body = oauthRequest
			requests[key] = request
			if w := self.serve(http.MethodPost, request.path, "", request.body); w.Code != http.StatusUnauthorized {
				t.Fatalf("%s signed out: status = %d body = %q, want 401", key, w.Code, w.Body.String())
			}
		}
		before := self.snapshot(t)
		refusedCount := 0
		for _, route := range Routes() {
			key := routeAccessKey(route)
			if !routeAccessGated(routeAccessFor(route)) || agentKeyRoutes[key] {
				continue
			}
			request, ok := requests[key]
			if !ok {
				t.Fatalf("%s has no request in routeAccessAdminRequests", key)
			}
			w := self.serve(route.Method(), request.path, self.agent(), request.body)
			if agentKeyRefusalOwnShapeRoutes[key] {
				if w.Code != http.StatusForbidden {
					t.Fatalf("%s: agent key status = %d body = %q, want 403", key, w.Code, w.Body.String())
				}
			} else {
				requireRealAgentKeyRefusal(t, route, w, self.agent())
			}
			refusedCount += 1
		}
		if refusedCount == 0 {
			t.Fatal("no admin route was tried")
		}
		requireRouteAccessSnapshot(t, before, self.snapshot(t), "a refused agent key")
	})
}

// An agent key takes away no other key of the network, by the remove or the
// revoke: the other key still signs in.
func TestAgentKeyRemovesNoOtherKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())

		if w := self.serve(http.MethodPost, "/account/api-key/remove", self.agent(), map[string]any{"id": self.apiKeyId}); w.Code != http.StatusForbidden {
			t.Fatalf("remove another key: status = %d body = %q, want 403", w.Code, w.Body.String())
		}
		if w := self.serve(http.MethodPost, "/account/api-key/revoke", self.agent(), map[string]any{"id": self.apiKeyId}); w.Code != http.StatusForbidden {
			t.Fatalf("revoke another key: status = %d body = %q, want 403", w.Code, w.Body.String())
		}
		self.call(t, http.MethodGet, "/account/api-keys", self.key(), nil, http.StatusOK, nil)
	})
}

// An agent key gets no sign-in code, which signs in as the network with none
// of the key's caps.
func TestAgentKeyCreatesNoSignInCode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())

		w := self.serve(http.MethodPost, "/auth/code-create", self.agent(), map[string]any{"uses": 1, "duration_minutes": 5})
		if w.Code != http.StatusForbidden {
			// what the code is worth: the network's own session, which
			// makes a key with no caps
			var code model.AuthCodeCreateResult
			json.Unmarshal(w.Body.Bytes(), &code)
			var login model.AuthCodeLoginResult
			self.call(t, http.MethodPost, "/auth/code-login", "", map[string]any{"auth_code": code.AuthCode}, http.StatusOK, &login)
			made := self.serve(http.MethodPost, "/account/api-key", "Bearer "+login.ByJwt, map[string]any{"name": "uncapped"})
			t.Fatalf("code-create: status = %d, want 403; the code signs in: %t; its session makes a key: %t", w.Code, login.ByJwt != "", made.Code == http.StatusOK)
		}
		if count := self.count(t, `SELECT count(*) FROM auth_code WHERE network_id = $1`, self.networkId); count != 0 {
			t.Fatalf("%d sign-in codes were created", count)
		}
	})
}

// An agent key whose transfer cap is spent opens no client, by either route
// that opens one.
func TestAgentKeyPastItsCapOpensNoClientOnAnyRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, map[string]any{"byte_cap_day_gib": 0})

		var minted model.AuthNetworkClientResult
		self.call(t, http.MethodPost, "/network/auth-client", self.agent(), map[string]any{"description": "agent", "device_spec": "agent"}, http.StatusOK, &minted)
		if minted.Error == nil || minted.Error.AgentKeyRefused != model.AgentKeyRefusalByteCap || minted.ByClientJwt != nil {
			t.Fatalf("auth-client past the cap = %+v", minted)
		}
		w := self.serve(http.MethodPost, "/network/register-client-v1", self.agent(), &model.RegisterNetworkClientArgs{
			Schema:         model.NetworkClientRegistrationSchema,
			RegistrationId: strings.Repeat("a1", 32),
			ScopeSha256:    strings.Repeat("b2", 32),
			Description:    "agent",
			DeviceSpec:     "agent",
		})
		if w.Code != http.StatusForbidden {
			t.Fatalf("register-client-v1: status = %d, want 403", w.Code)
		}
		if count := self.count(t, `SELECT count(*) FROM network_client WHERE network_id = $1`, self.networkId); count != 0 {
			t.Fatalf("%d clients were created", count)
		}
	})
}

// The client token an agent key mints is no more than the key: it, its child's
// and its refreshed token are refused on every admin and payout route of an
// ordinary network, the billing portal among them, while a client token the
// network minted keeps the app admin routes.
func TestAgentKeysClientTokensAdministerNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())
		victimClientId, appToken := self.mintClient(t, self.root(), nil)

		clientId, clientToken := self.mintClient(t, self.agent(), nil)
		_, childToken := self.mintClient(t, "Bearer "+clientToken, &clientId)
		var refreshed struct {
			ByJwt string `json:"by_jwt"`
		}
		self.call(t, http.MethodGet, "/auth/refresh", "Bearer "+clientToken, nil, http.StatusOK, &refreshed)

		// another network's agent key that names the client is answered as for
		// any client that is not its own, and learns or changes nothing
		stranger := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())
		var named model.AuthNetworkClientResult
		stranger.call(t, http.MethodPost, "/network/auth-client", stranger.agent(), map[string]any{"client_id": clientId, "description": "agent", "device_spec": "agent"}, http.StatusOK, &named)
		if named.Error == nil || named.Error.Message != "Client does not exist." || named.ByClientJwt != nil {
			t.Fatalf("another network's client = %+v", named)
		}

		for _, token := range []string{clientToken, childToken, refreshed.ByJwt} {
			requireClientTokenRefused(
				t,
				self.routeAccessDbFixture,
				token,
				victimClientId,
				routeAccessNetwork,
				routeAccessAppAdmin,
				routeAccessOwnClientPayout,
				routeAccessOwnDevice,
			)
		}

		self.call(t, http.MethodGet, "/network/clients", "Bearer "+appToken, nil, http.StatusOK, nil)
		self.call(t, http.MethodGet, "/sn/wallet", "Bearer "+appToken, nil, http.StatusOK, nil)
	})
}

// An agent key names only clients it opened. It is not reissued the token of
// another client of the network, opens no child of one and removes none, and
// its revoke leaves them alone.
func TestAgentKeyActsOnlyForTheClientsItOpened(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())
		victimClientId, _ := self.mintClient(t, self.root(), nil)

		before := self.snapshot(t)
		for _, c := range []struct {
			name string
			path string
			body map[string]any
		}{
			{"another client's token", "/network/auth-client", map[string]any{"client_id": victimClientId, "description": "agent", "device_spec": "agent"}},
			{"a child of another client", "/network/auth-client", map[string]any{"source_client_id": victimClientId, "description": "agent", "device_spec": "agent"}},
			{"removing another client", "/network/remove-client", map[string]any{"client_id": victimClientId}},
		} {
			var result struct {
				ByClientJwt *string `json:"by_client_jwt"`
				Error       *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			self.call(t, http.MethodPost, c.path, self.agent(), c.body, http.StatusOK, &result)
			if result.Error == nil || result.Error.Message != "Client does not exist." || result.ByClientJwt != nil {
				t.Fatalf("%s: answered %+v, want a client that does not exist", c.name, result)
			}
		}
		requireRouteAccessSnapshot(t, before, self.snapshot(t), "an agent key acting for another client")

		var revoked model.RevokeApiKeyResult
		self.call(t, http.MethodPost, "/account/api-key/revoke", self.root(), map[string]any{"id": self.agentKeyId}, http.StatusOK, &revoked)
		if revoked.Error != nil || revoked.RemovedClientCount != 0 {
			t.Fatalf("revoke = %+v, want no client removed", revoked)
		}
		self.requireClientActive(t, victimClientId, true, "after the key's revoke")
	})
}

// A proxy the agent key's client token asks for is held to the key's
// locations, as one the key asks for is.
func TestAgentKeysClientTokenOpensNoProxyPastTheKeysLocations(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, map[string]any{"locations": []string{"de"}})
		clientId, clientToken := self.mintClient(t, self.agent(), nil)
		country := func(name string, countryCode string) server.Id {
			location := &model.Location{LocationType: model.LocationTypeCountry, Country: name, CountryCode: countryCode}
			model.CreateLocation(ctx, location)
			return location.LocationId
		}
		openProxy := func(authorization string, sourceClientId *server.Id, locationId server.Id) *model.AuthNetworkClientResult {
			var result model.AuthNetworkClientResult
			self.call(t, http.MethodPost, "/network/auth-client", authorization, &model.AuthNetworkClientArgs{
				SourceClientId: sourceClientId,
				Description:    "agent",
				DeviceSpec:     "agent",
				ProxyConfig: &model.ProxyConfig{InitialDeviceState: &model.ExtendedProxyDeviceState{
					ProxyDeviceState: model.ProxyDeviceState{
						Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{LocationId: server.ToSdkId(locationId)}},
					},
				}},
			}, http.StatusOK, &result)
			return &result
		}

		unitedStates := country("United States", "us")
		for _, c := range []struct {
			name           string
			authorization  string
			sourceClientId *server.Id
		}{
			{"the key", self.agent(), nil},
			{"its client's token", "Bearer " + clientToken, &clientId},
		} {
			result := openProxy(c.authorization, c.sourceClientId, unitedStates)
			if result.Error == nil || result.Error.AgentKeyRefused != model.AgentKeyRefusalLocation || result.ByClientJwt != nil {
				t.Fatalf("%s: a proxy past the key's locations: opened = %t, error = %+v", c.name, result.ProxyConfigResult != nil, result.Error)
			}
		}
		// the same request at the key's location opens one
		if result := openProxy("Bearer "+clientToken, &clientId, country("Germany", "de")); result.Error != nil || result.ProxyConfigResult == nil {
			t.Fatalf("a proxy at the key's location was not opened: %+v", result.Error)
		}
	})
}

// What an agent key is for still works through the same router: it opens a
// client, is reissued its token, removes it, reads its usage, finds providers,
// and revokes itself with the clients it opened.
func TestAgentKeyKeepsItsRoutes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())

		clientId, clientToken := self.mintClient(t, self.agent(), nil)
		if count := self.count(t, `SELECT count(*) FROM account_api_key_client WHERE client_id = $1 AND api_key_id = $2`, clientId, self.agentKeyId); count != 1 {
			t.Fatalf("the key's client is recorded %d times, want once", count)
		}
		var reissued model.AuthNetworkClientResult
		self.call(t, http.MethodPost, "/network/auth-client", self.agent(), map[string]any{"client_id": clientId, "description": "agent", "device_spec": "agent"}, http.StatusOK, &reissued)
		if reissued.Error != nil || reissued.ByClientJwt == nil {
			t.Fatalf("reissue of its own client = %+v", reissued.Error)
		}
		// the token still opens its window's clients
		self.mintClient(t, "Bearer "+clientToken, &clientId)

		self.call(t, http.MethodGet, "/account/usage", self.agent(), nil, http.StatusOK, nil)
		if w := self.serve(http.MethodPost, "/network/find-providers2", self.agent(), map[string]any{"specs": []any{}, "count": 1}); w.Code != http.StatusOK {
			t.Fatalf("find-providers2: status = %d body = %q", w.Code, w.Body.String())
		}

		removedClientId, _ := self.mintClient(t, self.agent(), nil)
		var removed model.RemoveNetworkClientResult
		self.call(t, http.MethodPost, "/network/remove-client", self.agent(), map[string]any{"client_id": removedClientId}, http.StatusOK, &removed)
		if removed.Error != nil {
			t.Fatalf("removing its own client = %+v", removed.Error)
		}
		self.requireClientActive(t, removedClientId, false, "after the key removed it")

		var revoked model.RevokeApiKeyResult
		self.call(t, http.MethodPost, "/account/api-key/revoke", self.agent(), map[string]any{"id": self.agentKeyId}, http.StatusOK, &revoked)
		if revoked.Error != nil || revoked.RevokeTime == nil || revoked.RemovedClientCount != 1 {
			t.Fatalf("revoke = %+v, want its one client removed", revoked)
		}
		self.requireClientActive(t, clientId, false, "after the key's revoke")
		if w := self.serve(http.MethodGet, "/account/usage", self.agent(), nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("a revoked key: status = %d, want 401", w.Code)
		}
	})
}

// The refusal the client token gate answers names the client token; the key's
// names the key.
func TestAgentKeyRefusalIsNotTheClientTokenRefusal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newAgentKeyDbFixture(t, ctx, agentKeyDbTestCaps())
		_, clientToken := self.mintClient(t, self.agent(), nil)

		requireAgentKeyRouteRefusal(t, "POST /stripe/customer-portal", self.serve(http.MethodPost, "/stripe/customer-portal", self.agent(), map[string]any{}))
		w := self.serve(http.MethodPost, "/stripe/customer-portal", "Bearer "+clientToken, map[string]any{})
		if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage {
			t.Fatalf("its client's token: status = %d body = %q, want 403 refused", w.Code, w.Body.String())
		}
	})
}
