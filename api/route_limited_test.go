package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The admin routes a limited sign-in is refused, written out: a new admin route
// is refused by default, and this list or limitedSignInRoutes has to name it.
var limitedSignInRefusedAdminRoutes = []string{
	"DELETE /mail/direct-mx",
	"POST /account/api-key",
	"POST /account/payout-wallet",
	"POST /account/wallet",
	"POST /account/wallets/remove",
	"POST /auth/add-auth",
	"POST /auth/email-change",
	"POST /auth/email-change/confirm",
	"POST /auth/generate-seedphrase",
	"POST /auth/network-delete",
	"POST /auth/regenerate-seedphrase",
	"POST /auth/remove-auth",
	"POST /compute/paygo",
	"POST /device/add",
	"POST /device/confirm-share",
	"POST /device/create-share-code",
	"POST /mail/direct-mx",
	"POST /mail/disable",
	"POST /mail/enable-again",
	"POST /network/audit-webhook",
	"POST /network/auth-keys",
	"POST /network/dns/alias-claim",
	"POST /network/dns/alias-release",
	"POST /network/dns/connect",
	"POST /network/dns/custom-host-add",
	"POST /network/dns/custom-host-remove",
	"POST /network/dns/dmarc-manage",
	"POST /network/dns/label-reclaim",
	"POST /network/dns/records",
	"POST /network/domain-add",
	"POST /network/domain-remove",
	"POST /network/domain-verify",
	"POST /network/embed/accept",
	"POST /network/idp",
	"POST /network/member-invite",
	"POST /network/oauth-clients",
	"POST /network/scim-token",
	"POST /network/team-charges",
	"POST /network/team-delete",
	"POST /network/team-seats",
	"POST /oauth/device_approve",
	"POST /pay/gamma/intent",
	"POST /pay/gamma/settings",
	"POST /pay/gift/gamma-intent",
	"POST /sn/fleet/authorization",
	"POST /sn/fleet/hotkey-signatures",
	"POST /sn/fleet/top-up",
	"POST /sn/wallet",
	"POST /sn/wallet/consent",
	"POST /sn/wallet/disconnect",
	"POST /sn/wallet/disconnect-code",
	"POST /sn/wallet/hotkey-consent",
	"POST /sn/wallet/hotkey-delegation",
	"POST /sn/wallet/network-consent",
	"POST /test/balance-drain",
	"POST /test/balance-restore",
	"POST /wallet/circle-init",
	"POST /wallet/circle-transfer-out",
}

// Every route that administers the network or the account stands on one side, and
// neither side names a route that is none.
func TestEveryAdminRouteStandsOnOneSideForALimitedSignIn(t *testing.T) {
	admin := map[string]bool{}
	served := map[string]bool{}
	for _, route := range Routes() {
		key := routeAccessKey(route)
		served[key] = true
		switch access := routeAccessFor(route); access {
		case routeAccessNetwork, routeAccessAppAdmin, routeAccessOwnClientPayout:
			admin[key] = true
			open, refused := limitedSignInRoutes[key], slices.Contains(limitedSignInRefusedAdminRoutes, key)
			if open == refused {
				t.Errorf("%s: open to a limited sign-in = %t, refused = %t; put it on one side", key, open, refused)
			}
			if route.RefusesLimitedSignIns() != refused {
				t.Errorf("%s: limited sign-in gate = %t", key, route.RefusesLimitedSignIns())
			}
		default:
			if route.RefusesLimitedSignIns() != limitedSignInRefusedRoutes[key] {
				t.Errorf("%s: limited sign-in gate = %t", key, route.RefusesLimitedSignIns())
			}
		}
	}
	for key := range limitedSignInRoutes {
		if !admin[key] {
			t.Errorf("limitedSignInRoutes opens %s, which is no admin route", key)
		}
	}
	for _, key := range limitedSignInRefusedAdminRoutes {
		if !admin[key] {
			t.Errorf("the refused side names %s, which is no admin route", key)
		}
	}
	for key := range limitedSignInRefusedRoutes {
		if !served[key] || admin[key] {
			t.Errorf("limitedSignInRefusedRoutes names %s, which is no route of another class", key)
		}
	}
}

// A route nobody put on a side, or classified, is refused.
func TestAnUnlistedAdminRouteIsRefusedToALimitedSignIn(t *testing.T) {
	for _, access := range []routeAccess{routeAccessNetwork, routeAccessAppAdmin, routeAccessOwnClientPayout} {
		if !limitedSignInRefused("POST /network/written-tomorrow", access) {
			t.Errorf("a new route of class %d is open to a limited sign-in", access)
		}
	}
	for _, access := range []routeAccess{routeAccessPublic, routeAccessClient, routeAccessOwnClient} {
		if limitedSignInRefused("POST /network/written-tomorrow", access) {
			t.Errorf("a new route of class %d is refused to a limited sign-in", access)
		}
	}
	applied := applyRouteAccess([]*router.Route{router.NewRoute("POST", "/network/written-tomorrow", nil)})
	if !applied[0].RefusesLimitedSignIns() {
		t.Error("an unclassified route is open to a limited sign-in")
	}
}

func (self *routeAccessDbFixture) limited(t testing.TB) string {
	t.Helper()
	var result controller.NetworkRefreshTokenResult
	self.call(t, http.MethodPost, "/auth/network-refresh", self.root(), map[string]any{"limited": true}, http.StatusOK, &result)
	if result.Error != nil || result.ByJwt == "" {
		t.Fatalf("exchange = %+v", result)
	}
	return result.ByJwt
}

func requireSignInAgain(t testing.TB, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusForbidden || body.Code != session.SignInAgainCode || body.Error == "" {
		t.Fatalf("%s: status = %d body = %q, want 403 sign_in_again", what, w.Code, w.Body.String())
	}
}

// Every route, called with a limited sign-in through all of its gates: the
// refused side answers 403 sign_in_again before the handler, the open side
// reaches it. The full sign-in it was made from reaches every one.
func TestALimitedSignInReachesOnlyTheOpenSide(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer server.Testing_PushSidecarConfig("")()
		self := newRouteAccessDbFixture(tb, ctx)
		limitedToken := self.limited(tb)

		refusedCount := 0
		for _, route := range Routes() {
			key := routeAccessKey(route)
			refused := limitedSignInRefused(key, routeAccessFor(route))
			w, reached := serveStubbed(route, "Bearer "+limitedToken, nil)
			if reached == refused {
				tb.Errorf("%s: a limited sign-in reached the handler = %t: %d %s", key, reached, w.Code, w.Body.String())
			}
			if refused {
				refusedCount += 1
				requireSignInAgain(tb, key, w)
			}
			if w, reached := serveStubbed(route, self.root(), nil); !reached {
				tb.Errorf("%s: the full sign-in is refused: %d %s", key, w.Code, w.Body.String())
			}
		}
		if refusedCount != len(limitedSignInRefusedAdminRoutes)+len(limitedSignInRefusedRoutes) {
			tb.Errorf("%d routes refuse a limited sign-in", refusedCount)
		}
	})
}

// The exchange: the limited sign-in is of the same session and the same first
// time, renews to a limited one whatever is asked, and leaves the full one as it
// was. A plain renewal of the full one stays full.
func TestNetworkRefreshMakesALimitedSignIn(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer server.Testing_PushSidecarConfig("")()
		self := newRouteAccessDbFixture(t, ctx)

		presented := self.networkRefresh(t, self.rootToken)
		if presented.Limited {
			t.Fatal("a plain renewal is limited")
		}
		limited, err := session.ParseByJwt(ctx, self.limited(t))
		if err != nil {
			t.Fatal(err)
		}
		if !limited.Limited || !limited.CreateTime.Equal(presented.CreateTime) || limited.NetworkId != self.networkId || limited.UserId != self.userId ||
			(limited.SessionId == nil) != (presented.SessionId == nil) || limited.SessionId != nil && *limited.SessionId != *presented.SessionId {
			t.Fatalf("limited = %+v, presented = %+v", limited, presented)
		}
		limitedToken := limited.Testing_Sign()
		if renewed := self.networkRefresh(t, limitedToken); !renewed.Limited {
			t.Fatal("a limited sign-in renews to a full one")
		}
		var asked controller.NetworkRefreshTokenResult
		self.call(t, http.MethodPost, "/auth/network-refresh", "Bearer "+limitedToken, map[string]any{"limited": false}, http.StatusOK, &asked)
		if renewed, err := session.ParseByJwt(ctx, asked.ByJwt); err != nil || !renewed.Limited {
			t.Fatalf("a limited sign-in that asks renews to a full one: %+v, %v", renewed, err)
		}

		// the act is refused to the limited one and served to the full one after
		requireSignInAgain(t, "an API key", self.serve(http.MethodPost, "/account/api-key", "Bearer "+limitedToken, map[string]any{"name": "limited"}))
		var created model.CreateApiKeyResult
		self.call(t, http.MethodPost, "/account/api-key", self.root(), map[string]any{"name": "full"}, http.StatusOK, &created)
		if created.Error != nil || created.ApiKey == "" {
			t.Fatalf("api key = %+v", created)
		}
		self.call(t, http.MethodGet, "/network/clients", "Bearer "+limitedToken, nil, http.StatusOK, nil)
	})
}

// A sign-in first made before full_sign_ins_since is refused as a limited one is,
// its client too, while an API key of the same network is not.
func TestAnOldSignInIsRefusedAsALimitedOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		since := server.NowUtc().Add(-time.Hour).Truncate(time.Second)
		old := session.NewByJwtWithCreateTime(self.networkId, self.userId, self.networkName, since.Add(-time.Minute), false, false)
		defer server.Testing_PushSidecarConfig("sidecar:\n  full_sign_ins_since: " + since.Format(time.RFC3339) + "\n")()

		for name, presented := range map[string]string{
			"the old sign-in": old.Testing_Sign(),
			"its renewal":     self.networkRefresh(t, old.Testing_Sign()).Testing_Sign(),
		} {
			requireSignInAgain(t, name, self.serve(http.MethodPost, "/account/api-key", "Bearer "+presented, map[string]any{"name": "old"}))
		}
		_, clientToken := self.mintClient(t, "Bearer "+old.Testing_Sign(), nil)
		requireSignInAgain(t, "the old sign-in's client", self.serve(http.MethodPost, "/account/payout-wallet", "Bearer "+clientToken, map[string]any{"wallet_id": server.NewId()}))

		var created model.CreateApiKeyResult
		self.call(t, http.MethodPost, "/account/api-key", self.root(), map[string]any{"name": "new sign-in"}, http.StatusOK, &created)
		self.call(t, http.MethodPost, "/account/api-key", self.key(), map[string]any{"name": "key"}, http.StatusOK, &created)
	})
}

// A plain client of a limited sign-in is made and carries the claim, a hosted
// proxy's own session included. A sidecar's client is refused, a new one and one
// the network has, and nothing is written.
func TestALimitedSignInMakesNoSidecarClient(t *testing.T) {
	if !server.SidecarMg0Linked() {
		t.Skip("MG0 is not linked")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		defer server.Testing_PushSidecarConfig(self.previewYaml())()
		limitedAuthorization := "Bearer " + self.limited(t)

		_, clientToken := self.mintClient(t, limitedAuthorization, nil)
		client, err := session.ParseByJwt(ctx, clientToken)
		if err != nil || !client.Limited {
			t.Fatalf("a limited sign-in's client = %+v, %v", client, err)
		}
		if marked := self.mintMarked(t, limitedAuthorization, map[string]any{"admin_refused": true}, nil); marked.ByClientJwt == nil {
			t.Fatalf("an admin_refused client = %+v", marked)
		}

		sidecarClient := self.mintMarked(t, self.root(), map[string]any{"admin_refused": true, "strict_exp": true}, nil)
		strict, err := session.ParseByJwt(ctx, *sidecarClient.ByClientJwt)
		if err != nil || strict.Limited || strict.LimitedSignIn() {
			t.Fatalf("a sidecar's credential = %+v, %v", strict, err)
		}
		before := self.snapshot(t)
		requireSignInAgain(t, "a new sidecar client", self.serve(http.MethodPost, "/network/auth-client", limitedAuthorization, map[string]any{
			"description": "sidecar", "device_spec": "test", "admin_refused": true, "strict_exp": true,
		}))
		requireSignInAgain(t, "the network's sidecar client", self.serve(http.MethodPost, "/network/auth-client", limitedAuthorization, map[string]any{
			"client_id": *sidecarClient.ClientId,
		}))
		requireRouteAccessSnapshot(t, before, self.snapshot(t), "a refused sidecar mint")
	})
}

// A sign-in code of a limited sign-in signs in with a limited one, and a code of
// a full one with a full one.
func TestASignInCodeKeepsTheLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer server.Testing_PushSidecarConfig("")()
		self := newRouteAccessDbFixture(t, ctx)

		login := func(authorization string) *session.ByJwt {
			var code model.AuthCodeCreateResult
			self.call(t, http.MethodPost, "/auth/code-create", authorization, map[string]any{"duration_minutes": 5}, http.StatusOK, &code)
			if code.Error != nil || code.AuthCode == "" {
				t.Fatalf("code = %+v", code)
			}
			var result model.AuthCodeLoginResult
			self.call(t, http.MethodPost, "/auth/code-login", "", map[string]any{"auth_code": code.AuthCode}, http.StatusOK, &result)
			if result.Error != nil || result.ByJwt == "" {
				t.Fatalf("code login = %+v", result)
			}
			byJwt, err := session.ParseByJwt(ctx, result.ByJwt)
			if err != nil {
				t.Fatal(err)
			}
			return byJwt
		}
		if login(self.root()).Limited || login(self.key()).Limited {
			t.Fatal("the code of a full sign-in or an API key signs in with a limited one")
		}
		limitedAuthorization := "Bearer " + self.limited(t)
		if !server.SidecarMg0Linked() {
			requireSignInAgain(t, "a code that could not keep the limit", self.serve(http.MethodPost, "/auth/code-create", limitedAuthorization, map[string]any{}))
			return
		}
		if !login(limitedAuthorization).Limited {
			t.Fatal("the code of a limited sign-in signs in with a full one")
		}
	})
}

// A limited sign-in goes on to its person's other network as a limited one, and a
// full one as a full one.
func TestASwitchOfNetworkKeepsTheLimit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer server.Testing_PushSidecarConfig("")()
		self := newRouteAccessDbFixture(t, ctx)

		caller := session.NewByJwt(server.NewId(), self.userId, "elsewhere", false, false)
		for _, limited := range []bool{false, true} {
			caller.Limited = limited
			callerSession := session.Testing_CreateClientSession(ctx, caller)
			signed, signIn, err := model.SwitchNetworkSignIn(callerSession, self.networkId, "network_switch")
			callerSession.Cancel()
			if err != nil || signIn == nil {
				t.Fatalf("switch = %+v, %v", signIn, err)
			}
			byJwt, err := session.ParseByJwt(ctx, signed)
			if err != nil || byJwt.NetworkId != self.networkId || byJwt.Limited != limited {
				t.Fatalf("a caller with limited = %t switches to %+v, %v", limited, byJwt, err)
			}
		}
	})
}

// A limited sign-in approves an application its person has approved before, for
// no more than that, and neither a new one nor ur-cli's command.
func TestALimitedSignInApprovesOnlyWhatIsRemembered(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer server.Testing_PushSidecarConfig("")()
		self := newRouteAccessDbFixture(t, ctx)
		limitedAuthorization := "Bearer " + self.limited(t)

		redirectUri := "https://client.example/callback"
		clientId := oauthApprovalTestClient(t, ctx, "web", redirectUri)
		request := oauthApprovalTestRequest(clientId, redirectUri)
		narrow := oauthApprovalTestRequest(clientId, redirectUri)
		narrow["scope"] = "mcp:read"

		if w := self.serve(http.MethodPost, "/oauth/consent", limitedAuthorization, request); w.Code == http.StatusForbidden {
			t.Fatalf("the consent page: %d %s", w.Code, w.Body.String())
		}
		requireSignInAgain(t, "a new application", self.serve(http.MethodPost, "/oauth/authorize", limitedAuthorization, narrow))
		if consents, codes := oauthApprovalTestRows(ctx, clientId); consents != 0 || codes != 0 {
			t.Fatalf("the refused approval wrote %d consents and %d codes", consents, codes)
		}

		if w := self.serve(http.MethodPost, "/oauth/authorize", self.root(), narrow); w.Code == http.StatusForbidden {
			t.Fatalf("the full sign-in's approval: %d %s", w.Code, w.Body.String())
		}
		if w := self.serve(http.MethodPost, "/oauth/authorize", limitedAuthorization, narrow); w.Code == http.StatusForbidden {
			t.Fatalf("a remembered approval: %d %s", w.Code, w.Body.String())
		}
		requireSignInAgain(t, "an application that wants more", self.serve(http.MethodPost, "/oauth/authorize", limitedAuthorization, request))
		requireSignInAgain(t, "ur-cli's command", self.serve(http.MethodPost, "/oauth/authorize", limitedAuthorization, oauthApprovalTestRequest("ur-cli", "http://127.0.0.1/callback")))

		// an MCP enclave is a device of the network, also for an application
		// that the person let start one before
		enclave := oauthApprovalTestRequest(clientId, redirectUri)
		enclave["scope"] = "mcp:read mcp:enclave"
		if w := self.serve(http.MethodPost, "/oauth/authorize", self.root(), enclave); w.Code == http.StatusForbidden {
			t.Fatalf("a full sign-in approves an enclave's scope: %d %s", w.Code, w.Body.String())
		}
		requireSignInAgain(t, "an enclave's scope", self.serve(http.MethodPost, "/oauth/authorize", limitedAuthorization, enclave))
		// what was approved for another network of the person is not remembered here
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE oauth_consent SET network_id = $2 WHERE client_id = $1`, clientId, server.NewId()))
		})
		requireSignInAgain(t, "an approval for another network", self.serve(http.MethodPost, "/oauth/authorize", limitedAuthorization, narrow))
	})
}

// An account with no way to sign in adds its first one with a limited sign-in,
// and nothing else that asks for a recent one. With one way, adding another is
// refused too.
func TestAnAccountWithNoSignInAddsItsFirstOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer server.Testing_PushSidecarConfig("")()
		self := newRouteAccessDbFixture(tb, ctx)
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateLegacyGuestNetwork(ctx, networkId, userId)
		guest := session.NewByJwt(networkId, userId, "guest", false, false)
		guest.Limited = true
		guestAuthorization := "Bearer " + guest.Testing_Sign()

		for _, route := range Routes() {
			key := routeAccessKey(route)
			if !limitedSignInRefused(key, routeAccessFor(route)) {
				continue
			}
			w, reached := serveStubbed(route, guestAuthorization, nil)
			if key == "POST /auth/add-auth" {
				if !reached {
					tb.Errorf("%s: %d %s, want the handler", key, w.Code, w.Body.String())
				}
			} else if reached {
				tb.Errorf("%s serves a guest's limited sign-in", key)
			}
		}
		requireSignInAgain(tb, "another way to sign in", self.serve(http.MethodPost, "/auth/add-auth", "Bearer "+self.limited(tb), map[string]any{}))
	})
}
