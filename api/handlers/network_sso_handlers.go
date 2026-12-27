package handlers

import (
	"net/http"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

// POST /network/idp (§7.6, TEAM-M6-05): Network class, the Owner's by the role
// gate. The client secret is sealed at once and never logged: the router logs a
// body's type, never its value. ur-cli's command sends it in a header, since its
// body is what the consent page shows.
func CreateNetworkIdp(w http.ResponseWriter, r *http.Request) {
	impl := func(args *model.CreateNetworkIdpArgs, clientSession *session.ClientSession) (*model.CreateNetworkIdpResult, error) {
		args.HeaderSecret = r.Header.Get(sidecar.AdminCommandSecretHeader)
		return model.CreateNetworkIdp(args, clientSession)
	}
	router.WrapWithInputRequireAuth(impl, w, r)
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

// POST /network/idp-secret: a new client secret for a team's IdP. ur-cli's
// command sends it in a header, as an added IdP's.
func SetNetworkIdpSecret(w http.ResponseWriter, r *http.Request) {
	impl := func(args *model.NetworkIdpSecretArgs, clientSession *session.ClientSession) (*model.NetworkIdpChangeResult, error) {
		args.HeaderSecret = r.Header.Get(sidecar.AdminCommandSecretHeader)
		return model.SetNetworkIdpSecret(args, clientSession)
	}
	router.WrapWithInputRequireAuth(impl, w, r)
}

// POST /network/idp-key: makes the team's first sign-in key, or its next one.
func MakeNetworkIdpKey(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.MakeNetworkIdpKey, w, r)
}

// POST /network/idp-key-use: the team's next sign-in key takes over.
func UseNetworkIdpKey(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.UseNetworkIdpKey, w, r)
}

// GET /auth/sso/keys/<network_id>: the team's public sign-in keys, for its IdP.
// Public: it reads no credential.
func NetworkIdpKeys(w http.ResponseWriter, r *http.Request) {
	controller.NetworkIdpKeys(w, r)
}

// POST /network/idp-remove: removes a team's IdP.
func RemoveNetworkIdp(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.RemoveNetworkIdp, w, r)
}

// POST /network/sso-required: whether the team takes its IdP's sign-ins alone.
func SetNetworkSsoRequired(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.SetNetworkSsoRequired, w, r)
}

// POST /network/member-readmit: lets members in again whose IdP is gone.
func ReadmitNetworkMembers(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.ReadmitNetworkMembers, w, r)
}

// POST /auth/team-repair: what an Owner does whom the team's IdP keeps out. It
// reads no credential but the repair in its body.
func RepairNetworkTeam(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(model.RepairNetworkTeam, w, r)
}
