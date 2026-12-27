package controller

// §7.5's one person in several networks (TEAM-M6-04; R-TEAM-3, D-TEAM-16, I-6;
// server/IDP.md §2): a credential names one network, so a person moves between
// its personal network and the teams it is a member of by exchanging the
// credential it holds for one of another network.
//
//	switch   POST /auth/network-switch {network_id}: the caller's own network
//	         credential, never a client's, an API key or an admin token, buys
//	         a network credential of the same user for the target, where the
//	         user signs in (model.ResolveNetworkSignIn): a personal network it
//	         owns or a team it is a live member of. The target's sign-in rule
//	         holds: an SSO-required team refuses every switch, since no
//	         credential of another network came through the team's IdP (§7.6),
//	         and its members sign in through the IdP alone. Nor does a sign-in
//	         that came through a team's IdP buy one for any other network: that
//	         IdP authenticates its own network alone (§7.6), and could name
//	         anyone it likes
//
// The invitations themselves are model/network_invite_model.go's.

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The session row's kind for a switched credential.
const networkSwitchSessionKind = "network_switch"

const (
	networkSwitchCredentialMessage = "A network is switched with a person's own sign-in."
	networkSwitchSameMessage       = "You are signed in to this network."
	networkSwitchNoAccessMessage   = "You have no access to that network."
	networkSwitchNoRepairMessage   = "Only an Owner whom the team's IdP keeps out can repair it this way."
)

type NetworkSwitchArgs struct {
	NetworkId server.Id `json:"network_id"`
	// an Owner whom the team's IdP keeps out asks for the repair of it
	// (model/network_team_repair_model.go) in place of the switch
	Repair bool `json:"repair,omitempty"`
}

// The codes of a refused switch that an app acts on.
const (
	// the team signs in through its IdP alone
	NetworkSwitchErrorSsoRequired = session.TeamSsoRequiredCode
	// the person signs in to nothing there, or not any more
	NetworkSwitchErrorNoAccess = "no_access"
)

type NetworkSwitchError struct {
	// a NetworkSwitchError* value, where there is one
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	// the caller is an Owner of the team and may ask with repair
	CanRepair bool `json:"can_repair,omitempty"`
}

// Prints without the credential.
type NetworkSwitchResult struct {
	ByJwt       string                  `json:"by_jwt,omitempty"`
	NetworkId   *server.Id              `json:"network_id,omitempty"`
	NetworkName string                  `json:"network_name,omitempty"`
	MemberId    *server.Id              `json:"member_id,omitempty"`
	Role        model.NetworkMemberRole `json:"role,omitempty"`
	// what the team's own roles let the person do beside it, by name; left out for none
	Rights []string `json:"rights,omitempty"`
	// what repair asked for: no sign-in to the team
	Repair *model.NetworkTeamRepair `json:"repair,omitempty"`
	Error  *NetworkSwitchError      `json:"error,omitempty"`
}

// Never the credential.
func (self *NetworkSwitchResult) String() string {
	return "NetworkSwitchResult{}"
}

// As String, for %#v.
func (self *NetworkSwitchResult) GoString() string {
	return self.String()
}

// POST /auth/network-switch (see the file header).
func NetworkSwitch(args *NetworkSwitchArgs, clientSession *session.ClientSession) (*NetworkSwitchResult, error) {
	byJwt := clientSession.ByJwt
	// The destination gets a new sign-in, a limited one for a limited caller
	// (session/limited_sign_in.go). A marked auth-code credential stays
	// tied to its API key and has no authority to make that exchange.
	if byJwt == nil || byJwt.ClientId != nil || byJwt.ApiKeyId != nil || clientSession.ApiKeyAuthenticated || clientSession.UnsignedIdentity {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkSwitchCredentialMessage)
	}
	// nor is one that a team's IdP gave, which answers for that team alone
	if viaIdp, err := byJwt.AuthenticatedWithTeamIdp(clientSession.Ctx); err != nil {
		return nil, err
	} else if viaIdp {
		return nil, session.OwnSignInRequired()
	}
	refuse := func(message string) (*NetworkSwitchResult, error) {
		return &NetworkSwitchResult{Error: &NetworkSwitchError{Message: message}}, nil
	}
	if args.NetworkId == byJwt.NetworkId {
		return refuse(networkSwitchSameMessage)
	}
	closed := func(code string, message string) (*NetworkSwitchResult, error) {
		return &NetworkSwitchResult{Error: &NetworkSwitchError{
			Code: code, Message: message, CanRepair: model.NetworkTeamRepairOpen(clientSession.Ctx, args.NetworkId, byJwt.UserId),
		}}, nil
	}
	if args.Repair {
		repair, err := model.OfferNetworkTeamRepair(clientSession, args.NetworkId)
		if err != nil {
			return nil, err
		}
		if repair == nil {
			return refuse(networkSwitchNoRepairMessage)
		}
		return &NetworkSwitchResult{NetworkId: &repair.NetworkId, NetworkName: repair.NetworkName, Repair: repair}, nil
	}
	signed, signIn, err := model.SwitchNetworkSignIn(clientSession, args.NetworkId, networkSwitchSessionKind)
	if errors.Is(err, model.ErrNetworkSsoRequired) {
		return closed(NetworkSwitchErrorSsoRequired, model.ErrNetworkSsoRequired.Error())
	}
	if err != nil {
		return nil, err
	}
	if signIn == nil {
		return closed(NetworkSwitchErrorNoAccess, networkSwitchNoAccessMessage)
	}
	networkId := signIn.NetworkId
	return &NetworkSwitchResult{
		ByJwt:       signed,
		NetworkId:   &networkId,
		NetworkName: signIn.NetworkName,
		MemberId:    signIn.MemberId,
		Role:        signIn.Role,
		Rights:      signIn.Access().RightNames(),
	}, nil
}
