package api

// How a sidecar's egress window finds its exit (owner decision 797; DESIGN-COMPUTE §22.4's Path row): the two reads
// SidecarEgress makes with the sidecar's own strict_exp token, find-providers2 for the best available exit and
// provider-locations for a chosen country. Refused to that token, no sidecar could open a page, a search, a calendar or
// a connected service. Each stays Public, so the token gains nothing a caller with no credential lacks, and a
// forwarding client's token is still refused. Pure: tokens are signed with the local vault key and the model's
// decision is replaced.

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/router"
)

func TestSidecarTokenReachesEgressDiscovery(t *testing.T) {
	sidecarTokens := newStrictExpTokens()
	forwardingTokens := newStrictExpTokens()
	setClientForwardOnly(t, func(ctx context.Context, networkId server.Id, clientId server.Id) (bool, error) {
		return clientId == forwardingTokens.clientId, nil
	})
	routes := Routes()
	for _, key := range []string{"POST /network/find-providers2", "GET /network/provider-locations"} {
		index := slices.IndexFunc(routes, func(route *router.Route) bool { return routeAccessKey(route) == key })
		if index < 0 {
			t.Fatalf("no route serves %s", key)
		}
		route := routes[index]
		if access := routeAccessByRoute[key]; access != routeAccessPublic {
			t.Errorf("%s is class %d, want Public: the allowlist holds it because it answers anyone", key, access)
		}
		for name, authorization := range map[string]string{"no credential": "", "a sidecar's token": "Bearer " + sidecarTokens.strictToken} {
			if w, reached := serveStubbed(route, authorization, nil); !reached || w.Code != http.StatusOK {
				t.Errorf("%s with %s: status = %d body = %q, handler ran = %t; want the handler", key, name, w.Code, w.Body.String(), reached)
			}
		}
		w, reached := serveStubbed(route, "Bearer "+forwardingTokens.strictToken, nil)
		if reached || w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.StrictExpCredentialRefusedMessage {
			t.Errorf("%s with a forwarding client's token: status = %d body = %q, handler ran = %t", key, w.Code, w.Body.String(), reached)
		}
	}
}
