package oauth

// Sign-in at the TLS edge for outside accounts (§7.8's accounts and charge rows, §13.7's audience and visitors-pay
// rows; owner decisions 811 to 813, UI-20): the issuer's half of the accounts and invited audiences, the remembered
// consent and the accept_charge rule, beside edge_login.go's members.
//
//	accounts   any signed-in URnetwork account but a guest or a lag guest: the visitor's own network credential, a
//	           person's sign-in (edgeAuthorizingUser), whose network it signs in to still and, where that is a Team
//	           requiring its IdP, through that IdP. A sign-in that a Team's IdP gave serves the sites of that Team
//	           alone. The token names the visitor's own network and user
//	invited    such an account one of whose verified emails, hashed with the origin by sidecar.TlsInviteHash, is among
//	           the request's ur_invite values (the owner's answer to tls-signin-plan-invite-identity, QD-1503), refused
//	           otherwise with not_invited, which the consent page names; a visitor with no verified email is never
//	           invited. At most EdgeLoginSettings.InviteMaxCount values, each one hash
//	consent    asked the first time a visitor signs in to an accounts or invited origin, or to any origin whose grant
//	           asks accept_charge, and again when the sign-in asks more: another network than the remembered one, or
//	           accept_charge where the remembered sign-in holds none (tls-signin-plan-remembered-sign-ins, QD-1507)
//	charge     accept_charge only where the grant's visitor_pays is ask or required; under required a sign-in without
//	           it is refused with accept_charge_required. A request that states none keeps what the visitor's
//	           remembered sign-in consented to, so a remembered sign-in renews without a prompt (owner decision 812).
//	           The grant itself is charge_grant.go's, and where none can be issued accept_charge is refused with
//	           accept_charge_unavailable
//	client     the client that signed in, recorded on the code (oauth_authorization_code.ur_client_id) and named in the
//	           token's ur_client_id; a person's own sign-in, the one credential an edge login takes (I-6), holds
//	           none, so the claim is omitted (the owner's answer to tls-signin-plan-client-claim, QD-1502)
//
// Nothing here logs or returns an email, an invite or a hash (I-7, I-13): a refusal names its reason alone.

import (
	"context"
	"encoding/base64"
	"fmt"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The bytes an invite's hash keeps: sidecar.TlsInviteHash's definition (tls-signin-plan-invite-identity), which the
// front and the issuer compare byte for byte, not a bound.
const edgeInviteHashByteCount = 16

// The account an accounts or invited endpoint of networkId signs in: the visitor's own network credential, never a guest's, a lag
// guest's or one whose network the user no longer signs in to.
func edgeAccountSignIn(ctx context.Context, networkId server.Id, user *AuthorizingUser, audience string) (*edgeVisitor, error) {
	if user == nil || user.NetworkId == (server.Id{}) || user.UserId == (server.Id{}) {
		return nil, ErrEdgeVisitorRefused
	}
	// a guest's credential, a lag.dev guest's, and a legacy guest account
	// with no sign-in method, which its stale claims do not tell apart
	// (model.HasAnyAuthMethod)
	if user.GuestMode || (user.edgeCredential != nil && user.edgeCredential.LagGuest) || !model.HasAnyAuthMethod(ctx, user.UserId) {
		return nil, errUnauthorizedGuestNetwork
	}
	signIn := model.ResolveNetworkSignIn(ctx, user.UserId, user.NetworkId, server.NowUtc())
	if signIn == nil {
		return nil, ErrEdgeVisitorRefused
	}
	if err := refuseEdgeTeamSignIn(ctx, networkId, user, signIn); err != nil {
		return nil, err
	}
	return &edgeVisitor{
		audience:    audience,
		userId:      user.UserId,
		subjectId:   user.UserId,
		networkId:   user.NetworkId,
		networkName: signIn.NetworkName,
		clientId:    user.ClientId,
	}, nil
}

// Whether the invite list the request carries names one of the user's verified emails for origin. More values than
// InviteMaxCount, or one that is no invite's hash, is a malformed request; no match is ErrEdgeVisitorNotInvited.
func edgeVisitorInvited(ctx context.Context, origin *EdgeOrigin, invites []string, userId server.Id) error {
	settings := currentEdgeLoginSettings()
	if settings.InviteMaxCount < len(invites) {
		return fmt.Errorf("%w: more ur_invite values than an invite list holds", ErrInvalidRequest)
	}
	inviteSet := map[string]bool{}
	for _, invite := range invites {
		decoded, err := base64.RawURLEncoding.DecodeString(invite)
		if err != nil || len(decoded) != edgeInviteHashByteCount {
			return fmt.Errorf("%w: a ur_invite value is no invite", ErrInvalidRequest)
		}
		inviteSet[invite] = true
	}
	if len(inviteSet) == 0 {
		return ErrEdgeVisitorNotInvited
	}
	for _, email := range model.GetTlsVisitorVerifiedEmails(ctx, userId) {
		if inviteSet[sidecar.TlsInviteHash(origin.Origin, email)] {
			return nil
		}
	}
	return ErrEdgeVisitorNotInvited
}

// Whether a remembered sign-in covers what this one asks: the same network, and accept_charge where the endpoint
// asks it.
func edgeRememberedSatisfies(remembered *model.TlsSignIn, endpoint *EdgeEndpoint, visitor *edgeVisitor) bool {
	if remembered == nil {
		return false
	}
	if remembered.NetworkId != visitor.networkId {
		return false
	}
	if endpoint.asksCharge() && !remembered.AcceptCharge {
		return false
	}
	return true
}

// Whether the consent page asks the visitor before this sign-in: never under members with nothing to pay, otherwise
// the first time, when the request asks more than the remembered sign-in holds, and wherever prompt=consent asks it.
func edgeConsentRequired(ctx context.Context, origin *EdgeOrigin, endpoint *EdgeEndpoint, visitor *edgeVisitor, prompt string) bool {
	if !endpoint.consentApplies() {
		return false
	}
	if prompt == "consent" {
		return true
	}
	return !edgeRememberedSatisfies(model.GetTlsSignIn(ctx, visitor.userId, origin.Origin), endpoint, visitor)
}

// The sign-in's accept_charge: what the request states where the endpoint asks it, else what the visitor's
// remembered sign-in at the origin, of the same network, consented to. accept_charge where the endpoint asks none is
// a malformed request, and none under required is refused.
func edgeAcceptCharge(ctx context.Context, tx server.PgTx, origin *EdgeOrigin, request *AuthorizationRequest, endpoint *EdgeEndpoint, visitor *edgeVisitor) (bool, error) {
	if !endpoint.asksCharge() {
		if request.AcceptCharge != nil && *request.AcceptCharge {
			return false, fmt.Errorf("%w: accept_charge where the origin asks none", ErrInvalidRequest)
		}
		return false, nil
	}
	acceptCharge := false
	if request.AcceptCharge != nil {
		acceptCharge = *request.AcceptCharge
	} else if remembered := model.GetTlsSignInWithQuery(ctx, tx, visitor.userId, origin.Origin); remembered != nil && remembered.NetworkId == visitor.networkId {
		acceptCharge = remembered.AcceptCharge
	}
	if endpoint.requiresCharge() && !acceptCharge {
		return false, ErrEdgeAcceptChargeRequired
	}
	return acceptCharge, nil
}

// What the consent page shows for an edge sign-in (DESIGN-UI.md's consent screen; the plan's section 3): the
// endpoint's name and its network's, the network the token will name, the audience and visitor_pays, and whether to
// ask. The request is validated first, so a refused visitor sees the refusal, never a consent.
func describeEdgeConsent(ctx context.Context, origin *EdgeOrigin, request *AuthorizationRequest, user *AuthorizingUser, prompt string) (*ConsentResult, error) {
	endpoint, visitor, err := validateEdgeSignIn(ctx, origin, request, user)
	if err != nil {
		return nil, err
	}
	// a team that doesn't pay at other networks' sites (owner decision 1145): a site that asks is read as asking
	// nothing, and one that requires it signs no one in. The page says both, so it is always shown for the second
	teamChargesOff := endpoint.asksCharge() && !model.NetworkPaysAtSitesOf(ctx, visitor.networkId, origin.NetworkId)
	// with no charge grant to issue, a site that requires one signs no one in, and one that asks is read as asking
	// nothing
	chargeUnavailable := endpoint.asksCharge() && !teamChargesOff && !edgeChargeAvailable(user)
	if chargeUnavailable && endpoint.requiresCharge() {
		return nil, ErrEdgeAcceptChargeUnavailable
	}
	asked := endpoint
	if chargeUnavailable || teamChargesOff {
		asked = endpoint.withoutCharge()
	}
	endpointNetworkName := visitor.networkName
	if visitor.networkId != origin.NetworkId {
		endpointNetworkName = networkNameForNetwork(ctx, origin.NetworkId)
	}
	return &ConsentResult{
		ClientName:              origin.clientName(),
		ClientUri:               origin.Origin,
		Scopes:                  []string{EdgeScopeOpenid},
		NetworkName:             visitor.networkName,
		Issuer:                  Issuer(),
		ConsentRequired:         teamChargesOff && endpoint.requiresCharge() || edgeConsentRequired(ctx, origin, asked, visitor, prompt),
		EdgeAudience:            visitor.audience,
		VisitorPays:             endpoint.visitorPaysText(),
		AcceptChargeUnavailable: chargeUnavailable,
		TeamChargesOff:          teamChargesOff,
		EndpointName:            origin.Name(),
		EndpointNetworkName:     endpointNetworkName,
		NameChangedMs:           model.NetworkNameChangedMs(ctx, endpointNetworkName),
	}, nil
}
