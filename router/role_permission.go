package router

import (
	"fmt"
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// §7.5's roles (D-TEAM-3, TEAM-M6-03): a team member's credential reaches a
// network or account administration route only where its member's role, and
// any scope it carries, holds the route's permission. The gate only asks: the
// api decides, from the route's permission and the request's credential
// (api/route_permission.go), and a credential of a personal network's owner,
// or none, is the api's to pass. The answer is 403, never 401, so a client does
// not sign out: the credential is good, its role is not enough.
//
// A credential minted before its network converted into a team in place names
// no member, so the gate passes it as a personal network's, reading no store;
// the handler's state check then adopts it as the first Owner's membership,
// and the request's authentication asks the gate again of that member
// (session.AdoptedCredentialGate), refusing it 403 the same way.

const RolePermissionRefusedMessage = "Your role in this network does not permit this route."

// Decides whether a route refuses a request for its credential's role.
type RolePermissionRefusal func(r *http.Request) bool

// The route with a gate in front of its handler that answers 403 to a request
// the refusal applies to. Every other request reaches the handler unchanged.
func RequireRolePermission(route *Route, refusal RolePermissionRefusal) *Route {
	gated := *route
	gated.rolePermissionRefusal = refusal
	gated.handler = rolePermissionGate(refusal, route.handler)
	return &gated
}

// Whether the route has the role gate.
func (self *Route) RequiresRolePermission() bool {
	return self.rolePermissionRefusal != nil
}

// Serves the handler unless the refusal applies to the request, the refusal
// asked again at authentication of a credential the state check adopts.
func rolePermissionGate(refusal RolePermissionRefusal, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if refusal(r) {
			RaiseHttpError(fmt.Errorf("%d %s", http.StatusForbidden, RolePermissionRefusedMessage), w)
			return
		}
		adopted := func(req *http.Request, memberId server.Id) bool {
			return refusal(req.WithContext(session.WithAdoptedMember(req.Context(), memberId)))
		}
		handler(w, r.WithContext(session.WithAdoptedCredentialGate(r.Context(), adopted)))
	}
}
