package router

import (
	"net/http"
	"strings"

	"github.com/urnetwork/server/session"
)

// A terminal's sign-in (session/terminal_sign_in.go) is refused what would
// outlive it as a sign-in, or allow another one. The api decides which routes
// those are (api/route_terminal_sign_in.go). The gate runs before the handler,
// and the answer is 403 with the JSON body {"error": ..., "code":
// "terminal_sign_in"}.

// RefuseTerminalSignIns returns the route with a gate in front of its handler
// that refuses a terminal's sign-in. Every other request reaches the handler
// unchanged.
func RefuseTerminalSignIns(route *Route) *Route {
	refused := *route
	refused.terminalSignInRefused = true
	refused.handler = terminalSignInGate(route.handler)
	return &refused
}

// RefusesTerminalSignIns reports whether the route has the gate.
func (self *Route) RefusesTerminalSignIns() bool {
	return self.terminalSignInRefused
}

// A token that says it is one is refused unverified: it loses nothing, and one
// whose claim was taken out breaks its signature.
func terminalSignInGate(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if ok && !strings.HasPrefix(token, "urn_") && session.ByJwtTerminalUnverified(token) {
			RaiseHttpError(session.TerminalSignInRefused(), w)
			return
		}
		handler(w, r)
	}
}
