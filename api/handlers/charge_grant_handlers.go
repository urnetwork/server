package handlers

import (
	"net/http"

	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
)

// Account › Connected apps (§7.8's charge row; owner decisions 812, 813): a person's own sign-ins at the TLS edge and
// its charge grants, under its own network credential (oauth/charge_grant.go; route_authz.go, route_permission.go).
// Each answers 503 until the binary links MG5, but for the applications below, which need none of its tables.

// GET /oauth/charge-grants: the sites the caller signed in to, each with its grant and this month's bytes.
func GetChargeGrants(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(oauth.GetChargeGrants, w, r)
}

// POST /oauth/charge-grant-revoke: one grant by its id, or a site by its origin.
func RevokeChargeGrant(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(oauth.RevokeChargeGrant, w, r)
}

// POST /oauth/endpoint-charges-end: the endpoint's own network ends every visitor's charge grant at one of its
// endpoints, at a BR5 visitors-pay Off cutover (QD-1868).
func EndEndpointCharges(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(oauth.EndEndpointCharges, w, r)
}

// GET /oauth/applications: the applications the caller approved at the consent page, and to a team's Owners and Admins
// every member's (oauth/application.go).
func GetApplications(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(oauth.GetApplications, w, r)
}

// POST /oauth/application-revoke: ends an application's access to the caller's network.
func RevokeApplication(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(oauth.RevokeApplication, w, r)
}
