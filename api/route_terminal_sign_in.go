package api

import (
	"github.com/urnetwork/sidecar"
)

// What a terminal's sign-in (session/terminal_sign_in.go) may call: the routes
// that `ur`'s own commands ask for, named one by one beside `ur`
// (sidecar.TerminalSignInRoutes), and nothing else. Every other route answers
// 403 terminal_sign_in before its handler runs, a new one too until somebody
// names it. The person who allowed it saw one command and may have been talked
// into it, so it changes no way to sign in, shares no device and says nowhere
// that money goes, it is not renewed, and nothing that stays a sign-in comes of
// it.
//
// A lasting credential that `ur` makes when the person asks for it by name stays
// possible, as with a sign-in that is typed there: an API key and an auth key.
// The consent page and `ur approve login` say so before the yes.
var terminalSignInRoutes = func() map[string]bool {
	routes := map[string]bool{}
	for _, routeKey := range sidecar.TerminalSignInRoutes() {
		routes[routeKey] = true
	}
	return routes
}()

// Whether a terminal's sign-in is refused on the route.
func terminalSignInRefused(routeKey string) bool {
	return !terminalSignInRoutes[routeKey]
}
