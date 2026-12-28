package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/apikey"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// An agent key authenticates only on the routes agentKeyRoutes names
// (route_authz.go, session/agent_key_route.go). The key's lookup is replaced for
// the handler's sign-in; the role gate before it asks the test's own database,
// which holds no such key, and leaves the credential to the sign-in.

// setApiKeyLookup resolves every API key presented in the test to a key of
// networkId, an agent key or a plain one.
func setApiKeyLookup(t *testing.T, networkId server.Id, agent bool) {
	restore := session.Testing_ReplaceApiKeyLookup(func(apiKey string, ctx context.Context) *apikey.NetworkByApiKey {
		return &apikey.NetworkByApiKey{
			NetworkId:   networkId,
			UserId:      server.NewId(),
			NetworkName: "agentroutes",
			ApiKeyId:    server.NewId(),
			Agent:       agent,
		}
	})
	t.Cleanup(restore)
}

type agentKeyRouteWho struct {
	NetworkId server.Id `json:"network_id"`
}

// serveAuthenticated serves a request to the route with its gates and marks,
// and a handler that only authenticates the caller, as the routes' own do.
func serveAuthenticated(t *testing.T, route *router.Route, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
		router.WrapRequireAuth(func(clientSession *session.ClientSession) (*agentKeyRouteWho, error) {
			return &agentKeyRouteWho{NetworkId: clientSession.ByJwt.NetworkId}, nil
		}, w, r)
	})
	return serveRouteAccess(
		router.NewRouter(ctx, []*router.Route{stubbed}),
		route.Method(),
		routeAccessTestPath(route.Pattern()),
		authorization,
	)
}

// requireAgentKeyRouteRefusal requires the refusal of an agent key on a route
// that does not take one.
func requireAgentKeyRouteRefusal(t testing.TB, key string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != session.AgentKeyRouteRefusedMessage {
		t.Fatalf("%s: agent key status = %d body = %q, want 403 refused", key, w.Code, w.Body.String())
	}
}

// The root cause: what an agent key may do was decided handler by handler, and
// a handler that did not ask served it as the network. Every route the api
// serves refuses the key, unless agentKeyRoutes names the route.
func TestAgentKeyAuthenticatesOnlyOnTheAgentKeyRoutes(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	tokens := newRouteAccessTokens()
	setApiKeyLookup(t, tokens.networkId, true)

	servedCount := 0
	for _, route := range Routes() {
		key := routeAccessKey(route)
		w := serveAuthenticated(t, route, "Bearer "+tokens.apiKey)
		if !agentKeyRoutes[key] {
			requireAgentKeyRouteRefusal(t, key, w)
			continue
		}
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tokens.networkId.String()) {
			t.Fatalf("%s: agent key status = %d body = %q, want its network", key, w.Code, w.Body.String())
		}
		servedCount += 1
	}
	if servedCount != len(agentKeyRoutes) {
		t.Fatalf("served an agent key on %d routes, want %d", servedCount, len(agentKeyRoutes))
	}
}

// An API key without a policy is the network's credential on every route, as
// before.
func TestApiKeyWithoutAPolicyAuthenticatesOnEveryRoute(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	tokens := newRouteAccessTokens()
	setApiKeyLookup(t, tokens.networkId, false)

	for _, route := range Routes() {
		w := serveAuthenticated(t, route, "Bearer "+tokens.apiKey)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tokens.networkId.String()) {
			t.Fatalf("%s: api key status = %d body = %q, want its network", routeAccessKey(route), w.Code, w.Body.String())
		}
	}
}

// A route added without a thought for agent keys refuses them.
func TestAnUnlistedRouteRefusesAnAgentKey(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	tokens := newRouteAccessTokens()
	setApiKeyLookup(t, tokens.networkId, true)

	unlisted := router.NewRoute("POST", "/network/new-route", func(w http.ResponseWriter, r *http.Request) {})
	route := applyRouteAccess([]*router.Route{unlisted})[0]
	if route.AllowsAgentKeys() {
		t.Fatal("an unlisted route takes agent keys")
	}
	requireAgentKeyRouteRefusal(t, routeAccessKey(route), serveAuthenticated(t, route, "Bearer "+tokens.apiKey))
}

// Every agentKeyRoutes entry names a route the api serves, so a renamed route
// leaves no entry behind.
func TestEveryAgentKeyRouteIsARoute(t *testing.T) {
	routes := map[string]bool{}
	for _, route := range Routes() {
		key := routeAccessKey(route)
		routes[key] = true
		if route.AllowsAgentKeys() != agentKeyRoutes[key] {
			t.Fatalf("%s takes agent keys = %t, want %t", key, route.AllowsAgentKeys(), agentKeyRoutes[key])
		}
	}
	for key := range agentKeyRoutes {
		if !routes[key] {
			t.Fatalf("agentKeyRoutes entry %s has no route", key)
		}
	}
}

// The admin routes an agent key takes are the two of the key itself, its usage
// and its own revoke. No route that administers the network or its payout, or
// mints a credential of it, may join the table.
func TestAgentKeyRoutesAdministerNothingButTheKey(t *testing.T) {
	admin := map[string]bool{}
	for key := range agentKeyRoutes {
		if routeAccessGated(routeAccessByRoute[key]) {
			admin[key] = true
		}
	}
	if len(admin) != 2 || !admin["GET /account/usage"] || !admin["POST /account/api-key/revoke"] {
		t.Fatalf("agent keys take the admin routes %v", admin)
	}
}
