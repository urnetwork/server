package api

// §7.5's roles at the routes (R-TEAM-2, D-TEAM-3, I-6; TEAM-M6-03): every
// route route_authz.go classifies Network or AppAdmin names the permission it
// asks of a team member's role, and of the rights the team's own roles give
// them (model.RolePermission, model.NetworkMemberAccess). A team member's
// credential, a network or client token naming a member, an API key whose
// creator is a member, or an admin token of a member, reaches such a route only
// where its role or rights, cut by its scopes, hold the permission; otherwise 403
// RolePermissionRefused, before the handler runs (router.RequireRolePermission).
//
// A route the table does not map asks RolePermissionOwner: owner-only, failing
// closed (D-TEAM-3), and TestEveryAdminRouteHasAPermission fails until it is
// mapped. Where what a route may do depends on its request, the gate asks the
// least the route serves and the route's model asks the rest: the three auth
// key routes ask RolePermissionOwnDevices, which every role holds, and their
// model takes a tagged key only from a role holding RolePermissionKeys or,
// for tags the caller owns under the network's tagOwners,
// RolePermissionOwnedTagKeys, a pre-approved one alike, and lists and revokes
// the network's every key only for a role holding RolePermissionKeys, every
// other member only the keys it created (network_auth_key_model.go's
// authKeyReachOf). A personal network's owner carries no member_id and
// passes, as do a personal network's API keys within their scopes; the
// strict_exp allowlist still refuses a sidecar's token on every route here,
// and the client token gate every client token on a Network route.
//
// The gate decides on the credential's claims as sent, before the handler
// authenticates it: a refusal answers 403 at once, and a credential the gate
// passes is still authenticated by the handler, so a forged claim gains
// nothing. Only a member credential's role and rights are read from Postgres,
// mirrored from the config repo (model.MemberRole). A token naming no member passes as a
// personal network's, reading no store; where the handler's state check adopts
// it as a converted network's first Owner's membership, its member_id the
// token's user (owner decision 854), the request's authentication asks the gate
// again of that member, which refuses it 403 as any member's.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
)

// The permission each Network and AppAdmin route asks, by "METHOD pattern".
var routePermissionByRoute = map[string]model.RolePermission{
	// the caller's own account, every person's in a team as in a personal
	// network (QD-1716): its sign-ins, seed phrases and codes
	"POST /auth/add-auth":              model.RolePermissionAccount,
	"POST /auth/remove-auth":           model.RolePermissionAccount,
	"POST /auth/generate-seedphrase":   model.RolePermissionAccount,
	"POST /auth/regenerate-seedphrase": model.RolePermissionAccount,
	"POST /auth/code-create":           model.RolePermissionAccount,
	// main's verified change of the account's sign-in email, and the change
	// waiting on its codes
	"GET /auth/email-change":          model.RolePermissionAccount,
	"POST /auth/email-change":         model.RolePermissionAccount,
	"POST /auth/email-change/confirm": model.RolePermissionAccount,
	"POST /auth/email-change/cancel":  model.RolePermissionAccount,
	// Account › Connected apps: the person's own sign-ins at the TLS edge and
	// its charge grants, which its own account consented to (§7.8)
	"GET /oauth/charge-grants":        model.RolePermissionAccount,
	"POST /oauth/charge-grant-revoke": model.RolePermissionAccount,
	// and the applications it approved, which it ends whatever its role is by
	// now; the model shows and ends another member's only for a role holding
	// RolePermissionMembers (oauth/application.go)
	"GET /oauth/applications":        model.RolePermissionAccount,
	"POST /oauth/application-revoke": model.RolePermissionAccount,
	// a BR5 visitors-pay Off cutover's last step, after the publishing device's
	// approved re-file is current: every role that may enroll its own devices
	// may end the charges at an endpoint one of them published (QD-1868). That
	// moves the visitors' bytes to the network's own balance, so the handler
	// refuses it while the endpoint still asks visitors to pay
	// (oauth/charge_grant.go's endpointChargesEndRefusal)
	"POST /oauth/endpoint-charges-end": model.RolePermissionOwnDevices,
	// a test environment's drain of the network's balance, the Owner's
	"POST /test/balance-drain":   model.RolePermissionOwner,
	"POST /test/balance-restore": model.RolePermissionOwner,

	// the Owner's: deletion and the network's sessions
	"POST /network/team-delete":  model.RolePermissionOwner,
	"POST /network/idp":          model.RolePermissionOwner,
	"POST /network/idp-secret":   model.RolePermissionOwner,
	"POST /network/idp-key":      model.RolePermissionOwner,
	"POST /network/idp-key-use":  model.RolePermissionOwner,
	"POST /network/idp-remove":   model.RolePermissionOwner,
	"POST /network/sso-required": model.RolePermissionOwner,
	// whom the caller may not invite stays out (ReadmitNetworkMembers)
	"POST /network/member-readmit": model.RolePermissionMembers,
	"POST /network/scim-token":     model.RolePermissionOwner,
	// Only the Owner may request an Embed pack and accept its terms.
	"POST /network/embed/request": model.RolePermissionOwner,
	"POST /network/embed/accept":  model.RolePermissionOwner,
	// where the team's sign-ins route, and where its admin events are sent
	"GET /network/domains":                    model.RolePermissionOwner,
	"POST /network/domain-add":                model.RolePermissionOwner,
	"POST /network/domain-verify":             model.RolePermissionOwner,
	"POST /network/domain-remove":             model.RolePermissionOwner,
	"POST /network/audit-webhook":             model.RolePermissionOwner,
	"GET /network/sessions":                   model.RolePermissionOwner,
	"POST /network/revoke-session":            model.RolePermissionOwner,
	"POST /network/revoke-other-sessions":     model.RolePermissionOwner,
	"GET /network/session-operations/([^/]+)": model.RolePermissionOwner,

	// the caller's own credential, account and preferences
	"POST /auth/network-delete":                  model.RolePermissionAccount,
	"POST /auth/network-refresh":                 model.RolePermissionSelf,
	"GET /network/user":                          model.RolePermissionSelf,
	"POST /preferences/set-preferences":          model.RolePermissionSelf,
	"POST /team-launch/notice":                   model.RolePermissionSelf,
	"POST /preferences/set-epoch-earnings-email": model.RolePermissionSelf,
	"POST /network/team-create":                  model.RolePermissionSelf,
	// a person's own joining and switching (§7.5)
	"POST /network/member-invite-accept": model.RolePermissionSelf,
	"POST /network/member-leave":         model.RolePermissionSelf,
	"POST /auth/network-switch":          model.RolePermissionSelf,
	"POST /auth/terminal-sign-in":        model.RolePermissionSelf, // the consent's own member, whatever their role
	// the networks the person may switch to, for the switcher (AN-12)
	"GET /account/networks":      model.RolePermissionSelf,
	"GET /account/removal-teams": model.RolePermissionAccount,

	// members and invitations: whom a caller may remove, and as which role they
	// may invite, the handler and the model ask further of one who holds people
	// alone (network_member_remove_controller.go, network_invite_model.go)
	"GET /network/members":               model.RolePermissionPeople,
	"POST /network/member-invite":        model.RolePermissionPeople,
	"POST /network/member-remove":        model.RolePermissionPeople,
	"POST /network/member-suspend":       model.RolePermissionPeople,
	"POST /network/member-restore":       model.RolePermissionPeople,
	"GET /network/scim-changes":          model.RolePermissionMembers,
	"GET /network/member-invites":        model.RolePermissionPeople,
	"POST /network/member-invite-revoke": model.RolePermissionPeople,
	// how people come into the team: its IdP, SCIM, domains and seats (AN-12)
	"GET /network/team-settings": model.RolePermissionMembers,
	// whether the team pays at other networks' sites: every member reads it, and
	// the model asks RolePermissionTeamCharges of a change, which it refuses with
	// a code of its own (network_team_charges_model.go)
	"GET /network/team-charges":  model.RolePermissionSelf,
	"POST /network/team-charges": model.RolePermissionSelf,

	// the network's own settings
	"POST /account/change-name":               model.RolePermissionAdmin,
	"POST /network/user/update":               model.RolePermissionAdmin,
	"POST /account/claim-name":                model.RolePermissionAdmin,
	"POST /network/emoji":                     model.RolePermissionAdmin,
	"POST /network/ranking-visibility":        model.RolePermissionAdmin,
	"POST /network/points-ranking-visibility": model.RolePermissionAdmin,
	"POST /account/set-referral":              model.RolePermissionAdmin,
	"GET /account/unlink-referral-network":    model.RolePermissionAdmin,

	// admissions: clients, devices and proxies
	"POST /network/register-client-v1":           model.RolePermissionDevices,
	"POST /network/remove-clients":               model.RolePermissionDevices,
	"POST /network/client-data-cap":              model.RolePermissionDevices,
	"POST /network/proxy/rotate-exit":            model.RolePermissionDevices,
	"POST /network/proxy/wg-config":              model.RolePermissionDevices,
	"POST /network/proxy/openvpn-profile":        model.RolePermissionDevices,
	"POST /network/proxy/openvpn-profile/revoke": model.RolePermissionDevices,
	"GET /device/associations":                   model.RolePermissionDevices,
	"POST /device/add":                           model.RolePermissionDevices,
	"POST /device/confirm-share":                 model.RolePermissionDevices,
	"POST /device/create-share-code":             model.RolePermissionDevices,
	"POST /device/remove-association":            model.RolePermissionDevices,
	"POST /device/set-association-name":          model.RolePermissionDevices,
	"GET /device/share-code/([^/]+)/qr.png":      model.RolePermissionDevices,
	"POST /device/share-status":                  model.RolePermissionDevices,

	// policy and network-wide rules
	"POST /network/block-location":   model.RolePermissionPolicy,
	"POST /network/unblock-location": model.RolePermissionPolicy,
	"POST /network/client-acl-group": model.RolePermissionPolicy,
	// §7.5's DNS permission (§12.8)
	"POST /network/dns/connect":            model.RolePermissionPolicy,
	"POST /network/dns/dmarc-manage":       model.RolePermissionPolicy,
	"POST /network/dns/records":            model.RolePermissionPolicy,
	"POST /network/dns/label-reclaim":      model.RolePermissionPolicy,
	"POST /network/dns/alias-claim":        model.RolePermissionPolicy,
	"POST /network/dns/alias-release":      model.RolePermissionPolicy,
	"POST /network/dns/custom-host-add":    model.RolePermissionPolicy,
	"POST /network/dns/custom-host-remove": model.RolePermissionPolicy,
	// the network's name, which every member reads; who may not act for it sees
	// neither a hidden account nor its claims and cases (model's
	// GetNetworkNameStatus). Then its claims, objections and cases
	"GET /network/name":               model.RolePermissionSelf,
	"POST /network/name/x-start":      model.RolePermissionPolicy,
	"POST /network/name/x-finish":     model.RolePermissionPolicy,
	"POST /network/name/claim":        model.RolePermissionPolicy,
	"POST /network/name/claim-cancel": model.RolePermissionPolicy,
	"POST /network/name/hand-over":    model.RolePermissionPolicy,
	"POST /network/name/object":       model.RolePermissionPolicy,
	"POST /network/name/show-handle":  model.RolePermissionPolicy,

	// a key for the caller's own devices, which every role makes (§7.5's
	// Member: own devices), and the keys the caller created, which every role
	// lists and revokes; the auth key model takes a tagged or pre-approved key
	// only from a caller whose role holds RolePermissionKeys, or keys for owned
	// tags for its own tags, and shows and revokes another's key only to a
	// caller whose role holds RolePermissionKeys (network_auth_key_model.go's
	// authKeyReachOf)
	"POST /network/auth-keys":       model.RolePermissionOwnDevices,
	"GET /network/auth-keys":        model.RolePermissionOwnDevices,
	"POST /network/auth-key-revoke": model.RolePermissionOwnDevices,
	// a key's sealed name, by whoever may revoke the key
	"POST /network/auth-key-name": model.RolePermissionOwnDevices,

	// keys and OAuth clients
	"GET /account/api-keys":             model.RolePermissionKeys,
	"POST /account/api-key":             model.RolePermissionKeys,
	"POST /account/api-key/remove":      model.RolePermissionKeys,
	"POST /account/api-key/revoke":      model.RolePermissionKeys,
	"POST /account/api-key/policy":      model.RolePermissionKeys,
	"GET /account/usage":                model.RolePermissionKeys,
	"GET /network/oauth-clients":        model.RolePermissionKeys,
	"POST /network/oauth-clients":       model.RolePermissionKeys,
	"POST /network/oauth-client-revoke": model.RolePermissionKeys,
	// the consent page's four routes, which also admit any member to an edge
	// sign-in and to `ur login`'s one command (refuseRolePermission)
	"POST /oauth/authorize":      model.RolePermissionKeys,
	"POST /oauth/consent":        model.RolePermissionKeys,
	"POST /oauth/device_consent": model.RolePermissionKeys,
	"POST /oauth/device_approve": model.RolePermissionKeys,

	// billing, payouts and wallets
	"GET /account/balance-codes":                    model.RolePermissionBilling,
	"GET /account/payments":                         model.RolePermissionBilling,
	"GET /account/payout-wallet":                    model.RolePermissionBilling,
	"POST /account/payout-wallet":                   model.RolePermissionBilling,
	"POST /account/wallet":                          model.RolePermissionBilling,
	"GET /account/wallets":                          model.RolePermissionBilling,
	"POST /account/wallets/remove":                  model.RolePermissionBilling,
	"POST /account/wallets/verify-seeker":           model.RolePermissionBilling,
	"POST /compute/paygo":                           model.RolePermissionBilling,
	"POST /stripe/payment-intent":                   model.RolePermissionBilling,
	"POST /subscription/stripe/payment-sheet":       model.RolePermissionBilling,
	"POST /subscription/stripe/trial-answer":        model.RolePermissionBilling, // charges the card that the payment sheet or the checkout took
	"POST /stripe/customer-portal":                  model.RolePermissionBilling,
	"POST /network/team-checkout":                   model.RolePermissionBilling,
	"GET /network/team-billing":                     model.RolePermissionBilling,
	"POST /network/team-seats-quote":                model.RolePermissionBilling,
	"POST /network/team-seats":                      model.RolePermissionBilling,
	"GET /subscription/details":                     model.RolePermissionBilling,
	"POST /subscription/cancel":                     model.RolePermissionBilling,
	"POST /subscription/resume":                     model.RolePermissionBilling,
	"POST /subscription/stripe/plan-change":         model.RolePermissionBilling,
	"POST /subscription/stripe/plan-change/preview": model.RolePermissionBilling,
	"GET /wallet/balance":                           model.RolePermissionBilling,
	"POST /wallet/circle-init":                      model.RolePermissionBilling,
	"POST /wallet/circle-transfer-out":              model.RolePermissionBilling,
	"POST /sn/fleet/authorization":                  model.RolePermissionBilling,
	"GET /sn/fleet/claim":                           model.RolePermissionBilling,
	"POST /sn/fleet/hotkey-signatures":              model.RolePermissionBilling,
	"POST /sn/fleet/top-up":                         model.RolePermissionBilling,
	"POST /sn/wallet/hotkey-consent":                model.RolePermissionBilling,
	"POST /sn/wallet/hotkey-delegation":             model.RolePermissionBilling,
	"POST /sn/wallet/network-consent":               model.RolePermissionBilling,
	// main's: the payout wallet's disconnect and its re-auth code, and Pay
	// with Gamma's automatic charges
	"POST /sn/wallet/disconnect-code": model.RolePermissionBilling,
	"POST /sn/wallet/disconnect":      model.RolePermissionBilling,
	"POST /pay/gamma/intent":          model.RolePermissionBilling,
	"POST /pay/gift/gamma-intent":     model.RolePermissionBilling,
	"GET /pay/gift/gamma-orders":      model.RolePermissionBilling,
	"GET /pay/gamma/settings":         model.RolePermissionBilling,
	"POST /pay/gamma/settings":        model.RolePermissionBilling,

	// main's lag.dev drift test Embed API, the Owner's until §7.5 places it:
	// the unmapped default, named
	"POST /lag/drift-test": model.RolePermissionOwner,
	"GET /lag/drift-test":  model.RolePermissionOwner,

	// §21.16's appeal of an abuse action: an Owner or an Admin
	"POST /abuse/appeal": model.RolePermissionAdmin,
	// §14.8's appeal of a mail halt: an Owner or an Admin
	"POST /smtp/appeal": model.RolePermissionAdmin,
	// §15.15's mail turned off for the whole network, and on again: the owner, or a Team's Owner or Admin
	"POST /mail/disable":      model.RolePermissionAdmin,
	"POST /mail/enable-again": model.RolePermissionAdmin,
	// §15.15's direct MX of a Team, which its model gives an Owner or an Admin
	"POST /mail/direct-mx":   model.RolePermissionAdmin,
	"DELETE /mail/direct-mx": model.RolePermissionAdmin,

	// reading settings, clients and the network's earnings
	"GET /network/clients":                  model.RolePermissionRead,
	"GET /abuse/cases":                      model.RolePermissionRead,
	"GET /network/admin-events":             model.RolePermissionRead,
	"GET /network/usage":                    model.RolePermissionRead,
	"GET /network/dns":                      model.RolePermissionRead,
	"GET /network/client-data-caps":         model.RolePermissionRead,
	"GET /network/embed":                    model.RolePermissionRead,
	"GET /network/proxies":                  model.RolePermissionRead,
	"GET /stats/providers":                  model.RolePermissionRead,
	"POST /stats/provider-last-90":          model.RolePermissionRead,
	"POST /stats/provider-last-n":           model.RolePermissionRead,
	"POST /stats/providers-last-n":          model.RolePermissionRead,
	"POST /stats/providers-overview-last-n": model.RolePermissionRead,
	"GET /stats/providers-overview-last-90": model.RolePermissionRead,
}

// The routes a network OAuth client's token reaches (§7.8, D-TEAM-6;
// TEAM-M6-08), by method and path: auth_keys' keys, which CI pairs with its
// Delegation, devices:core's clients, and policy:read's and logs:read's reads.
// Each route's role gate still cuts the token to its creator's role ∩ its
// scopes; every other route refuses the token (session.RegisterOauthClientRoute).
var oauthClientTokenRoutes = [][2]string{
	{http.MethodGet, "/network/auth-keys"},
	{http.MethodPost, "/network/auth-keys"},
	{http.MethodPost, "/network/auth-key-revoke"},
	{http.MethodGet, "/network/clients"},
	{http.MethodPost, "/network/remove-clients"},
	{http.MethodGet, "/network/admin-events"},
}

func init() {
	for _, route := range oauthClientTokenRoutes {
		session.RegisterOauthClientRoute(route[0], route[1])
	}
}

// Routes that every credential of a personal network reaches, a device's client
// token and an API key of any scope included, and that ask a team member's
// role all the same: no team member opens a page to pay on for the network
// without the right to its billing. GET /sidecar/availability refuses an API
// key in its handler, and a client token that is no device of the network's own
// people by its class.
var memberPermissionByRoute = map[string]model.RolePermission{
	"POST /stripe/create-checkout-session": model.RolePermissionBilling,
	"POST /solana/payment-intent":          model.RolePermissionBilling,
	"POST /subscription/create-payment-id": model.RolePermissionBilling,
	// Every role can check whether its network permits enrolling its own device.
	"GET /sidecar/availability": model.RolePermissionOwnDevices,
}

// The permission routeKey asks: its table entry, and the Owner's for a route
// the tables do not map.
func routePermissionFor(routeKey string) model.RolePermission {
	if permission, ok := routePermissionByRoute[routeKey]; ok {
		return permission
	}
	if permission, ok := memberPermissionByRoute[routeKey]; ok {
		return permission
	}
	return model.RolePermissionOwner
}

var rolePermissionRefusalCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "auth",
		Name:      "role_permission_refusals_total",
		Help:      "Calls the role gate refuses (§7.5, D-TEAM-3), by route template and the permission the route asks",
	},
	[]string{"route", "permission"},
)

func init() {
	prometheus.MustRegister(rolePermissionRefusalCounter)
}

// What the gate reads of a request's credential: whose role, if a member's,
// and the scopes that cut it.
type roleCredential struct {
	networkId server.Id
	// nil for a personal network's owner
	memberId *server.Id
	// nil for no scopes of the credential's own
	scopes []string
	// A signed person's session may visit a site published by a Team they belong to.
	signedInPerson bool
	// The person's sign-in that the credential is of, nil for none.
	sessionId *server.Id
	// A team's IdP gave that sign-in, which speaks for the person in the team
	// alone (route_team_sign_in.go).
	teamSso bool
}

// The role credential of the request, false for none the gate asks about: no
// credential, one that does not parse, or a personal network's token. Claims
// are read as sent; the handler authenticates them (the file header). A token
// naming no member is a personal network's, but where the request's context
// names the member its state check adopted it as (session.WithAdoptedMember),
// it is that member's (owner decision 854).
func roleCredentialOf(r *http.Request) (*roleCredential, bool) {
	authorization := r.Header.Get("Authorization")
	ctx := r.Context()
	switch {
	case strings.HasPrefix(authorization, "Bearer urn_"):
		byKey := session.NetworkByApiKey(authorization[len("Bearer "):], ctx)
		if byKey == nil {
			return nil, false
		}
		return &roleCredential{networkId: byKey.NetworkId, memberId: byKey.MemberId, scopes: byKey.Scopes}, true
	case strings.HasPrefix(authorization, "Bearer ") && session.IsOauthClientToken(authorization[len("Bearer "):]):
		// a team's network OAuth client: its creating member's role, cut by the
		// token's scopes (§7.8's scopes ∩ creator)
		claims := &oauth.OauthClientTokenClaims{}
		if _, _, err := gojwt.NewParser().ParseUnverified(authorization[len("Bearer "):], claims); err != nil {
			return nil, false
		}
		memberId := claims.MemberId
		return &roleCredential{networkId: claims.NetworkId, memberId: &memberId, scopes: strings.Fields(claims.Scope)}, true
	case strings.HasPrefix(authorization, "Bearer "):
		byJwt, err := session.ParseByJwtUnverified(ctx, authorization[len("Bearer "):])
		if err != nil {
			return nil, false
		}
		if byJwt.MemberId == nil {
			// a token naming no member is a personal network's, unless the
			// state check adopted it as a converted network's first Owner's
			// membership (owner decision 854), whose role the request's
			// authentication asks the gate of (router.RequireRolePermission)
			memberId, adopted := session.AdoptedMemberFromContext(ctx)
			if !adopted {
				return nil, false
			}
			byJwt.MemberId = &memberId
		}
		memberId := *byJwt.MemberId
		return &roleCredential{
			networkId:      byJwt.NetworkId,
			memberId:       &memberId,
			signedInPerson: byJwt.ClientId == nil && byJwt.ApiKeyId == nil && !byJwt.GuestMode,
			sessionId:      byJwt.SessionId,
			teamSso:        byJwt.TeamSso,
		}, true
	case strings.HasPrefix(authorization, "DPoP "):
		claims := &oauth.AdminTokenClaims{}
		if _, _, err := gojwt.NewParser().ParseUnverified(authorization[len("DPoP "):], claims); err != nil {
			return nil, false
		}
		scopes := strings.Fields(claims.Scope)
		if !model.NetworkIsTeam(ctx, claims.NetworkId) {
			// a personal network's admin token names its owner's user
			return &roleCredential{networkId: claims.NetworkId, scopes: scopes}, true
		}
		memberId := claims.MemberId
		return &roleCredential{networkId: claims.NetworkId, memberId: &memberId, scopes: scopes}, true
	}
	return nil, false
}

// Whether the body of POST /network/revoke-session names sessionId, read within a bound far over what it holds, and left
// readable for the handler, which reads it the same way.
func namesOwnSession(r *http.Request, sessionId server.Id) bool {
	if r.Body == nil {
		return false
	}
	const limit = 4 * 1024
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	args := &session.RevokeSessionArgs{}
	return err == nil && len(body) <= limit && json.Unmarshal(body, args) == nil && args.SessionId == sessionId
}

// Whether a route of memberPermissionByRoute refuses the request: a team
// member's credential alone is asked, as refuseRolePermission asks it. A
// personal network's passes, whatever its scopes.
func refuseMemberPermission(r *http.Request, routeKey string) bool {
	credential, ok := roleCredentialOf(r)
	return ok && credential.memberId != nil && refuseRolePermission(r, routeKey)
}

// Whether the role gate refuses the request on routeKey: a member credential
// whose role and rights, cut by its scopes, lack the route's permission, or a scoped
// credential of a personal network whose scopes lack it. A member whose role
// cannot be read is refused.
func refuseRolePermission(r *http.Request, routeKey string) bool {
	credential, ok := roleCredentialOf(r)
	if !ok {
		return false
	}
	permission := routePermissionFor(routeKey)
	refused := false
	if credential.memberId == nil {
		// a personal network's owner, within its credential's scopes
		refused = !model.ScopesPermit(credential.scopes, permission)
	} else {
		access, ok := model.MemberRole(r.Context(), credential.networkId, *credential.memberId)
		refused = !ok || !model.AccessAndScopesPermit(access, credential.scopes, permission)
		// The same two routes also sign a visitor in to a first-party members site.
		// Only that distinct OIDC request may proceed to the destination's membership check.
		if refused && ok && credential.signedInPerson &&
			(routeKey == "POST /oauth/consent" || routeKey == "POST /oauth/authorize") &&
			oauth.IsEdgeSignInRequest(r) {
			return false
		}
		// The consent page's routes also approve `ur login`'s one command, a
		// single-use key for the person's own devices, which every role makes:
		// the admin token it leads to creates only that key, which the auth key
		// model holds to the member's own devices (oauth/urcli_own_key.go).
		if refused && ok && credential.signedInPerson &&
			model.AccessAndScopesPermit(access, credential.scopes, model.RolePermissionOwnDevices) {
			switch routeKey {
			case "POST /oauth/consent", "POST /oauth/authorize":
				if oauth.IsUrcliOwnKeyRequest(r) {
					return false
				}
			case "POST /oauth/device_consent", "POST /oauth/device_approve":
				if oauth.IsUrcliOwnKeyDeviceRequest(r) {
					return false
				}
			}
		}
		// And `ur`'s one command that ends the person's own membership of this
		// team (oauth/urcli_own_leave.go), and the one that signs the person in on
		// a terminal of theirs (oauth/urcli_sign_in.go), which every role may.
		if refused && ok && credential.signedInPerson &&
			model.AccessAndScopesPermit(access, credential.scopes, model.RolePermissionSelf) {
			switch routeKey {
			case "POST /oauth/consent", "POST /oauth/authorize":
				if oauth.IsUrcliOwnLeaveRequest(r, credential.networkId, *credential.memberId) || oauth.IsUrcliSignInRequest(r) {
					return false
				}
			case "POST /oauth/device_consent", "POST /oauth/device_approve":
				if oauth.IsUrcliOwnLeaveDeviceRequest(r, credential.networkId, *credential.memberId) || oauth.IsUrcliSignInDeviceRequest(r) {
					return false
				}
			case "POST /network/revoke-session":
				// signing out: the caller's own session alone, while any
				// other of the network's is the Owner's to end
				if credential.sessionId != nil && namesOwnSession(r, *credential.sessionId) {
					return false
				}
			}
		}
		// And every other one of `ur`'s commands whose own route the role
		// permits, which that route asks again of the token the consent leads
		// to (oauth/urcli_role_command.go): a member of any role accepts an
		// invitation so. What a team's IdP's sign-in may not call itself it
		// approves for no command either.
		if refused && ok && credential.signedInPerson {
			commandRoute := ""
			switch routeKey {
			case "POST /oauth/consent", "POST /oauth/authorize":
				commandRoute = oauth.UrcliRoleCommandRoute(r)
			case "POST /oauth/device_consent", "POST /oauth/device_approve":
				commandRoute = oauth.UrcliRoleCommandDeviceRoute(r)
			}
			if commandRoute != "" && !(credential.teamSso && teamSignInRefused(commandRoute)) &&
				model.AccessAndScopesPermit(access, credential.scopes, routePermissionFor(commandRoute)) {
				return false
			}
		}
	}
	if refused {
		rolePermissionRefusalCounter.WithLabelValues(routeKey, string(permission)).Inc()
		if glog.V(1) {
			glog.Infof("[auth][%s]role refused on %s, which asks %s\n", credential.networkId, routeKey, permission)
		}
	}
	return refused
}
