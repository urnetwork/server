package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/apikey"
	"github.com/urnetwork/server/session"
)

func apiKeyAccountCalls(route string) float64 {
	return testutil.ToFloat64(session.Testing_AccountCalls(route, session.RequestCredentialApiKey))
}

// The metrics had the route of a call or the kind of its credential, never
// both, so nobody could say how often an API key makes an account call. Every
// counted route counts the call once, by its kind. The role gate asks the
// database for the key too, past the lookup that the test replaces, so both
// tests have a migrated one, which holds no such key.
func TestCountedAccountRoutesCountTheKindOfCredential(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	tokens := newRouteAccessTokens()
	setApiKeyLookup(t, tokens.networkId, false)

	countedCount := 0
	for _, route := range Routes() {
		if !route.CountsCredentials() {
			continue
		}
		countedCount += 1
		before := apiKeyAccountCalls(route.String())
		signInBefore := testutil.ToFloat64(session.Testing_AccountCalls(route.String(), session.RequestCredentialSignIn))
		if w := serveAuthenticated(t, route, "Bearer "+tokens.apiKey); w.Code != http.StatusOK {
			t.Fatalf("%s: api key status = %d", route, w.Code)
		}
		if counted := apiKeyAccountCalls(route.String()) - before; counted != 1 {
			t.Fatalf("%s: an api key's call counted %v times, want 1", route, counted)
		}
		if counted := testutil.ToFloat64(session.Testing_AccountCalls(route.String(), session.RequestCredentialSignIn)) - signInBefore; counted != 0 {
			t.Fatalf("%s: an api key's call counted %v times as a sign-in", route, counted)
		}
	}
	if countedCount != len(countedAccountRoutes) {
		t.Fatalf("counted %d routes, want %d", countedCount, len(countedAccountRoutes))
	}
}

// A credential that isn't accepted is no account call.
func TestCountedAccountRoutesLeaveOutARefusedCredential(t *testing.T) {
	server.DefaultTestEnv().Start(t)
	tokens := newRouteAccessTokens()
	restore := session.Testing_ReplaceApiKeyLookup(func(apiKey string, ctx context.Context) *apikey.NetworkByApiKey {
		return nil
	})
	t.Cleanup(restore)

	for _, route := range Routes() {
		if !route.CountsCredentials() {
			continue
		}
		before := apiKeyAccountCalls(route.String())
		if w := serveAuthenticated(t, route, "Bearer "+tokens.apiKey); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: an unknown api key's status = %d, want 401", route, w.Code)
		}
		if counted := apiKeyAccountCalls(route.String()) - before; counted != 0 {
			t.Fatalf("%s: a refused api key counted %v times", route, counted)
		}
	}
}

// Every countedAccountRoutes entry names a route the api serves, so a renamed
// route leaves no entry behind.
func TestEveryCountedAccountRouteIsARoute(t *testing.T) {
	routes := map[string]bool{}
	for _, route := range Routes() {
		key := routeAccessKey(route)
		routes[key] = true
		if route.CountsCredentials() != countedAccountRoutes[key] {
			t.Fatalf("%s counts credentials = %t, want %t", key, route.CountsCredentials(), countedAccountRoutes[key])
		}
	}
	for key := range countedAccountRoutes {
		if !routes[key] {
			t.Fatalf("countedAccountRoutes entry %s has no route", key)
		}
	}
}
