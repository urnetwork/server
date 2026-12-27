package api

// What a terminal's sign-in (session/terminal_sign_in.go) may not call. It is
// the person's own sign-in for some minutes, and what comes of it must not be a
// sign-in that stays. They answer 403 terminal_sign_in before the handler runs.
//
// A lasting credential that the person asks `ur` for by name stays possible, as
// with a sign-in that is typed there: an API key, an auth key, a way to sign in.
var terminalSignInRefusedRoutes = map[string]bool{
	"POST /auth/code-create":             true, // a code signs in for up to a day
	"POST /auth/network-refresh":         true, // its end is its end
	"POST /network/auth-client":          true, // a client's credential lasts 30 days
	"POST /network/register-client-v1":   true,
	"POST /oauth/authorize":              true, // a consent, which could allow the next terminal sign-in
	"POST /oauth/consent":                true,
	"POST /oauth/device_approve":         true,
	"POST /oauth/device_consent":         true,
	"POST /network/member-invite-accept": true, // `ur login --invite` has a consent of its own
}

// Whether a terminal's sign-in is refused on the route.
func terminalSignInRefused(routeKey string) bool {
	return terminalSignInRefusedRoutes[routeKey]
}
