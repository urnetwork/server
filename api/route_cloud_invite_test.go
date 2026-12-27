// QD-2030 gives a sidecar one enrollment on its own membership with proof of its device key.

package api

import "testing"

// The new route requires the current device's proof. The existing key and admin routes stay closed.
func TestCloudInviteRouteRequiresItsClientProof(t *testing.T) {
	const key = "POST /sidecar/cloud-invite"
	for _, route := range Routes() {
		if routeAccessKey(route) != key {
			continue
		}
		if routeAccessFor(route) != routeAccessClient || !route.RequiresStrictExpProof() ||
			!strictExpRoutes[key] || forwardOnlyRoutes[key] {
			t.Fatal("cloud invites must be restricted to the caller's proved client")
		}
		for _, admin := range []string{"GET /network/auth-keys", "POST /network/auth-keys", "POST /network/auth-key-revoke", "POST /network/auth-key-name"} {
			if routeAccessByRoute[admin] != routeAccessNetwork || strictExpRoutes[admin] {
				t.Fatal("the general keys route was opened to client credentials")
			}
		}
		return
	}
	t.Fatal("no client route mints a single cloud invite")
}
