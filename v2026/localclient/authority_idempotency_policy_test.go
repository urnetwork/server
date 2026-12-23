package localclient

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/urnetwork/server/v2026/api"
	"github.com/urnetwork/server/v2026/router"
)

// A local mint's record is the api route's: the same route id, from which the
// record's key derives, and the same policy (store, scope, fingerprint headers,
// record key, settings), read from the routes the api serves. The local gate
// takes its policy from the api's table of idempotent routes
// (routeidempotency) by its own route. A route the api renamed fails here (or,
// when the table follows the rename, fails the package's start, naming the
// route), and so does an api that serves the route another policy than the
// table's, before a local mint and an HTTP request of one key could name two
// records, or the two could answer one key differently.
func TestAuthorityMintRecordIsTheApiRoutes(t *testing.T) {
	var served *router.Route
	for _, route := range api.Routes() {
		if route.Method() == http.MethodPost && route.Pattern() == "/network/auth-client" {
			served = route
		}
	}
	if served == nil || served.IdempotencyPolicy() == nil {
		t.Fatal("the api serves no POST /network/auth-client that takes keys")
	}
	if served.String() != localAuthNetworkClientRoute.String() {
		t.Fatalf("the local mint's route is %q, the api's %q", localAuthNetworkClientRoute, served)
	}
	local := localAuthNetworkClientIdempotencyPolicy
	if !reflect.DeepEqual(local, served.IdempotencyPolicy()) {
		t.Fatalf("the local mint's policy %+v (settings %+v) is not the api route's %+v (settings %+v)",
			local, local.Settings, served.IdempotencyPolicy(), served.IdempotencyPolicy().Settings)
	}
}
