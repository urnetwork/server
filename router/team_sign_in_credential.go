package router

import (
	"net/http"
	"strings"

	"github.com/urnetwork/server/session"
)

// A sign-in of a team's IdP (session/team_sign_in.go) is refused what belongs to
// the person beside that team. The api decides which routes those are
// (api/route_team_sign_in.go). The gate runs before the handler, and the answer
// is 403 with the JSON body {"error": ..., "code": "own_sign_in"}.

// RefuseTeamSignIns returns the route with a gate in front of its handler that
// refuses a credential of a team's IdP. Every other request reaches the handler
// unchanged.
func RefuseTeamSignIns(route *Route) *Route {
	refused := *route
	refused.teamSignInRefused = true
	refused.handler = teamSignInGate(route.handler)
	return &refused
}

// RefusesTeamSignIns reports whether the route has the gate.
func (self *Route) RefusesTeamSignIns() bool {
	return self.teamSignInRefused
}

func teamSignInGate(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if requestTeamSignIn(r) {
			RaiseHttpError(session.OwnSignInRequired(), w)
			return
		}
		handler(w, r)
	}
}

// Whether the request carries a verified credential of a team's IdP. A token
// that fails verification is left to the handler, whose authentication refuses
// it as it would without the gate.
func requestTeamSignIn(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.HasPrefix(token, "urn_") || !session.ByJwtTeamSsoUnverified(token) {
		// an API key authenticates as its network
		return false
	}
	byJwt, err := session.ParseByJwtForAudience(r.Context(), token, session.ByJwtAudienceApi)
	return err == nil && byJwt.TeamSso
}
