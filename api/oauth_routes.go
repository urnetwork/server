package api

import (
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
)

// The authorization server routes (IDP.md). Served on the issuer host.
//
// The table is here rather than in oauth so that oauth does not import
// router: router's tests import model, and an oauth that model reached and that
// imported router made router's test build an import cycle. model no longer
// imports oauth (a credential rotation revokes the user's OAuth grants through
// model.RevokeUserGrantsInTx, since oauth imports model), but oauth still stays
// clear of router.
func oauthRoutes() []*router.Route {
	return []*router.Route{
		router.NewRoute("GET", "/\\.well-known/oauth-authorization-server", oauth.ServerMetadataHandler),
		router.NewRoute("GET", "/\\.well-known/openid-configuration", oauth.ServerMetadataHandler),
		router.NewRoute("GET", "/\\.well-known/jwks\\.json", oauth.JwksHandler),
		router.NewRoute("POST", "/oauth/token", oauth.TokenHandler),
		router.NewRoute("POST", "/oauth/register", oauth.RegisterHandler),
		router.NewRoute("POST", "/oauth/revoke", oauth.RevokeHandler),
		router.NewRoute("GET", "/oauth/userinfo", oauth.UserinfoHandler),
		// called by the consent page on the ur.io origin
		router.NewRoute("POST", "/oauth/authorize", oauth.AuthorizeHandler),
		router.NewRoute("POST", "/oauth/consent", oauth.ConsentHandler),
		// §7.8's edge login: a front sends its visitor here, on to the consent
		// page; and the id- set's keys its ID tokens verify by (edge_login.go)
		router.NewRoute("GET", "/oauth/authorize", oauth.AuthorizeRedirectHandler),
		router.NewRoute("GET", "/\\.well-known/ur/id-jwks\\.json", oauth.EdgeJwksHandler),
		// RFC 8628's device grant for ur-cli, and the consent page's two calls
		// for it (device_grant.go)
		router.NewRoute("POST", "/oauth/device_authorization", oauth.DeviceAuthorizationHandler),
		router.NewRoute("POST", "/oauth/device_consent", oauth.DeviceConsentHandler),
		router.NewRoute("POST", "/oauth/device_approve", oauth.DeviceApproveHandler),
		// Account › Connected apps: a person's own edge sign-ins and charge
		// grants (oauth/charge_grant.go)
		router.NewRoute("GET", "/oauth/charge-grants", handlers.GetChargeGrants),
		router.NewRoute("POST", "/oauth/charge-grant-revoke", handlers.RevokeChargeGrant),
		// and the applications it approved at the consent page
		// (oauth/application.go)
		router.NewRoute("GET", "/oauth/applications", handlers.GetApplications),
		router.NewRoute("POST", "/oauth/application-revoke", handlers.RevokeApplication),
		// a BR5 visitors-pay Off cutover: the endpoint's own network ends its
		// visitors' charges (oauth/charge_grant.go; QD-1868)
		router.NewRoute("POST", "/oauth/endpoint-charges-end", handlers.EndEndpointCharges),
	}
}
