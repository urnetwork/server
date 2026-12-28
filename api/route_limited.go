package api

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// What a limited sign-in (session/limited_sign_in.go) may call. It serves the
// everyday things of an account. The acts below ask for a recent sign-in, and
// are refused to it with 403 sign_in_again before the handler runs:
//
//   - setting up a device, and approving another program;
//   - making an API key, an auth key, a team's credential or an invitation;
//   - adding, removing or changing a way to sign in, the address or the
//     recovery words;
//   - deleting the account or a team;
//   - moving money, changing where it is paid, and charging a stored card with
//     no page of the card's own between;
//   - changing where the network's names and mail lead.
//
// The rule refuses by default. Every route that administers the network or the
// account (Network, AppAdmin and OwnClientPayout) is refused unless
// limitedSignInRoutes opens it, so a new one is refused until somebody writes it
// there with a reason. TestEveryAdminRouteStandsOnOneSideForALimitedSignIn holds
// both sides.
//
// An account with no way to sign in at all, a legacy guest network's, cannot sign
// in again. Its limited sign-in may add its first way (POST /auth/add-auth), and
// is refused the rest until it has one.
//
// Four acts are decided further in, since the route serves others too. The
// removal of other people's clients in a team is refused by the controller
// (controller/network_member_act_controller.go), as the team's other acts on a
// person, which take a statement of a device (owner decision 1590). A mint of
// a sidecar's client on POST /network/auth-client is refused by the model
// (refuseLimitedSignInMarks), POST /oauth/authorize by its handler
// (oauth/limited_sign_in.go), and POST /auth/code-create makes a code whose
// sign-in is limited as well.

// The routes that administer the network or the account and that a limited
// sign-in may call. The reason stands beside each group.
var limitedSignInRoutes = map[string]bool{
	// reads of the account, its plan, its devices and its earnings
	"GET /account/api-keys":                   true,
	"GET /account/balance-codes":              true, // the redeemed ones, which are worth nothing
	"GET /account/networks":                   true,
	"GET /account/removal-teams":              true,
	"GET /account/payments":                   true,
	"GET /account/payout-wallet":              true,
	"GET /account/usage":                      true,
	"GET /account/wallets":                    true,
	"GET /abuse/cases":                        true,
	"GET /auth/email-change":                  true,
	"GET /device/associations":                true,
	"GET /device/share-code/([^/]+)/qr.png":   true, // draws the code its caller names
	"POST /device/share-status":               true, // reads how a code stands
	"GET /lag/drift-test":                     true,
	"GET /network/admin-events":               true,
	"GET /network/name":                       true,
	"GET /network/auth-keys":                  true,
	"GET /network/client-data-caps":           true,
	"GET /network/clients":                    true,
	"GET /network/dns":                        true,
	"GET /network/domains":                    true,
	"GET /network/embed":                      true,
	"GET /network/member-invites":             true,
	"GET /network/members":                    true,
	"GET /network/oauth-clients":              true,
	"GET /network/proxies":                    true,
	"GET /network/scim-changes":               true,
	"GET /network/session-operations/([^/]+)": true,
	"GET /network/sessions":                   true,
	"GET /network/team-billing":               true,
	"GET /network/team-charges":               true,
	"GET /network/team-settings":              true,
	"GET /network/usage":                      true,
	"GET /network/user":                       true,
	"POST /network/team-seats-quote":          true, // says what a change would cost
	"GET /oauth/applications":                 true,
	"GET /oauth/charge-grants":                true,
	"POST /oauth/consent":                     true, // what the consent page shows; it grants nothing
	"POST /oauth/device_consent":              true, // as POST /oauth/consent
	"GET /pay/gamma/settings":                 true,
	"GET /pay/gift/gamma-orders":              true, // with no code and no status token
	"GET /sidecar/availability":               true,
	"GET /sn/claim-relay":                     true,
	"GET /sn/fleet/claim":                     true,
	"GET /sn/fleet/device":                    true,
	"GET /sn/fleet/device/binding":            true,
	"GET /sn/wallet":                          true,
	"GET /stats/providers":                    true,
	"GET /stats/providers-overview-last-90":   true,
	"POST /stats/provider-last-90":            true,
	"POST /stats/provider-last-n":             true,
	"POST /stats/providers-last-n":            true,
	"POST /stats/providers-overview-last-n":   true,
	"GET /subscription/details":               true,
	"GET /wallet/balance":                     true,

	"POST /subscription/stripe/plan-change/preview": true, // says what a change would cost

	// the sign-in itself: each answers a credential that is limited too
	"POST /auth/code-create":             true,
	"POST /auth/network-refresh":         true,
	"POST /auth/network-switch":          true,
	"POST /network/team-create":          true,
	"POST /network/register-client-v1":   true, // a client with no mark, as a plain auth-client's
	"POST /network/member-invite-accept": true, // joins the person's own account to a team, by its invite

	// approving a program: the handler refuses what asks for a recent sign-in
	// and lets a visitor sign in at a published site
	"POST /oauth/authorize": true,

	// ending things: whoever sees something wrong acts at once
	"POST /account/api-key/remove":               true,
	"POST /account/api-key/revoke":               true,
	"POST /auth/email-change/cancel":             true,
	"POST /device/remove-association":            true,
	"POST /network/auth-key-revoke":              true,
	"POST /network/member-invite-revoke":         true,
	"POST /network/oauth-client-revoke":          true,
	"POST /network/proxy/openvpn-profile/revoke": true,
	"POST /network/remove-clients":               true, // the person's own; a team's others are refused further in
	"POST /network/revoke-other-sessions":        true,
	"POST /network/revoke-session":               true,
	"POST /oauth/application-revoke":             true,
	"POST /oauth/charge-grant-revoke":            true,
	"POST /oauth/endpoint-charges-end":           true,

	// the plan: buying opens the payment service's own page, and canceling
	// takes nothing away that resuming does not bring back
	"POST /network/team-checkout":             true,
	"POST /stripe/customer-portal":            true,
	"POST /stripe/payment-intent":             true,
	"POST /subscription/cancel":               true,
	"POST /subscription/resume":               true,
	"POST /subscription/stripe/payment-sheet": true,

	// the VPN: its proxies, their files and what its clients may use
	"POST /network/block-location":        true,
	"POST /network/client-acl-group":      true,
	"POST /network/client-data-cap":       true,
	"POST /network/proxy/openvpn-profile": true,
	"POST /network/proxy/rotate-exit":     true,
	"POST /network/proxy/wg-config":       true,
	"POST /network/unblock-location":      true,

	// a provider's own device signs these with a key of its own, and a claim
	// is paid to the coldkey the network already has
	"POST /sn/claim-relay/claim-now":      true,
	"POST /sn/fleet/device/leave":         true,
	"POST /sn/fleet/device/signature":     true,
	"POST /sn/head/binding":               true,
	"POST /account/wallets/verify-seeker": true, // reads a wallet's holdings

	// names, visibility and preferences
	"POST /account/change-name":                  true,
	"POST /account/claim-name":                   true,
	"POST /account/set-referral":                 true,
	"GET /account/unlink-referral-network":       true,
	"POST /device/set-association-name":          true,
	"POST /network/auth-key-name":                true,
	"POST /network/emoji":                        true,
	"POST /network/points-ranking-visibility":    true,
	"POST /network/ranking-visibility":           true,
	"POST /network/user/update":                  true,
	"POST /preferences/set-epoch-earnings-email": true,
	"POST /preferences/set-preferences":          true,

	// what a person asks us for
	"POST /abuse/appeal":          true,
	"POST /lag/drift-test":        true,
	"POST /network/embed/request": true,
	"POST /smtp/appeal":           true,
	"POST /team-launch/notice":    true,
}

// The routes any credential may call and a limited sign-in may not: what sets up
// or refuses a device of the network, or writes its signed record. A sidecar calls them with
// its own credential, which is never a limited sign-in. And what acts for a network in a case about its name,
// which somebody with no account does with no sign-in at all.
var limitedSignInRefusedRoutes = map[string]bool{
	"DELETE /network/bridge/share/([^/]+)": true,
	"POST /acl/accept-invite":              true,
	"POST /acl/invite":                     true,
	"POST /names/case":                     true,
	"POST /names/case-act":                 true,
	"POST /names/claim":                    true,
	"POST /network/config/adopt":           true,
	"POST /network/config/delta":           true,
	"POST /network/config/projection":      true,
	"POST /network/config/reseed":          true,
	"POST /network/member-invite-join":     true,
	"POST /sidecar/bind":                   true,
	"POST /sidecar/cloud-invite":           true,
	"POST /sidecar/enclave-invite":         true,
	"POST /sidecar/let-in":                 true,
	"POST /sidecar/storage-holder":         true,
	"POST /sidecar/waiting-refuse":         true,

	"PUT /network/bridge/share/([^/]+)/statement": true,
}

// Whether a limited sign-in is refused on the route.
func limitedSignInRefused(routeKey string, access routeAccess) bool {
	switch access {
	case routeAccessNetwork, routeAccessAppAdmin, routeAccessOwnClientPayout, routeAccessOwnDevice:
		return !limitedSignInRoutes[routeKey]
	}
	return limitedSignInRefusedRoutes[routeKey]
}

var limitedSignInRefusalCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "auth",
		Name:      "limited_sign_in_refusals_total",
		Help:      "Calls of a limited sign-in refused with sign_in_again, by route template and by what made the sign-in limited (claim: the limited claim; age: first made before full_sign_ins_since)",
	},
	[]string{"route", "cause"},
)

func init() {
	prometheus.MustRegister(limitedSignInRefusalCounter)
}

// Whether a user has a way to sign in, read live. Tests replace it.
var userHasAnyAuthMethod = model.HasAnyAuthMethod

// Whether the route is refused to the limited sign-in, which it then counts. A
// refusal is driven by client input, so its detail is logged at V(1) only.
func refuseLimitedSignIn(ctx context.Context, routeKey string, byJwt *session.ByJwt) bool {
	if routeKey == "POST /auth/add-auth" && !userHasAnyAuthMethod(ctx, byJwt.UserId) {
		return false
	}
	cause := "age"
	if byJwt.Limited {
		cause = "claim"
	}
	limitedSignInRefusalCounter.WithLabelValues(routeKey, cause).Inc()
	if glog.V(1) {
		glog.Infof("[auth][%s]limited sign-in (%s) refused on %s\n", byJwt.NetworkId, cause, routeKey)
	}
	return true
}
