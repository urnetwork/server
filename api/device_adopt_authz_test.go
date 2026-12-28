package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// setClientCredentialRefusesAdmin replaces the decision for one test with one
// by the token's client.
func setClientCredentialRefusesAdmin(t *testing.T, refuses func(ctx context.Context, byJwt *session.ByJwt) bool) {
	previous := clientCredentialRefusesAdmin
	clientCredentialRefusesAdmin = refuses
	t.Cleanup(func() {
		clientCredentialRefusesAdmin = previous
	})
}

// Of every route the API serves, a client token refused for its own client (an
// adopted device's, AUTHZ1.md §14) reaches the handlers of the public, client
// and own client routes and of no other: each admin route, each own client
// payout route and the own device route answers it 403 before the handler, while
// another client of the same ordinary network keeps all but the network's.
func TestARefusedClientReachesOnlyTheRoutesThatAdministerNothing(t *testing.T) {
	network := session.NewByJwt(server.NewId(), server.NewId(), "route-access", false, false)
	refusedClientId := server.NewId()
	refusedToken := network.Client(server.NewId(), refusedClientId).Testing_Sign()
	appToken := network.Client(server.NewId(), server.NewId()).Testing_Sign()
	setClientCredentialRefusesAdmin(t, func(ctx context.Context, byJwt *session.ByJwt) bool {
		return *byJwt.ClientId == refusedClientId
	})
	// neither client is a child or minted admin_refused, whose refusal is stage 1's
	setClientRefusesAdmin(t, func(ctx context.Context, networkId server.Id, clientId server.Id) bool { return false })

	ungated := []routeAccess{routeAccessPublic, routeAccessClient, routeAccessOwnClient}
	counts := map[routeAccess]int{}
	for _, route := range Routes() {
		access := routeAccessFor(route)
		counts[access] += 1
		for _, c := range []struct {
			what    string
			token   string
			reaches bool
		}{
			{"the refused client", refusedToken, slices.Contains(ungated, access)},
			{"the network's app", appToken, access != routeAccessNetwork},
		} {
			reached := false
			stubbed := router.Testing_WithHandler(route, func(w http.ResponseWriter, r *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			})
			ctx, cancel := context.WithCancel(context.Background())
			w := serveRouteAccess(router.NewRouter(ctx, []*router.Route{stubbed}), route.Method(), routeAccessTestPath(route.Pattern()), "Bearer "+c.token)
			cancel()
			if reached != c.reaches {
				t.Errorf("%s: %s: handler ran = %t, want %t (status %d)", routeAccessKey(route), c.what, reached, c.reaches, w.Code)
			}
			if !c.reaches && (w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage) {
				t.Errorf("%s: %s: status = %d body = %q, want 403 refused", routeAccessKey(route), c.what, w.Code, w.Body.String())
			}
		}
	}
	for _, access := range []routeAccess{routeAccessPublic, routeAccessClient, routeAccessOwnClient, routeAccessOwnClientPayout, routeAccessOwnDevice, routeAccessAppAdmin, routeAccessNetwork} {
		if counts[access] == 0 {
			t.Errorf("no route of the access class %d", access)
		}
	}
}
