package api

// The api/compute mount (DESIGN-COMPUTE §14.3; CSRV-M12-04): each route of sidecar/handler's frame mounted once; the
// caller resolved from the credential and api's verified state, never the request; the ledger's tables, the
// credential and an unloaded network answered before the frame; and refusals written as the device's api client
// reads them. Pure but for TestComputeApiRoutesServeTheNetworkCredential, which runs on the test stack.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// Replaces one of the mount's reads for the test.
func setComputeApiRead[T any](t *testing.T, read *T, replacement T) {
	t.Helper()
	previous := *read
	*read = replacement
	t.Cleanup(func() {
		*read = previous
	})
}

// A verified state as a test writes it.
type testComputeApiState struct {
	sidecars  map[sidecar.Id]*bridge.SidecarRow
	members   map[sidecar.Id]*bridge.MemberRow
	consented map[sidecar.Id]bool
	rights    map[sidecar.Id]sidecar.MemberRights
}

func (self *testComputeApiState) SidecarRow(sidecarId sidecar.Id) *bridge.SidecarRow {
	return self.sidecars[sidecarId]
}

func (self *testComputeApiState) Member(memberId sidecar.Id) *bridge.MemberRow {
	return self.members[memberId]
}

// What the network's own roles give the member.
func (self *testComputeApiState) GivenRights(memberId sidecar.Id) sidecar.MemberRights {
	return self.rights[memberId]
}

func (self *testComputeApiState) Consented(sidecarId sidecar.Id) bool {
	return self.consented[sidecarId]
}

// A refusal's code and retry from a written answer, and its Retry-After.
func testComputeApiRefusalOf(t *testing.T, w *httptest.ResponseRecorder) (string, int64, string) {
	t.Helper()
	body := struct {
		Code         string `json:"code"`
		RetryAfterMs int64  `json:"retry_after_ms"`
	}{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("the answer's body %q: %v", w.Body.String(), err)
	}
	return body.Code, body.RetryAfterMs, w.Header().Get("Retry-After")
}

// Routes() serves each route of the frame's table once, by the frame's method and path, in the frame's order, and
// the mount names no route the table lacks.
func TestComputeApiRoutesAreMountedOnce(t *testing.T) {
	served := map[string]int{}
	for _, route := range Routes() {
		served[routeAccessKey(route)] += 1
	}
	frame := handler.ComputeApiRoutes(nil)
	mounted := computeApiRoutes()
	if len(mounted) != len(frame) {
		t.Fatalf("the mount holds %d routes, the frame %d", len(mounted), len(frame))
	}
	for i, route := range frame {
		key := route.Method + " " + route.Path
		if served[key] != 1 {
			t.Errorf("%s is served %d times", key, served[key])
		}
		if routeAccessKey(mounted[i]) != key {
			t.Errorf("the mount's route %d is %s, the frame's %s", i, routeAccessKey(mounted[i]), key)
		}
		if key != "POST /compute/paygo" && !slices.Contains(computeApiRouteKeys, key) {
			t.Errorf("%s is no route route_authz_compute_test.go names", key)
		}
	}
}

// The caller comes from the credential and the verified state: a bound sidecar's token is that sidecar, with its
// member, role, tags, marks and consent from the state; the network's credential is the network's, its member's role
// read, an Owner for a personal network's own; an API key short of billing is an agent's; a client bound to no
// sidecar, or one the state does not admit, is refused; and a network whose state is not loaded answers 503.
func TestComputeApiCallerResolvesTheSidecar(t *testing.T) {
	networkId := server.NewId()
	clientId := server.NewId()
	sidecarId := server.NewId()
	memberId := server.NewId()
	adminMemberId := server.NewId()
	billingMemberId := server.NewId()
	state := &testComputeApiState{
		sidecars: map[sidecar.Id]*bridge.SidecarRow{
			sidecarId: {MemberId: memberId.Bytes()},
		},
		members: map[sidecar.Id]*bridge.MemberRow{
			memberId: {Role: bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN},
		},
		consented: map[sidecar.Id]bool{sidecarId: true},
	}
	loaded := true
	team := false
	setComputeApiRead(t, &computeApiClientSidecar, func(ctx context.Context, callerNetworkId server.Id, callerClientId server.Id) (server.Id, bool) {
		return sidecarId, callerNetworkId == networkId && callerClientId == clientId
	})
	setComputeApiRead(t, &computeApiVerifiedState, func(stateNetworkId server.Id) (handler.ComputeApiVerifiedState, bool) {
		if !loaded || stateNetworkId != networkId {
			return nil, false
		}
		return state, true
	})
	setComputeApiRead(t, &computeApiMemberAccess, func(ctx context.Context, roleNetworkId server.Id, roleMemberId server.Id) (bridge.MemberRole, sidecar.MemberRights, bool) {
		if roleNetworkId == networkId && roleMemberId == adminMemberId {
			return bridge.MemberRole_MEMBER_ROLE_ADMIN, 0, true
		}
		if roleNetworkId == networkId && roleMemberId == billingMemberId {
			return bridge.MemberRole_MEMBER_ROLE_MEMBER, sidecar.MemberRightRead | sidecar.MemberRightBilling, true
		}
		return bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED, 0, false
	})
	setComputeApiRead(t, &computeApiNetworkBilling, func(ctx context.Context, billingNetworkId server.Id) model.ComputeNetworkBilling {
		return model.ComputeNetworkBilling{Team: team}
	})
	// a network whose log and storage are hosted; Community's callers are sidecar_handler_mount_community_test.go's
	setComputeApiRead(t, &computeApiNetworkCommunity, func(ctx context.Context, localNetworkId server.Id) bool { return false })
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	callerOf := func(byJwt *session.ByJwt, edit func(clientSession *session.ClientSession)) (*handler.ComputeApiCaller, *computeApiMountRefusal) {
		clientSession := session.Testing_CreateClientSession(context.Background(), byJwt)
		defer clientSession.Cancel()
		if edit != nil {
			edit(clientSession)
		}
		return mount.callerOf(clientSession)
	}
	network := session.NewByJwt(networkId, server.NewId(), "compute-api", false, false)

	// a bound sidecar's strict_exp token
	strict := network.Client(server.NewId(), clientId)
	strict.SetStrictExp(true)
	caller, refusal := callerOf(strict, nil)
	if refusal != nil || caller.Credential != handler.ComputeApiCredentialSidecar || caller.NetworkId != networkId ||
		caller.SidecarId == nil || *caller.SidecarId != sidecarId || caller.MemberId == nil || *caller.MemberId != memberId ||
		caller.Role != bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN || !caller.Consented || caller.Tagged || !caller.MayBuy() {
		t.Fatalf("a bound sidecar's token: %+v, %+v", caller, refusal)
	}
	// its state says what it is: tagged, it buys nothing
	state.sidecars[sidecarId].TagIds = [][]byte{server.NewId().Bytes()}
	if caller, refusal := callerOf(strict, nil); refusal != nil || !caller.Tagged || caller.MemberId != nil || caller.MayBuy() {
		t.Fatalf("a tagged sidecar's token: %+v, %+v", caller, refusal)
	}
	state.sidecars[sidecarId].TagIds = nil

	// the network's own credential: a personal network's Owner, a team member's role, a team's with no member none
	if caller, refusal := callerOf(network, nil); refusal != nil || caller.Credential != handler.ComputeApiCredentialNetwork ||
		caller.Role != bridge.MemberRole_MEMBER_ROLE_OWNER || caller.MemberId != nil || caller.SidecarId != nil || !caller.MayBuy() {
		t.Fatalf("a personal network's credential: %+v, %+v", caller, refusal)
	}
	team = true
	member := session.NewByJwt(networkId, server.NewId(), "compute-api", false, false)
	member.MemberId = &adminMemberId
	if caller, refusal := callerOf(member, nil); refusal != nil || caller.Credential != handler.ComputeApiCredentialNetwork ||
		caller.Role != bridge.MemberRole_MEMBER_ROLE_ADMIN || caller.MemberId == nil || *caller.MemberId != adminMemberId || caller.MayBuy() || !caller.SeesNetwork() {
		t.Fatalf("a team Admin's credential: %+v, %+v", caller, refusal)
	}
	if caller, refusal := callerOf(network, nil); refusal != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED || caller.SeesNetwork() {
		t.Fatalf("a team's credential naming no member: %+v, %+v", caller, refusal)
	}
	// a Member whose own role gives billing buys as a Billing admin does, by either credential
	holder := session.NewByJwt(networkId, server.NewId(), "compute-api", false, false)
	holder.MemberId = &billingMemberId
	if caller, refusal := callerOf(holder, nil); refusal != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_MEMBER ||
		caller.Rights != sidecar.MemberRightRead|sidecar.MemberRightBilling || !caller.MayBuy() || !caller.SeesNetwork() {
		t.Fatalf("a Member with billing: %+v, %+v", caller, refusal)
	}
	state.members[memberId].Role = bridge.MemberRole_MEMBER_ROLE_MEMBER
	if caller, refusal := callerOf(strict, nil); refusal != nil || caller.Rights != 0 || caller.MayBuy() {
		t.Fatalf("the device of a Member without rights: %+v, %+v", caller, refusal)
	}
	state.rights = map[sidecar.Id]sidecar.MemberRights{memberId: sidecar.MemberRightRead | sidecar.MemberRightBilling}
	if caller, refusal := callerOf(strict, nil); refusal != nil || caller.Rights != sidecar.MemberRightRead|sidecar.MemberRightBilling || !caller.MayBuy() {
		t.Fatalf("the device of a Member with billing: %+v, %+v", caller, refusal)
	}
	state.members[memberId].Role, state.rights = bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, nil

	unknownMemberId := server.NewId()
	unknown := session.NewByJwt(networkId, server.NewId(), "compute-api", false, false)
	unknown.MemberId = &unknownMemberId
	if caller, refusal := callerOf(unknown, nil); refusal != nil || caller.Role != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED || caller.SeesNetwork() {
		t.Fatalf("a credential whose membership does not read: %+v, %+v", caller, refusal)
	}
	team = false

	// API keys: a legacy key or one scoped all is the network's; one scoped short of billing is an agent's
	for label, scopes := range map[string][]string{"a legacy key": nil, "a key scoped all": {model.ApiKeyScopeAll}} {
		if caller, refusal := callerOf(network, func(clientSession *session.ClientSession) {
			clientSession.ApiKeyAuthenticated = true
			clientSession.ApiKeyScopes = scopes
		}); refusal != nil || caller.Credential != handler.ComputeApiCredentialNetwork {
			t.Fatalf("%s: %+v, %+v", label, caller, refusal)
		}
	}
	if caller, refusal := callerOf(network, func(clientSession *session.ClientSession) {
		clientSession.ApiKeyAuthenticated = true
		clientSession.ApiKeyScopes = []string{model.ApiKeyScopePolicyRead}
	}); refusal != nil || caller.Credential != handler.ComputeApiCredentialAgent || caller.MayBuy() || caller.SeesNetwork() {
		t.Fatalf("a key scoped policy:read: %+v, %+v", caller, refusal)
	}

	// a client bound to no sidecar, and a sidecar the state does not admit, are refused
	other := network.Client(server.NewId(), server.NewId())
	other.SetStrictExp(true)
	if caller, refusal := callerOf(other, nil); caller != nil || refusal == nil || refusal.status != http.StatusForbidden || refusal.code != handler.ComputeApiRefusalCredentialRefused {
		t.Fatalf("an unbound client: %+v, %+v", caller, refusal)
	}
	state.sidecars[sidecarId].RevokedAt = 1
	if caller, refusal := callerOf(strict, nil); caller != nil || refusal == nil || refusal.status != http.StatusForbidden || refusal.code != handler.ComputeApiRefusalCredentialRefused {
		t.Fatalf("a revoked sidecar: %+v, %+v", caller, refusal)
	}
	state.sidecars[sidecarId].RevokedAt = 0

	// a network whose verified state is not loaded is never an allow
	loaded = false
	if caller, refusal := callerOf(strict, nil); caller != nil || refusal == nil || refusal.status != http.StatusServiceUnavailable ||
		refusal.code != computeApiRefusalUnavailable || refusal.retryAfter != time.Second {
		t.Fatalf("an unloaded network: %+v, %+v", caller, refusal)
	}
}

// TIER-6's purchase from a terminal, the first word of its network to this process since it started: the request waits
// for the state that it had loaded, for no longer than the settings say, and is refused only past that.
func TestComputeApiCallerWaitsForItsNetworksState(t *testing.T) {
	networkId, clientId, sidecarId, memberId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	state := &testComputeApiState{
		sidecars: map[sidecar.Id]*bridge.SidecarRow{sidecarId: {MemberId: memberId.Bytes()}},
		members:  map[sidecar.Id]*bridge.MemberRow{memberId: {Role: bridge.MemberRole_MEMBER_ROLE_OWNER}},
	}
	loaded := false
	setComputeApiRead(t, &computeApiClientSidecar, func(context.Context, server.Id, server.Id) (server.Id, bool) { return sidecarId, true })
	setComputeApiRead(t, &computeApiVerifiedState, func(server.Id) (handler.ComputeApiVerifiedState, bool) { return state, loaded })
	setComputeApiRead(t, &computeApiNetworkCommunity, func(context.Context, server.Id) bool { return false })
	settings := DefaultComputeApiMountSettings()
	mount := &computeApiMount{settings: settings}
	for _, test := range []struct {
		label  string
		loaded bool
		loads  bool
		wait   time.Duration
		waits  int
		status int
	}{
		{label: "a network that loads while its device waits", loads: true, wait: time.Minute, waits: 1},
		{label: "a network that does not load", wait: time.Minute, waits: 1, status: http.StatusServiceUnavailable},
		{label: "settings that wait for nothing", loads: true, status: http.StatusServiceUnavailable},
		{label: "a network that is loaded", loaded: true, wait: time.Minute},
	} {
		loaded, settings.StateWait = test.loaded, test.wait
		waits := 0
		setComputeApiRead(t, &computeApiAwaitState, func(ctx context.Context, awaited server.Id) bool {
			waits += 1
			deadline, bounded := ctx.Deadline()
			if awaited != networkId || !bounded || test.wait < time.Until(deadline) {
				t.Errorf("%s: waits for %s until %s, %t", test.label, awaited, deadline, bounded)
			}
			loaded = test.loads
			return test.loads
		})
		byJwt := session.NewByJwt(networkId, server.NewId(), "compute-api", false, false).Client(server.NewId(), clientId)
		byJwt.SetStrictExp(true)
		clientSession := session.Testing_CreateClientSession(t.Context(), byJwt)
		caller, refusal := mount.callerOf(clientSession)
		clientSession.Cancel()
		status := 0
		if refusal != nil {
			status = refusal.status
		}
		if waits != test.waits || status != test.status || (caller != nil && caller.MayBuy()) != (test.status == 0) {
			t.Errorf("%s: waited %d times, caller %+v, refusal %+v", test.label, waits, caller, refusal)
		}
	}
}

// While this binary does not link the ledger's tables, each route answers 503 unavailable with a minute's
// Retry-After, before any credential is read: a credential that would not authenticate gets the same answer.
func TestComputeApiMountAnswersUnavailableWithoutTheLedger(t *testing.T) {
	setComputeApiRead(t, &computeApiLedgerLinked, func() bool { return false })
	byKey := computeApiRoutesByKey(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, key := range append(slices.Clone(computeApiRouteKeys), "POST /compute/paygo") {
		method, path, _ := strings.Cut(key, " ")
		for _, authorization := range []string{"", "Bearer not-a-token"} {
			r := httptest.NewRequest(method, path, strings.NewReader(`{}`))
			r.RemoteAddr = "198.51.100.44:4000"
			if authorization != "" {
				r.Header.Set("Authorization", authorization)
			}
			w := httptest.NewRecorder()
			router.NewRouter(ctx, []*router.Route{byKey[key]}).ServeHTTP(w, r)
			code, retryAfterMs, retryAfter := testComputeApiRefusalOf(t, w)
			if w.Code != http.StatusServiceUnavailable || code != computeApiRefusalUnavailable || retryAfterMs != 60000 || retryAfter != "60" {
				t.Errorf("%s with %q: %d %s %d %q", key, authorization, w.Code, code, retryAfterMs, retryAfter)
			}
			cache := "no-store"
			if path == "/compute/tiers" {
				cache = "private, no-store"
			}
			if w.Header().Get("Cache-Control") != cache || w.Header().Get("Content-Type") != "application/json" {
				t.Errorf("%s: headers %v", key, w.Header())
			}
		}
	}
}

// A refusal is written as the device's api client reads one: its status, its JSON code and retry, Retry-After in
// whole seconds rounded up, never cached; an answer with no retry sends no Retry-After.
func TestComputeApiMountWritesRefusalsAsTheClientReadsThem(t *testing.T) {
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	w := httptest.NewRecorder()
	mount.writeRefusal(w, &computeApiMountRefusal{status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, retryAfter: 1500 * time.Millisecond})
	if code, retryAfterMs, retryAfter := testComputeApiRefusalOf(t, w); w.Code != http.StatusServiceUnavailable || code != "unavailable" || retryAfterMs != 1500 || retryAfter != "2" {
		t.Errorf("a 503: %d %s %d %q", w.Code, code, retryAfterMs, retryAfter)
	}
	w = httptest.NewRecorder()
	mount.writeRefusal(w, &computeApiMountRefusal{status: http.StatusUnauthorized, code: computeApiRefusalUnauthenticated})
	if code, retryAfterMs, retryAfter := testComputeApiRefusalOf(t, w); w.Code != http.StatusUnauthorized || code != "unauthenticated" || retryAfterMs != 0 || retryAfter != "" {
		t.Errorf("a 401: %d %s %d %q", w.Code, code, retryAfterMs, retryAfter)
	}
	// a handler's own refusal through the frame, its retry repeated
	w = httptest.NewRecorder()
	mount.writeAnswer(w, &handler.ComputeApiAnswer{Status: http.StatusTooManyRequests, Body: []byte(`{"code":"rate_limited","retry_after_ms":3600000}`)})
	if code, _, retryAfter := testComputeApiRefusalOf(t, w); w.Code != http.StatusTooManyRequests || code != "rate_limited" || retryAfter != "3600" {
		t.Errorf("a handler's 429: %d %s %q", w.Code, code, retryAfter)
	}
	// a success carries no Retry-After, whatever its body names
	w = httptest.NewRecorder()
	mount.writeAnswer(w, &handler.ComputeApiAnswer{Status: http.StatusOK, Body: []byte(`{"retry_after_ms":5}`)})
	if w.Code != http.StatusOK || w.Header().Get("Retry-After") != "" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("a success: %d %v", w.Code, w.Header())
	}
}

// End to end through the router api serves, on the test stack, with the ledger's tables taken as linked: the
// network's root token and a legacy API key reach the frame as the network's Owner, which answers each unbuilt route
// not_built; a client token bound to no sidecar is refused credential_refused, no credential unauthenticated, and a
// body past the frame's bound bad_request.
func TestComputeApiRoutesServeTheNetworkCredential(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		setComputeApiRead(t, &computeApiLedgerLinked, func() bool { return true })
		self := newRouteAccessDbFixture(t, ctx)
		_, clientToken := self.mintClient(t, self.root(), nil)
		serve := func(method string, path string, authorization string, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.RemoteAddr = "198.51.100.45:4000"
			if authorization != "" {
				r.Header.Set("Authorization", authorization)
			}
			w := httptest.NewRecorder()
			self.router.ServeHTTP(w, r)
			return w
		}
		for _, credential := range []struct{ name, authorization string }{
			{name: "network sign-in", authorization: self.root()},
			{name: "network API key", authorization: "Bearer " + self.apiKey},
		} {
			// Provider questions require a verified member device even for an owner.
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				if w := serve(method, "/compute/overruns", credential.authorization, ""); w.Code != http.StatusForbidden {
					t.Errorf("%s %s authorized provider questions: %d", credential.name, method, w.Code)
				}
			}
			// Invalid input reaches validation only after the caller passes authorization.
			for _, request := range []struct{ method, path, body string }{
				{method: http.MethodGet, path: "/compute/balance?unexpected=1"},
				{method: http.MethodGet, path: "/compute/balance?with=charges"},
				{method: http.MethodGet, path: "/compute/charges?limit=0"},
				{method: http.MethodGet, path: "/compute/statement"},
				{method: http.MethodGet, path: "/compute/statement?month=2026-12&part=rows"},
				{method: http.MethodPost, path: "/compute/terms", body: "{}"},
			} {
				w := serve(request.method, request.path, credential.authorization, request.body)
				if code, _, _ := testComputeApiRefusalOf(t, w); w.Code != http.StatusBadRequest || code != handler.ComputeApiRefusalBadRequest {
					t.Errorf("%s %s with %s: %d %s", request.method, request.path, credential.name, w.Code, w.Body.String())
				}
			}
		}
		if w := serve(http.MethodGet, "/compute/balance", "Bearer "+clientToken, ""); w.Code != http.StatusForbidden {
			t.Errorf("an unbound client's balance: %d %s", w.Code, w.Body.String())
		} else if code, _, _ := testComputeApiRefusalOf(t, w); code != handler.ComputeApiRefusalCredentialRefused {
			t.Errorf("an unbound client's balance: %s", code)
		}
		if w := serve(http.MethodGet, "/compute/balance", "", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("no credential: %d %s", w.Code, w.Body.String())
		} else if code, _, _ := testComputeApiRefusalOf(t, w); code != computeApiRefusalUnauthenticated {
			t.Errorf("no credential: %s", code)
		}
		// a person with no sign-in is asked to add one before Stripe is, and one with a sign-in is not
		for _, guest := range []bool{true, false} {
			setComputeApiRead(t, &computeApiBuyerIsGuest, func(*session.ClientSession) bool { return guest })
			for _, body := range []string{`{"credits":25}`, `{"tier":1}`} {
				w := serve(http.MethodPost, "/compute/checkout", self.root(), body)
				if code, _, _ := testComputeApiRefusalOf(t, w); (code == controller.PurchaseErrorCodeGuestSignInRequired) != guest || w.Code == http.StatusOK {
					t.Errorf("a checkout of %s, guest %t: %d %s", body, guest, w.Code, w.Body.String())
				}
			}
		}
		long := `{"lot_id":"` + strings.Repeat("a", handler.DefaultComputeApiSettings().BodyMaxByteCount) + `"}`
		if w := serve(http.MethodPost, "/compute/refund", self.root(), long); w.Code != http.StatusBadRequest {
			t.Errorf("a body past its bound: %d %s", w.Code, w.Body.String())
		} else if code, _, _ := testComputeApiRefusalOf(t, w); code != handler.ComputeApiRefusalBadRequest {
			t.Errorf("a body past its bound: %s", code)
		}
	})
}

// The setup is a person's own: from ur.io's page, or from an app or ur, which send no Origin and need a full sign-in.
// Another site's page, one that hides its site, and every other credential are refused wherever they call from.
func TestComputeApiPaygoWebOrigin(t *testing.T) {
	mount := &computeApiMount{settings: DefaultComputeApiMountSettings()}
	page, none := []string{"https://ur.io"}, []string(nil)
	signIn := func(origin []string, role bridge.MemberRole, change func(client *session.ClientSession)) *handler.ComputeApiCaller {
		client := session.Testing_CreateClientSession(context.Background(), session.NewByJwt(server.NewId(), server.NewId(), "paygo", false, false))
		defer client.Cancel()
		if change != nil {
			change(client)
		}
		header := http.Header{}
		if origin != nil {
			header["Origin"] = origin
		}
		caller := &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialNetwork, Role: role, NetworkId: client.ByJwt.NetworkId}
		mount.paygoWebCaller(client, caller, header)
		if caller.WebSignedIn && (caller.MemberId == nil || *caller.MemberId != client.ByJwt.UserId) {
			t.Fatalf("the payer isn't who signed in: %+v", caller)
		}
		return caller
	}
	owner := bridge.MemberRole_MEMBER_ROLE_OWNER
	for _, test := range []struct {
		name   string
		origin []string
		want   bool
	}{
		{"ur.io's page", page, true}, {"an app", none, true},
		{"another site", []string{"https://example.org"}, false}, {"ur.io by http", []string{"http://ur.io"}, false},
		{"a site under ur.io", []string{"https://a.ur.io"}, false}, {"an empty one", []string{""}, false}, {"a hidden one", []string{"null"}, false},
		{"ur.io twice", []string{"https://ur.io", "https://ur.io"}, false}, {"ur.io and another", []string{"https://ur.io", "https://example.org"}, false},
	} {
		if caller := signIn(test.origin, owner, nil); caller.WebSignedIn != test.want {
			t.Errorf("%s: %+v", test.name, caller)
		}
	}
	id := server.NewId()
	for name, change := range map[string]func(client *session.ClientSession){
		"an API key":            func(client *session.ClientSession) { client.ApiKeyAuthenticated = true },
		"an API key's sign-in":  func(client *session.ClientSession) { client.ByJwt.ApiKeyId = &id },
		"a one-command token":   func(client *session.ClientSession) { client.UnsignedIdentity = true },
		"a device's sign-in":    func(client *session.ClientSession) { client.ByJwt.ClientId = &id },
		"a sidecar's":           func(client *session.ClientSession) { client.ByJwt.StrictExp = true },
		"a guest":               func(client *session.ClientSession) { client.ByJwt.GuestMode = true },
		"a guest beside others": func(client *session.ClientSession) { client.ByJwt.LagGuest = true },
		"nobody":                func(client *session.ClientSession) { client.ByJwt.UserId = server.Id{} },
	} {
		for _, origin := range [][]string{page, none} {
			if caller := signIn(origin, owner, change); caller.WebSignedIn {
				t.Errorf("%s from %q: %+v", name, origin, caller)
			}
		}
	}
	// a limited sign-in: the route refuses it before this, from the page too
	if signIn(none, owner, func(client *session.ClientSession) { client.ByJwt.Limited = true }).WebSignedIn {
		t.Error("a limited sign-in without an Origin")
	}
	// one with no member is a personal network's, whose person is its Owner
	for _, origin := range [][]string{page, none} {
		for _, role := range []bridge.MemberRole{bridge.MemberRole_MEMBER_ROLE_MEMBER, bridge.MemberRole_MEMBER_ROLE_ADMIN, bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED} {
			if signIn(origin, role, nil).WebSignedIn {
				t.Errorf("role %s from %q", role, origin)
			}
		}
	}
	if (&computeApiMount{settings: &ComputeApiMountSettings{}}).paygoOrigin(&session.ClientSession{ByJwt: &session.ByJwt{}}, http.Header{"Origin": {""}}) {
		t.Error("no site is set, and an empty Origin matched it")
	}
}

// A compute plan is not sold to a network the check refuses, and nothing is where the check does not read: no checkout
// starts, and the sheet's sales are closed, a store's among them, with the reason beside. Credits are sold all the same.
func TestComputePlanSaleFollowsWhoHoldsTheLog(t *testing.T) {
	for body, plan := range map[string]bool{
		`{"tier":1}`: true, `{"credits":0,"tier": 2}`: true, `{"tier":"1"}`: true, `{"credits":25}`: false, `{"credits":25,"tier":0}`: false,
		`{"tier":null}`: false, `{}`: false, ``: false, `[]`: false,
	} {
		if computeApiBuysPlan([]byte(body)) != plan {
			t.Errorf("%s asks for a plan %t", body, !plan)
		}
	}
	sheet := computeApiPlansNotForSale(&handler.ComputeApiAnswer{Status: http.StatusOK, Body: []byte(`{"sales_open":true,"credit_open":true,"may_buy":true,"plans":[{"plan":"mini","month_nano_usd":9007199254740993}]}`)}, "own_storage")
	read := map[string]json.RawMessage{}
	if err := json.Unmarshal(sheet.Body, &read); err != nil || sheet.Status != http.StatusOK || string(read["sales_open"]) != "false" || string(read["credit_open"]) != "true" ||
		string(read["not_for_sale"]) != `"own_storage"` || string(read["may_buy"]) != "true" || string(read["plans"]) != `[{"plan":"mini","month_nano_usd":9007199254740993}]` {
		t.Errorf("the sheet: %d %s, %v", sheet.Status, sheet.Body, err)
	}
	// no plan is sold to anybody yet: nothing says that moving the files would change it
	closed := &handler.ComputeApiAnswer{Status: http.StatusOK, Body: []byte(`{"sales_open":false,"credit_open":true}`)}
	if answer := computeApiPlansNotForSale(closed, "own_storage"); string(answer.Body) != `{"sales_open":false,"credit_open":true}` {
		t.Errorf("the sheet while no plan is sold: %s", answer.Body)
	}
	home := computeApiSheetWith(&handler.ComputeApiAnswer{Status: http.StatusOK, Body: []byte(`{"sales_open":true}`)}, map[string]any{"storage_stays": true})
	if string(home.Body) != `{"sales_open":true,"storage_stays":true}` {
		t.Errorf("the sheet of a network whose storage stays home: %s", home.Body)
	}
	if broken := computeApiPlansNotForSale(&handler.ComputeApiAnswer{Status: http.StatusOK, Body: []byte(`[]`)}, "own_storage"); broken.Status != http.StatusInternalServerError {
		t.Errorf("a sheet that does not read: %d %s", broken.Status, broken.Body)
	}

	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		setComputeApiRead(t, &computeApiLedgerLinked, func() bool { return true })
		setComputeApiRead(t, &computeApiBuyerIsGuest, func(*session.ClientSession) bool { return false })
		self := newRouteAccessDbFixture(t, ctx)
		var saleErr error
		asked := 0
		setComputeApiRead(t, &computeApiPlanSaleCheck, func(context.Context, server.Id) error {
			asked += 1
			return saleErr
		})
		for _, sale := range []struct {
			err    error
			body   string
			status int
			code   string
			asked  int
		}{
			{err: model.ErrNetworkPlanSaleOwnStorage, body: `{"tier":1}`, status: http.StatusConflict, code: model.NetworkPlanSaleRefusalOwnStorage, asked: 1},
			{err: errors.New("did not read"), body: `{"tier":1}`, status: http.StatusServiceUnavailable, code: computeApiRefusalUnavailable, asked: 1},
			{err: model.ErrNetworkPlanSaleOwnStorage, body: `{"credits":25}`},
		} {
			saleErr, asked = sale.err, 0
			r := httptest.NewRequest(http.MethodPost, "/compute/checkout", strings.NewReader(sale.body))
			r.RemoteAddr = "198.51.100.46:4000"
			r.Header.Set("Authorization", self.root())
			w := httptest.NewRecorder()
			self.router.ServeHTTP(w, r)
			code, _, _ := testComputeApiRefusalOf(t, w)
			if asked != sale.asked || sale.code != "" && (w.Code != sale.status || code != sale.code) || sale.code == "" && code == model.NetworkPlanSaleRefusalOwnStorage {
				t.Errorf("a checkout of %s with %v: %d %s, asked %d times", sale.body, sale.err, w.Code, w.Body.String(), asked)
			}
		}
	})
}
