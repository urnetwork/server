package api

import (
	"context"
	"crypto/sha512"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The route table guard (route_authz.go, AUTHZ1.md). Pure: tokens are signed
// with a key of the test's own, and no request reaches a handler that would read
// the database or redis.

// routeAccessProblems lists every route with no classification, every route
// classified twice, and every classification with no route.
func routeAccessProblems(routes []*router.Route, table map[string]routeAccess) []string {
	problems := []string{}
	seen := map[string]bool{}
	for _, route := range routes {
		key := routeAccessKey(route)
		if seen[key] {
			problems = append(problems, fmt.Sprintf("%s is registered twice", key))
		}
		seen[key] = true
		if _, ok := table[key]; !ok {
			problems = append(problems, fmt.Sprintf("%s has no routeAccessByRoute entry", key))
		}
	}
	for key := range table {
		if !seen[key] {
			problems = append(problems, fmt.Sprintf("routeAccessByRoute entry %s has no route", key))
		}
	}
	slices.Sort(problems)
	return problems
}

// Every route is classified, and every classification names a route. A new
// route fails here until it is added to routeAccessByRoute.
func TestEveryRouteIsClassified(t *testing.T) {
	if problems := routeAccessProblems(Routes(), routeAccessByRoute); 0 < len(problems) {
		t.Fatalf("classify every route by credential (route_authz.go, AUTHZ1.md):\n%s", strings.Join(problems, "\n"))
	}
	for key, access := range routeAccessByRoute {
		if access < routeAccessPublic || routeAccessNetwork < access {
			t.Fatalf("%s has no access class (%d)", key, access)
		}
	}
}

// The guard catches a new route, and until it is classified the route refuses
// client tokens.
func TestAnUnclassifiedRouteFailsTheGuardAndRefusesClientTokens(t *testing.T) {
	unclassified := router.NewRoute("POST", "/network/new-admin-route", func(w http.ResponseWriter, r *http.Request) {})
	problems := routeAccessProblems(append(Routes(), unclassified), routeAccessByRoute)
	if !slices.Equal(problems, []string{"POST /network/new-admin-route has no routeAccessByRoute entry"}) {
		t.Fatalf("problems = %v", problems)
	}
	if !applyRouteAccess([]*router.Route{unclassified})[0].RefusesClientCredentials() {
		t.Fatal("an unclassified route serves client tokens")
	}

	// and a stale entry is caught too
	table := map[string]routeAccess{"GET /no/such/route": routeAccessClient}
	for key, access := range routeAccessByRoute {
		table[key] = access
	}
	if problems := routeAccessProblems(Routes(), table); !slices.Equal(problems, []string{"routeAccessByRoute entry GET /no/such/route has no route"}) {
		t.Fatalf("problems = %v", problems)
	}
}

// routeAccessGated reports whether a class carries the client token gate: the
// network-only routes refuse every client token, and the app admin, own client
// payout and own device routes refuse an Embed network's.
func routeAccessGated(access routeAccess) bool {
	switch access {
	case routeAccessNetwork, routeAccessAppAdmin, routeAccessOwnClientPayout, routeAccessOwnDevice:
		return true
	default:
		return false
	}
}

// Exactly the admin routes, the own client payout routes and the own device
// route carry the client token gate.
func TestOnlyAdminRoutesCarryTheGate(t *testing.T) {
	for _, route := range Routes() {
		access := routeAccessFor(route)
		gated := routeAccessGated(access)
		if route.RefusesClientCredentials() != gated {
			t.Fatalf("%s (access %d): gate = %t, want %t", routeAccessKey(route), access, route.RefusesClientCredentials(), gated)
		}
	}
}

// Exactly the routes outside the public class carry the intended network gate,
// and so does a route not yet classified, which is network only until it is.
func TestEveryCredentialRouteCarriesTheIntendedNetworkGate(t *testing.T) {
	for _, route := range Routes() {
		access := routeAccessFor(route)
		if want := access != routeAccessPublic; route.RefusesIntendedNetworkMismatch() != want {
			t.Fatalf("%s (access %d): intended network gate = %t, want %t", routeAccessKey(route), access, route.RefusesIntendedNetworkMismatch(), want)
		}
	}
	unclassified := router.NewRoute("POST", "/network/new-admin-route", func(w http.ResponseWriter, r *http.Request) {})
	if !applyRouteAccess([]*router.Route{unclassified})[0].RefusesIntendedNetworkMismatch() {
		t.Fatal("an unclassified route has no intended network gate")
	}
}

// The gate reads the header the clients are told to send.
func TestTheRouteTableReadsTheIntendedNetworkHeader(t *testing.T) {
	if session.IntendedNetworkIdHeader != "X-UR-Intended-Network-Id" {
		t.Fatalf("header = %q", session.IntendedNetworkIdHeader)
	}
}

// routeAccessTestPath is a request path the pattern matches.
func routeAccessTestPath(pattern string) string {
	path := strings.ReplaceAll(pattern, "([^/]+)", "x")
	return strings.ReplaceAll(path, `\.`, ".")
}

// Signs and verifies this test's tokens with a secret of its own rather than the
// vault's key. The gates verify a token and never ask which key signed it, so
// they are tested on a machine whose vault holds none.
func useRouteAccessTestKey(t *testing.T) {
	t.Helper()
	secret := sha512.Sum512([]byte("urnetwork synthetic test secret: the api's route gates"))
	t.Cleanup(session.Testing_UseByJwtSharedSecret(secret[:]))
}

type routeAccessTokens struct {
	networkId    server.Id
	networkToken string
	clientToken  string
	apiKey       string
}

func newRouteAccessTokens() *routeAccessTokens {
	networkId := server.NewId()
	network := session.NewByJwt(networkId, server.NewId(), "route-access", false, false)
	return &routeAccessTokens{
		networkId:    networkId,
		networkToken: network.Testing_Sign(),
		clientToken:  network.Client(server.NewId(), server.NewId()).Testing_Sign(),
		// the gate reads only the prefix; the handler looks the key up
		apiKey: "urn_" + strings.Repeat("k", 52),
	}
}

func serveRouteAccess(handler http.Handler, method string, path string, authorization string) *httptest.ResponseRecorder {
	return serveRouteAccessBody(handler, method, path, authorization, `{}`)
}

// serveRouteAccess with a body that the route takes.
func serveRouteAccessBody(handler http.Handler, method string, path string, authorization string, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "198.51.100.41:4000"
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

// Replaces the Embed decision for one test, whose clients are legacy clients until
// it says otherwise (setClientRefusesAdmin).
// setNetworkRefusesClientAdmin replaces the decision for one test with one by
// the token's network alone, the Embed decision.
func setNetworkRefusesClientAdmin(t *testing.T, refuses func(ctx context.Context, networkId server.Id) bool) {
	previous := clientCredentialRefusesAdmin
	clientCredentialRefusesAdmin = func(ctx context.Context, byJwt *session.ByJwt) bool {
		return refuses(ctx, byJwt.NetworkId)
	}
	t.Cleanup(func() {
		clientCredentialRefusesAdmin = previous
	})
	setClientRefusesAdmin(t, func(ctx context.Context, networkId server.Id, clientId server.Id) bool {
		return false
	})
}

// Replaces the client decision for one test.
func setClientRefusesAdmin(t *testing.T, refuses func(ctx context.Context, networkId server.Id, clientId server.Id) bool) {
	previous := clientRefusesAdmin
	clientRefusesAdmin = refuses
	t.Cleanup(func() {
		clientRefusesAdmin = previous
	})
}

// Through the router the API serves, every network-only route answers a
// client token with 403 before its handler, and so does every app admin and
// own client payout route for a network whose client tokens are refused (the
// Embed plan).
func TestAdminRoutesRefuseAClientTokenThroughTheRouter(t *testing.T) {
	useRouteAccessTestKey(t)
	tokens := newRouteAccessTokens()
	refusedNetworks := map[server.Id]bool{}
	setNetworkRefusesClientAdmin(t, func(ctx context.Context, networkId server.Id) bool {
		refusedNetworks[networkId] = true
		return true
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	apiRouter := router.NewRouter(ctx, Routes())

	adminCount := 0
	for _, route := range Routes() {
		access := routeAccessFor(route)
		if !routeAccessGated(access) {
			continue
		}
		adminCount += 1
		w := serveRouteAccess(apiRouter, route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+tokens.clientToken)
		if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage {
			t.Fatalf("%s: client token status = %d body = %q, want 403 refused", routeAccessKey(route), w.Code, w.Body.String())
		}
	}
	if adminCount == 0 {
		t.Fatal("no admin routes")
	}
	if !refusedNetworks[tokens.networkId] {
		t.Fatal("the app admin refusal was not asked about the token's network")
	}
}

// Every gated route serves the network credential, a root token or an API
// key, and a request with no credential, exactly as before: the gate passes
// them to the handler, whose authentication decides. The role gate looks an
// API key up in Postgres (TEAM-M6-03), so the schema is up: a key it does not
// hold has no role there, and goes on to the handler.
func TestAdminRoutesServeTheNetworkCredential(t *testing.T) {
	tokens := newRouteAccessTokens()
	setNetworkRefusesClientAdmin(t, func(ctx context.Context, networkId server.Id) bool {
		return true
	})

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		for _, route := range Routes() {
			access := routeAccessFor(route)
			if !routeAccessGated(access) {
				continue
			}
			reached := false
			stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			})
			ctx, cancel := context.WithCancel(context.Background())
			routeRouter := router.NewRouter(ctx, []*router.Route{stubbed})
			for name, authorization := range map[string]string{
				"root token":    "Bearer " + tokens.networkToken,
				"api key":       "Bearer " + tokens.apiKey,
				"no credential": "",
			} {
				reached = false
				w := serveRouteAccess(routeRouter, route.Method(), routeAccessTestPath(route.Pattern()), authorization)
				if !reached || w.Code != http.StatusOK {
					t.Fatalf("%s: %s status = %d, handler ran = %t; want the handler", routeAccessKey(route), name, w.Code, reached)
				}
			}
			reached = false
			if w := serveRouteAccess(routeRouter, route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+tokens.clientToken); reached || w.Code != http.StatusForbidden {
				t.Fatalf("%s: client token status = %d, handler ran = %t; want 403", routeAccessKey(route), w.Code, reached)
			}
			cancel()
		}
	})
}

// The app admin routes keep serving the URnetwork apps' client tokens on a
// network that does not refuse them, and the own client payout routes keep
// serving the provider apps', while the network-only routes refuse every
// client token.
func TestAppAdminRoutesServeAClientTokenOfAnOrdinaryNetwork(t *testing.T) {
	useRouteAccessTestKey(t)
	tokens := newRouteAccessTokens()
	setNetworkRefusesClientAdmin(t, func(ctx context.Context, networkId server.Id) bool {
		return false
	})

	for _, route := range Routes() {
		access := routeAccessFor(route)
		if !routeAccessGated(access) {
			continue
		}
		reached := false
		stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
			reached = true
			w.WriteHeader(http.StatusOK)
		})
		ctx, cancel := context.WithCancel(context.Background())
		w := serveRouteAccess(router.NewRouter(ctx, []*router.Route{stubbed}), route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+tokens.clientToken)
		cancel()
		switch access {
		case routeAccessAppAdmin, routeAccessOwnClientPayout, routeAccessOwnDevice:
			if !reached || w.Code != http.StatusOK {
				t.Fatalf("%s: client token status = %d, handler ran = %t; want the handler", routeAccessKey(route), w.Code, reached)
			}
		case routeAccessNetwork:
			if reached || w.Code != http.StatusForbidden {
				t.Fatalf("%s: client token status = %d, handler ran = %t; want 403", routeAccessKey(route), w.Code, reached)
			}
		}
	}
}

// Every other route serves a client token: the model limits the own-client
// routes, and the rest act for the caller or need no credential.
func TestNonAdminRoutesServeAClientToken(t *testing.T) {
	useRouteAccessTestKey(t)
	tokens := newRouteAccessTokens()
	for _, route := range Routes() {
		access := routeAccessFor(route)
		if routeAccessGated(access) {
			continue
		}
		reached := false
		stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
			reached = true
			w.WriteHeader(http.StatusOK)
		})
		ctx, cancel := context.WithCancel(context.Background())
		w := serveRouteAccess(router.NewRouter(ctx, []*router.Route{stubbed}), route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+tokens.clientToken)
		cancel()
		if !reached || w.Code != http.StatusOK {
			t.Fatalf("%s: client token status = %d, handler ran = %t; want the handler", routeAccessKey(route), w.Code, reached)
		}
	}
}

// The routes that hand out a network credential, or the means to sign in as
// the network, are network only: while any of them served a client token, a
// client token could become the network and every other refusal would be
// moot. So are account deletion and a sign-in method's removal. The sdk has
// sent the network credential on the sign-in ones since 2026-10-09, and they
// left the app admin class in decision 1, step 1 (AUTHZ1.md).
func TestCredentialMintingRoutesAreAdminRoutes(t *testing.T) {
	for key, want := range map[string]routeAccess{
		"POST /account/api-key":        routeAccessNetwork,
		"POST /auth/network-refresh":   routeAccessNetwork,
		"POST /oauth/authorize":        routeAccessNetwork,
		"POST /device/add":             routeAccessNetwork,
		"POST /network/remove-clients": routeAccessNetwork,
		"POST /network/auth-keys":      routeAccessNetwork,
		// a team's SCIM bearer, with which its IdP denies members (§7.6; QD-828)
		"POST /network/scim-token": routeAccessNetwork,
		// whether a team signs in only through its IdP (§7.6)
		"POST /network/sso-required":       routeAccessNetwork,
		"POST /network/idp":                routeAccessNetwork,
		"POST /network/idp-remove":         routeAccessNetwork,
		"POST /auth/code-create":           routeAccessNetwork,
		"POST /auth/add-auth":              routeAccessNetwork,
		"POST /auth/remove-auth":           routeAccessNetwork,
		"POST /auth/generate-seedphrase":   routeAccessNetwork,
		"POST /auth/regenerate-seedphrase": routeAccessNetwork,
		"POST /auth/network-delete":        routeAccessNetwork,
		"POST /network/team-delete":        routeAccessNetwork,
		"POST /network/auth-client":        routeAccessOwnClient,
		"POST /network/remove-client":      routeAccessOwnClient,
	} {
		if got := routeAccessByRoute[key]; got != want {
			t.Fatalf("%s access = %d, want %d", key, got, want)
		}
	}
}

// The provider payout of a client's own client, its subnet wallet mapping, the
// mapping's consent, the wallet read and its fleet binding, is refused to the
// client token of an Embed network and served to an ordinary network's, which
// the provider apps send (AUTHZ1.md, decision 3). So are a device's own part of
// a Top 200 claim (its pending binding, its signature on it, its binding on
// chain and its leave) and the claim relay, whose claims only ever pay the
// network's own consented coldkeys: the apps show its status and tap Claim now
// on a device (apple BTEASY.md, Claim relay). The network-wide payout routes
// stay network only, and the network credential reaches every one.
func TestOwnClientPayoutRoutesRefuseOnlyAnEmbedNetworksClientToken(t *testing.T) {
	useRouteAccessTestKey(t)
	payoutRoutes := []string{
		"POST /sn/wallet",
		"POST /sn/wallet/consent",
		"GET /sn/wallet",
		"POST /sn/head/binding",
		"GET /sn/fleet/device",
		"POST /sn/fleet/device/signature",
		"GET /sn/fleet/device/binding",
		"POST /sn/fleet/device/leave",
		"GET /sn/claim-relay",
		"POST /sn/claim-relay/claim-now",
	}
	for key, access := range routeAccessByRoute {
		if (access == routeAccessOwnClientPayout) != slices.Contains(payoutRoutes, key) {
			t.Fatalf("%s access = %d; the own client payout routes are %v", key, access, payoutRoutes)
		}
	}
	for _, key := range []string{
		"POST /sn/wallet/network-consent",
		"POST /sn/wallet/hotkey-consent",
		"POST /sn/wallet/hotkey-delegation",
		"POST /account/payout-wallet",
		// the network's own part of a Top 200 claim
		"GET /sn/fleet/claim",
		"POST /sn/fleet/authorization",
		"POST /sn/fleet/hotkey-signatures",
		"POST /sn/fleet/top-up",
	} {
		if access := routeAccessByRoute[key]; access != routeAccessNetwork && access != routeAccessAppAdmin {
			t.Fatalf("%s access = %d, want an admin class", key, access)
		}
	}

	tokens := newRouteAccessTokens()
	embedNetworks := map[server.Id]bool{}
	askedNetworks := map[server.Id]bool{}
	setNetworkRefusesClientAdmin(t, func(ctx context.Context, networkId server.Id) bool {
		askedNetworks[networkId] = true
		return embedNetworks[networkId]
	})

	served := 0
	for _, route := range Routes() {
		if routeAccessFor(route) != routeAccessOwnClientPayout {
			continue
		}
		served += 1
		reached := false
		stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
			reached = true
			w.WriteHeader(http.StatusOK)
		})
		ctx, cancel := context.WithCancel(context.Background())
		routeRouter := router.NewRouter(ctx, []*router.Route{stubbed})
		path := routeAccessTestPath(route.Pattern())

		// an ordinary network: the provider app's client token reaches the handler
		embedNetworks[tokens.networkId] = false
		reached = false
		if w := serveRouteAccess(routeRouter, route.Method(), path, "Bearer "+tokens.clientToken); !reached || w.Code != http.StatusOK {
			t.Fatalf("%s: client token of an ordinary network status = %d, handler ran = %t; want the handler", routeAccessKey(route), w.Code, reached)
		}

		// an Embed network: 403 before the handler, whose credential still works
		embedNetworks[tokens.networkId] = true
		reached = false
		w := serveRouteAccess(routeRouter, route.Method(), path, "Bearer "+tokens.clientToken)
		if reached || w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage {
			t.Fatalf("%s: client token of an Embed network status = %d body = %q, handler ran = %t; want 403 refused", routeAccessKey(route), w.Code, w.Body.String(), reached)
		}
		for name, authorization := range map[string]string{
			"root token": "Bearer " + tokens.networkToken,
			"api key":    "Bearer " + tokens.apiKey,
		} {
			reached = false
			if w := serveRouteAccess(routeRouter, route.Method(), path, authorization); !reached || w.Code != http.StatusOK {
				t.Fatalf("%s: %s of an Embed network status = %d, handler ran = %t; want the handler", routeAccessKey(route), name, w.Code, reached)
			}
		}
		cancel()
	}
	if served != len(payoutRoutes) {
		t.Fatalf("served %d own client payout routes, want %d", served, len(payoutRoutes))
	}
	if !askedNetworks[tokens.networkId] {
		t.Fatal("the payout refusal was not asked about the token's network")
	}
}

// Windows' and Linux's apps hold their device's client alone after a restart,
// and mint it admin_refused: the question whether the network has Sidecar takes
// it, as no route that administers does. A client that is no device of the
// network's own people is refused before the handler.
func TestTheOwnDeviceRouteTakesADesktopAppsClient(t *testing.T) {
	useRouteAccessTestKey(t)
	// the device's client is admin_refused, and a pair alone signs its token
	t.Cleanup(session.Testing_AddByJwtPair())
	refusesClients, refusesAdmin := false, true
	setNetworkRefusesClientAdmin(t, func(context.Context, server.Id) bool { return refusesClients })
	setClientRefusesAdmin(t, func(context.Context, server.Id, server.Id) bool { return refusesAdmin })

	network := session.NewByJwt(server.NewId(), server.NewId(), "route-access", false, false)
	device := network.Client(server.NewId(), server.NewId())
	device.AdminRefused, device.RootClientId = true, device.ClientId
	child := network.Client(server.NewId(), server.NewId())
	child.RootClientId = device.ClientId

	keys := []string{}
	for _, route := range Routes() {
		if routeAccessFor(route) != routeAccessOwnDevice {
			continue
		}
		keys = append(keys, routeAccessKey(route))
		reached := false
		stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
			reached = true
			w.WriteHeader(http.StatusOK)
		})
		ctx, cancel := context.WithCancel(context.Background())
		routeRouter := router.NewRouter(ctx, []*router.Route{stubbed})
		for _, c := range []struct {
			what           string
			byJwt          *session.ByJwt
			refusesClients bool
			reaches        bool
		}{
			{"the account's sign-in", network, false, true},
			{"a device's client", device, false, true},
			{"a child of that client", child, false, false},
			{"the account's sign-in of an Embed network", network, true, true},
			{"a client of an Embed network", device, true, false},
		} {
			reached, refusesClients = false, c.refusesClients
			w := serveRouteAccess(routeRouter, route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+c.byJwt.Testing_Sign())
			if reached != c.reaches {
				t.Errorf("%s: %s: handler ran = %t, want %t (status %d)", routeAccessKey(route), c.what, reached, c.reaches, w.Code)
			}
			if !c.reaches && (w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage) {
				t.Errorf("%s: %s: status = %d body = %q, want 403 refused", routeAccessKey(route), c.what, w.Code, w.Body.String())
			}
		}
		cancel()
	}
	if !slices.Equal(keys, []string{"GET /sidecar/availability"}) {
		t.Errorf("own device routes = %v", keys)
	}
}

// The spec (connect/api/bringyour.yml) documents the gate's 403 on exactly the
// gated routes, with the shared response of the route's class:
// ClientJwtRefused on the network-only routes, EmbedClientJwtRefused on the
// app admin, own client payout and own device routes, and SidecarProofRefused on the routes
// where a sidecar's token proves its key (§7.4). A route that changes class
// fails here until its documented 403 changes with it. A route with refusals of
// its own beside the gate's (POST /compute/paygo) describes them in place, the
// gate's plain text as in the shared response. Each shared response
// carries its gate's message, SidecarTokenRefused too, which every route off a
// sidecar's allowlist answers and the spec's description names.
func TestSpecDocumentsTheClientTokenRefusal(t *testing.T) {
	spec := loadSpec(t)
	const clientJwtRefused = "#/components/responses/ClientJwtRefused"
	const embedClientJwtRefused = "#/components/responses/EmbedClientJwtRefused"
	const sidecarProofRefused = "#/components/responses/SidecarProofRefused"
	const sidecarTokenRefused = "#/components/responses/SidecarTokenRefused"

	sharedResponses := asMap(asMap(spec.root["components"])["responses"])
	for ref, message := range map[string]string{
		clientJwtRefused:      router.ClientCredentialRefusedMessage,
		embedClientJwtRefused: router.ClientCredentialRefusedMessage,
		sidecarProofRefused:   router.StrictExpProofRefusedMessage,
		sidecarTokenRefused:   router.StrictExpCredentialRefusedMessage,
	} {
		name := ref[strings.LastIndex(ref, "/")+1:]
		example, _ := asMap(asMap(asMap(sharedResponses[name])["content"])["text/plain"])["example"].(string)
		if example != message {
			t.Fatalf("%s example = %q, want the gate's message %q", name, example, message)
		}
	}

	specOperations := map[string]map[string]any{}
	for path, methods := range spec.paths {
		for method, operation := range asMap(methods) {
			specOperations[strings.ToUpper(method)+" "+normalizePath(path)] = asMap(operation)
		}
	}
	documentedCount := 0
	for _, route := range Routes() {
		access := routeAccessFor(route)
		want := ""
		switch access {
		case routeAccessNetwork:
			want = clientJwtRefused
		case routeAccessAppAdmin, routeAccessOwnClientPayout, routeAccessOwnDevice:
			want = embedClientJwtRefused
		}
		if strictExpProofRoutes[routeAccessKey(route)] {
			want = sidecarProofRefused
		}
		operation := specOperations[route.Method()+" "+normalizePath(route.Pattern())]
		if operation == nil {
			if want != "" {
				t.Errorf("%s (access %d) is gated and not in the spec", routeAccessKey(route), access)
			}
			continue
		}
		ref := documentedClientTokenRefusal(operation, sharedResponses, want)
		// a route a client token may call may refuse an agent key
		if want == "" && ref == "#/components/responses/AgentKeyRefused" {
			continue
		}
		if ref != want {
			t.Errorf("%s (access %d): the spec's 403 is %q, want %q", routeAccessKey(route), access, ref, want)
		}
		if want != "" {
			documentedCount += 1
		}
	}
	if documentedCount == 0 {
		t.Fatal("no gated route documents the refusal")
	}
}

// The shared response that an operation's 403 is, "" for none: the one it names, or, where it describes its 403 in
// place, want's, when its plain text body is want's word for word. A route that is not gated, want "", may describe a
// refusal of its handler's own in the gate's words, as POST /pay/gift/gamma-cancel does.
func documentedClientTokenRefusal(operation map[string]any, sharedResponses map[string]any, want string) string {
	refusal := asMap(asMap(operation["responses"])["403"])
	if ref, _ := refusal["$ref"].(string); ref != "" {
		return ref
	}
	if want == "" {
		return ""
	}
	plain := asMap(asMap(refusal["content"])["text/plain"])
	shared := asMap(asMap(asMap(sharedResponses[want[strings.LastIndex(want, "/")+1:]])["content"])["text/plain"])
	if 0 < len(plain) && reflect.DeepEqual(plain, shared) {
		return want
	}
	return ""
}

// A route passes TestSpecDocumentsTheClientTokenRefusal by naming the shared response or by its plain text word for
// word, and by nothing less.
func TestDocumentedClientTokenRefusal(t *testing.T) {
	const gate = "#/components/responses/ClientJwtRefused"
	sharedResponses := asMap(asMap(loadSpec(t).root["components"])["responses"])
	plain := func(example string) map[string]any {
		return map[string]any{"schema": map[string]any{"type": "string"}, "example": example}
	}
	inPlace := func(content map[string]any) map[string]any {
		return map[string]any{"description": "synthetic", "content": content}
	}
	coded := map[string]any{"schema": map[string]any{"type": "object"}}
	for _, test := range []struct {
		name    string
		refusal map[string]any
		want    string
		ref     string
	}{
		{"names the shared response", map[string]any{"$ref": gate}, gate, gate},
		{"the gate's text in place", inPlace(map[string]any{"text/plain": plain(router.ClientCredentialRefusedMessage)}), gate, gate},
		{"the gate's text beside a coded refusal", inPlace(map[string]any{"text/plain": plain(router.ClientCredentialRefusedMessage), "application/json": coded}), gate, gate},
		{"no 403", nil, gate, ""},
		{"a 403 that says nothing of the gate", inPlace(map[string]any{"application/json": coded}), gate, ""},
		{"a description alone", map[string]any{"description": router.ClientCredentialRefusedMessage}, gate, ""},
		{"the text differs by a word", inPlace(map[string]any{"text/plain": plain(strings.Replace(router.ClientCredentialRefusedMessage, "cannot", "may not", 1))}), gate, ""},
		{"another gate's text", inPlace(map[string]any{"text/plain": plain(router.StrictExpProofRefusedMessage)}), gate, ""},
		{"another shared response", map[string]any{"$ref": "#/components/responses/SidecarProofRefused"}, gate, "#/components/responses/SidecarProofRefused"},
		{"not gated, and names the gate's response", map[string]any{"$ref": gate}, "", gate},
		{"not gated, its handler refusing in the gate's words", inPlace(map[string]any{"text/plain": plain(router.ClientCredentialRefusedMessage)}), "", ""},
	} {
		operation := map[string]any{"responses": map[string]any{}}
		if test.refusal != nil {
			operation["responses"] = map[string]any{"403": test.refusal}
		}
		if ref := documentedClientTokenRefusal(operation, sharedResponses, test.want); ref != test.ref {
			t.Errorf("%s: read as %q, want %q", test.name, ref, test.ref)
		}
	}
}

// Replaces the forwarding mark's lookup for one test.
func setClientForwardOnly(t *testing.T, forwardOnly func(ctx context.Context, networkId server.Id, clientId server.Id) (bool, error)) {
	t.Helper()
	previous := clientForwardOnly
	clientForwardOnly = forwardOnly
	t.Cleanup(func() {
		clientForwardOnly = previous
	})
}

// §7.4's mark row names a forwarding client's routes (owner decision 197).
var forwardOnlyAllowlist = []string{
	"GET /auth/refresh",
	"POST /network/auth-client",
	"POST /network/remove-client",
	"GET /network/config/projection",
	"GET /sidecar/identity/([^/]+)",
	"GET /sidecar/identity",
	"GET /sidecar/signing-key/([^/]+)",
	"GET /sidecar/sync/poll",
	"GET /key/([^/]+)",
	"POST /connect/control",
}

// A forwarding client's bearer reaches exactly §7.4's shorter list, with its proof where the list wants one: every
// other route of the sidecar allowlist answers it the sidecar refusal before its handler, counted as forward_only_route,
// and every route off that list answers it as any strict_exp bearer. A lookup of the mark that fails refuses on those
// routes too; a strict_exp bearer that is no forwarding client keeps the whole sidecar allowlist. Reads Redis for the
// proofs' jtis.
func TestForwardOnlyTokenRoutes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		self := newStrictExpProofFixture(t)
		setNetworkRefusesClientAdmin(t, func(ctx context.Context, networkId server.Id) bool {
			return false
		})
		setClientForwardOnly(t, func(ctx context.Context, networkId server.Id, clientId server.Id) (bool, error) {
			return clientId == self.tokens.clientId, nil
		})

		listed := []string{}
		for key := range forwardOnlyRoutes {
			listed = append(listed, key)
			if !strictExpRoutes[key] {
				t.Errorf("%s is on the forwarding list and off the sidecar allowlist", key)
			}
		}
		slices.Sort(listed)
		want := slices.Clone(forwardOnlyAllowlist)
		slices.Sort(want)
		if !slices.Equal(listed, want) {
			t.Fatalf("forwardOnlyRoutes = %v, want §7.4's %v", listed, want)
		}

		authorization := "Bearer " + self.tokens.strictToken
		served := 0
		for _, route := range Routes() {
			key := routeAccessKey(route)
			if route.RefusesForwardOnlyCredentials() != (strictExpRoutes[key] && !forwardOnlyRoutes[key]) {
				t.Errorf("%s: forwarding gate = %t", key, route.RefusesForwardOnlyCredentials())
			}
			var proof func(r *http.Request)
			if strictExpProofRoutes[key] {
				proof = self.proof(route, self.privateKey)
			}
			before := childAdminCallCount(key, p0RefusalForwardOnly, p0ResultRefused)
			w, reached := serveStubbed(route, authorization, proof)
			switch {
			case forwardOnlyRoutes[key]:
				served += 1
				if !reached || w.Code != http.StatusOK {
					t.Errorf("%s: status = %d body = %q, handler ran = %t; want the handler", key, w.Code, w.Body.String(), reached)
				}
			case strictExpRoutes[key]:
				if reached || w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.StrictExpCredentialRefusedMessage {
					t.Errorf("%s: status = %d body = %q, handler ran = %t; want the forwarding refusal", key, w.Code, w.Body.String(), reached)
				}
				if after := childAdminCallCount(key, p0RefusalForwardOnly, p0ResultRefused); after != before+1 {
					t.Errorf("%s: counted %v forwarding refusals", key, after-before)
				}
			case credentialUnreadRoutes[key]:
				// a public route that reads no credential answers a forwarding client's token as none
				if !reached || w.Code != http.StatusOK {
					t.Errorf("%s: status = %d body = %q, handler ran = %t; want the handler", key, w.Code, w.Body.String(), reached)
				}
			default:
				if reached || w.Code != http.StatusForbidden {
					t.Errorf("%s: status = %d, handler ran = %t; want the sidecar refusal", key, w.Code, reached)
				}
			}
		}
		if served != len(forwardOnlyAllowlist) {
			t.Fatalf("served %d of the %d forwarding routes", served, len(forwardOnlyAllowlist))
		}

		routes := Routes()
		byKey := func(key string) *router.Route {
			return routes[slices.IndexFunc(routes, func(route *router.Route) bool { return routeAccessKey(route) == key })]
		}
		// a failed lookup refuses as the mark would
		setClientForwardOnly(t, func(ctx context.Context, networkId server.Id, clientId server.Id) (bool, error) {
			return false, fmt.Errorf("the owner row cannot be read")
		})
		for _, key := range []string{"POST /sidecar/bind", "POST /network/config/delta"} {
			if w, reached := serveStubbed(byKey(key), authorization, nil); reached || w.Code != http.StatusForbidden {
				t.Errorf("%s with the mark unreadable: status = %d, handler ran = %t", key, w.Code, reached)
			}
		}
		// a strict_exp bearer that is no forwarding client keeps the sidecar allowlist
		setClientForwardOnly(t, func(ctx context.Context, networkId server.Id, clientId server.Id) (bool, error) {
			return false, nil
		})
		for _, key := range []string{"POST /sidecar/bind", "POST /network/config/delta", "GET /sidecar/limits"} {
			if w, reached := serveStubbed(byKey(key), authorization, nil); !reached || w.Code != http.StatusOK {
				t.Errorf("%s for a sidecar's own client: status = %d, handler ran = %t", key, w.Code, reached)
			}
		}
	})
}

// §21.16's routes take their classes (ABUSE-M5-11, ABUSE-M5-12), checked
// through their gates with the handler stubbed: the report route is Public and
// reads no credential; the cases and appeal routes refuse every client token,
// the appeal one never taking one at all; status and a person's mail report
// serve a client token and the network's own credential at this gate, and are
// the two /abuse/ routes a sidecar's strict_exp token reaches, the rest
// refusing it; the staff route is Public,
// its own bearer checked by its handler alone.
func TestAbuseRoutesTakeTheirClasses(t *testing.T) {
	useRouteAccessTestKey(t)
	want := map[string]routeAccess{
		"POST /abuse/report":      routeAccessPublic,
		"POST /abuse/mail-report": routeAccessClient,
		"GET /abuse/cases":        routeAccessNetwork,
		"POST /abuse/appeal":      routeAccessNetwork,
		"GET /abuse/status":       routeAccessClient,
		"POST /abuse/action":      routeAccessPublic,
	}
	for key, access := range want {
		if routeAccessByRoute[key] != access {
			t.Fatalf("%s is class %d, want %d", key, routeAccessByRoute[key], access)
		}
	}
	for _, key := range []string{"GET /abuse/status", "POST /abuse/mail-report"} {
		if !strictExpRoutes[key] || forwardOnlyRoutes[key] {
			t.Fatalf("%s is off the strict_exp allowlist, or on the forwarding one", key)
		}
	}
	if routePermissionFor("GET /abuse/cases") != model.RolePermissionRead || routePermissionFor("POST /abuse/appeal") != model.RolePermissionAdmin {
		t.Fatal("the abuse routes ask the wrong permissions of a member's role")
	}

	strict := newStrictExpTokens()
	tokens := newRouteAccessTokens()
	setNetworkRefusesClientAdmin(t, func(ctx context.Context, networkId server.Id) bool {
		return false
	})
	setClientForwardOnly(t, func(ctx context.Context, networkId server.Id, clientId server.Id) (bool, error) {
		return false, nil
	})
	routes := Routes()
	byKey := func(key string) *router.Route {
		index := slices.IndexFunc(routes, func(route *router.Route) bool { return routeAccessKey(route) == key })
		if index < 0 {
			t.Fatalf("no route %s", key)
		}
		return routes[index]
	}

	for key := range want {
		w, reached := serveStubbed(byKey(key), "Bearer "+strict.strictToken, nil)
		switch key {
		case "GET /abuse/status", "POST /abuse/mail-report":
			if !reached || w.Code != http.StatusOK {
				t.Errorf("%s: a strict_exp token got %d, handler ran = %t; want the handler", key, w.Code, reached)
			}
		default:
			if reached || w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.StrictExpCredentialRefusedMessage {
				t.Errorf("%s: a strict_exp token got %d %q, handler ran = %t; want the sidecar refusal", key, w.Code, w.Body.String(), reached)
			}
		}

		w, reached = serveStubbed(byKey(key), "Bearer "+tokens.clientToken, nil)
		switch key {
		case "GET /abuse/cases", "POST /abuse/appeal":
			if reached || w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage {
				t.Errorf("%s: a client token got %d %q, handler ran = %t; want the client token refusal", key, w.Code, w.Body.String(), reached)
			}
		default:
			if !reached || w.Code != http.StatusOK {
				t.Errorf("%s: a client token got %d, handler ran = %t; want the handler", key, w.Code, reached)
			}
		}

		if w, reached := serveStubbed(byKey(key), "Bearer "+tokens.networkToken, nil); !reached || w.Code != http.StatusOK {
			t.Errorf("%s: the network's token got %d, handler ran = %t; want the handler", key, w.Code, reached)
		}
	}
}

// POST /sn/validator-class serves the validator's client token: through the
// route the API serves, gates applied, the token reaches the mint. Before,
// the route was unclassified, so the router refused every client token with
// 403 before the mint, and no validator could ever get its class.
func TestValidatorClassRouteServesTheValidatorsClientToken(t *testing.T) {
	useRouteAccessTestKey(t)
	tokens := newRouteAccessTokens()
	var route *router.Route
	for _, candidate := range Routes() {
		if routeAccessKey(candidate) == "POST /sn/validator-class" {
			route = candidate
		}
	}
	if route == nil {
		t.Fatal("the API serves no POST /sn/validator-class")
	}
	reached := false
	stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := serveRouteAccess(router.NewRouter(ctx, []*router.Route{stubbed}), http.MethodPost, "/sn/validator-class", "Bearer "+tokens.clientToken)
	if !reached || w.Code != http.StatusOK {
		t.Fatalf("the validator's client token = %d %q, mint ran = %t; want the mint", w.Code, w.Body.String(), reached)
	}
}

// The same through the real mint: a client token reaches it and is answered
// by it (here: no class consent, 400), and a network token, which names no
// client, is refused by it (401).
func TestValidatorClassMintAnswersThroughTheRouter(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		networkId, userId, deviceId, clientId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		model.Testing_CreateNetwork(t.Context(), networkId, "validator-class-"+networkId.String(), userId)
		model.Testing_CreateDevice(t.Context(), networkId, deviceId, clientId, "validator-class", "test")
		network := session.NewByJwt(networkId, userId, "validator-class", false, false)
		tokens := &routeAccessTokens{networkId: networkId, networkToken: network.Testing_Sign(), clientToken: network.Client(deviceId, clientId).Testing_Sign()}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		apiRouter := router.NewRouter(ctx, Routes())
		w := serveRouteAccess(apiRouter, http.MethodPost, "/sn/validator-class", "Bearer "+tokens.clientToken)
		if w.Code == http.StatusForbidden && strings.TrimSpace(w.Body.String()) == router.ClientCredentialRefusedMessage {
			t.Fatal("the router refused the validator's client token before the mint")
		}
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "validator class consent") {
			t.Fatalf("a client token without a class consent = %d %q, want the mint's 400", w.Code, w.Body.String())
		}
		w = serveRouteAccess(apiRouter, http.MethodPost, "/sn/validator-class", "Bearer "+tokens.networkToken)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("a network token = %d %q, want the mint's 401: the class names a client", w.Code, w.Body.String())
		}
	})
}
