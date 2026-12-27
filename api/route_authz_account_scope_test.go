package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
)

// The routes that delete the account or change how it signs in: account
// deletion, a sign-in method removed or added, an auth code, and a seed phrase
// (AUTHZ1.md G5 and G6). A client token carries the admin's user id, and one
// is kept on every device of the network, the provider hosts' included. Before
// these routes refused it on an ordinary network, any one device could delete
// the whole account, lock its owner out, or sign in as the network through a
// method, a code or a seed phrase of its own, and so do anything the
// network's sign-in can.
var accountScopeRoutes = []string{
	"POST /auth/network-delete",
	"POST /network/team-delete",
	"POST /auth/remove-auth",
	"POST /auth/add-auth",
	"POST /auth/code-create",
	"POST /auth/generate-seedphrase",
	"POST /auth/regenerate-seedphrase",
}

// Through the router, each of them answers a client token of an ordinary
// network (no Embed plan) with 403 before its handler, and serves the
// network's sign-in token.
func TestAccountScopeRoutesRefuseAnOrdinaryNetworksClientToken(t *testing.T) {
	useRouteAccessTestKey(t)
	tokens := newRouteAccessTokens()
	setNetworkRefusesClientAdmin(t, func(ctx context.Context, networkId server.Id) bool {
		return false
	})
	routes := map[string]*router.Route{}
	for _, route := range Routes() {
		routes[routeAccessKey(route)] = route
	}
	for _, key := range accountScopeRoutes {
		route, ok := routes[key]
		if !ok {
			t.Fatalf("%s is not served", key)
		}
		reached := false
		stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
			reached = true
			w.WriteHeader(http.StatusOK)
		})
		ctx, cancel := context.WithCancel(context.Background())
		routeRouter := router.NewRouter(ctx, []*router.Route{stubbed})
		w := serveRouteAccess(routeRouter, route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+tokens.clientToken)
		if reached || w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage {
			cancel()
			t.Fatalf("%s: an ordinary network's client token: status = %d, handler ran = %t; want 403 before the handler", key, w.Code, reached)
		}
		reached = false
		w = serveRouteAccess(routeRouter, route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+tokens.networkToken)
		cancel()
		if !reached || w.Code != http.StatusOK {
			t.Fatalf("%s: the network's sign-in token: status = %d, handler ran = %t; want the handler", key, w.Code, reached)
		}
	}
}
