package api

import (
	"github.com/urnetwork/server/model"
)

// What a sign-in of a team's IdP (session/team_sign_in.go) may not call: every
// route of the person's own account (model.RolePermissionAccount) but one
// (teamSignInCodeRoute), and the ones below, which lead out of the team. They answer 403 own_sign_in before the
// handler runs. In the team itself it is the member's sign-in as any other.
var teamSignInRefusedRoutes = map[string]bool{
	"POST /auth/network-switch":          true, // a credential for another network of the person
	"POST /network/team-create":          true, // a team that the person's account owns
	"POST /network/member-invite-accept": true, // the account joins another team
}

// The account's route that such a sign-in may call: its code says that a team's
// IdP gave the sign-in (model.AuthCodeCreate), so what signs in with the code is
// held to that team as the sign-in itself is. ur.io adds a browser by one.
const teamSignInCodeRoute = "POST /auth/code-create"

// Whether a sign-in of a team's IdP is refused on the route.
func teamSignInRefused(routeKey string) bool {
	return teamSignInRefusedRoutes[routeKey] ||
		routePermissionByRoute[routeKey] == model.RolePermissionAccount && routeKey != teamSignInCodeRoute
}
