package handlers

import (
	"net/http"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// POST /network/idp (§7.6, TEAM-M6-05): Network class, the Owner's by the role
// gate. The body's client secret is sealed at once and never logged: the
// router logs a body's type, never its value.
func CreateNetworkIdp(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.CreateNetworkIdp, w, r)
}

// GET /auth/sso/callback?state=&code=[&error=] (§7.6, TEAM-M6-05): Public,
// its credential the flow its state names, taken once. It answers a redirect to
// the app that began the flow.
func NetworkSsoCallback(w http.ResponseWriter, r *http.Request) {
	controller.NetworkSsoCallback(w, r)
}

// POST /auth/sso-sign-in (§7.6): Public, its credential the code of the
// callback and the verifier its app holds. A request that links an identity
// carries the person's own sign-in too.
func NetworkSsoSignIn(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputOptionalAuthWhen(func(args *controller.NetworkSsoSignInArgs) bool {
		return args != nil && args.Link
	}, controller.NetworkSsoSignIn, w, r)
}
