package model

// §7.6's rule that a team signs in only through its IdP: network_team's
// sso_required, which MintNetworkSignIn and session.RefuseOutsideTeamIdpInTx
// read at each sign-in and GET /network/team-settings answers.
//
//	require   POST /network/sso-required {required: true}, the Owner's: from its
//	          commit on every sign-in to the team but its IdP's is refused.
//	          Sessions signed in before it stay, as any member's do
//	stop      {required: false} takes the person's other sign-ins again
//
// Requiring is refused while the team has no IdP, which would leave nobody a
// way in, and until the caller itself has signed in through one of the team's
// IdPs. The first Owner of a team converted in place (owner decision 854) signs
// in to that team with its own account, so with no identity linked at the IdP
// the rule would shut out the one person who can end it, for good once its
// sessions end.
//
// Each change writes an admin event and owes Owners and Admins the network
// authority notice (R-TEAM-12): stopping adds ways to sign in, and requiring
// takes them from every member. A call that changes nothing does neither.

import (
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The admin event words of the team's sign-in rule. The target carries no id.
const (
	AdminEventTargetSsoRequired       = "sso_required"
	AdminEventActionSsoRequiredSet    = "sso_required.set"
	AdminEventActionSsoRequiredRemove = "sso_required.remove"
)

// The sign-in rule route's refusals, fixed text that names no id.
const (
	networkSsoRequiredRefusedMessage  = "Only the team's Owners may set how it signs in."
	networkSsoRequiredNoTeamMessage   = "Only a team network has an IdP."
	networkSsoRequiredNoIdpMessage    = "Connect the team's IdP before you require it."
	networkSsoRequiredUnlinkedMessage = "Sign in to this team through its IdP once before you require it."
)

func init() {
	// `ur admin idp require`: a one-command admin token reaches the route, its
	// use spent in the route's transaction
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/sso-required")
}

// POST /network/sso-required's body.
type NetworkSsoRequiredArgs struct {
	// the team refuses every sign-in but its IdP's; false takes the others again
	Required bool `json:"required"`
}

type NetworkSsoRequiredError struct {
	Message string `json:"message"`
}

type NetworkSsoRequiredResult struct {
	// the rule after the call
	SsoRequired bool `json:"sso_required"`
	// the call changed the rule; false when it stood so already
	Changed bool                     `json:"changed,omitempty"`
	Error   *NetworkSsoRequiredError `json:"error,omitempty"`
}

// POST /network/sso-required (§7.6): sets whether the caller's team signs in
// only through its IdP (the file header). The Owner's: the route's role gate
// asks the Owner's permission, and the update's transaction checks it again. A
// one-command admin token with the all scope runs it once (`ur admin idp
// require`), its use spent in the update's transaction and a replay answering
// the first.
func SetNetworkSsoRequired(args *NetworkSsoRequiredArgs, clientSession *session.ClientSession) (*NetworkSsoRequiredResult, error) {
	return newNetworkTeams().setSsoRequired(args, clientSession)
}

func (self *networkTeams) setSsoRequired(args *NetworkSsoRequiredArgs, clientSession *session.ClientSession) (*NetworkSsoRequiredResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	// as the SCIM bearer's route: a person's own sign-in, and no client token,
	// API key or OAuth client
	if byJwt == nil || byJwt.ClientId != nil || clientSession.ApiKeyAuthenticated || clientSession.OauthClient != nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkSsoRequiredRefusedMessage)
	}
	if err := requireAdminCommandTeamScope(clientSession); err != nil {
		return nil, err
	}
	adminCommand := clientSession.AdminCommand
	if clientSession.UnsignedIdentity && adminCommand == nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkSsoRequiredRefusedMessage)
	}
	networkId := byJwt.NetworkId
	if err := self.requireTeamTier(ctx, networkId); err != nil {
		return nil, err
	}
	now := self.now().UTC().Truncate(time.Microsecond)

	refused := false
	var answer *NetworkSsoRequiredResult
	server.Tx(ctx, func(tx server.PgTx) {
		refused, answer = false, nil
		// the caller first, so a refused caller spends no admin token use
		if !teamCallerPermitsWithQuery(ctx, tx, clientSession, RolePermissionOwner) {
			refused = true
			return
		}
		if adminCommand != nil {
			stored := &NetworkSsoRequiredResult{}
			replay, err := ReplayAdminTokenUseInTx(ctx, tx, adminCommand, now, stored)
			server.Raise(err)
			if replay {
				// the first use's answer, and nothing runs
				answer = stored
				return
			}
		}
		answer = setNetworkSsoRequiredInTx(clientSession, tx, args.Required, now)
		if adminCommand != nil {
			server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, answer))
		}
	})
	if refused {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkSsoRequiredRefusedMessage)
	}
	return answer, nil
}

// Writes the rule in tx for an Owner setSsoRequired has checked.
func setNetworkSsoRequiredInTx(clientSession *session.ClientSession, tx server.PgTx, required bool, now time.Time) *NetworkSsoRequiredResult {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	team, held := false, false
	// the row's lock orders two Owners' calls, so each writes the change it made
	result, err := tx.Query(ctx, `SELECT sso_required FROM network_team WHERE network_id = $1 FOR UPDATE`, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			team = true
			server.Raise(result.Scan(&held))
		}
	})
	if !team {
		return &NetworkSsoRequiredResult{Error: &NetworkSsoRequiredError{Message: networkSsoRequiredNoTeamMessage}}
	}
	if held == required {
		return &NetworkSsoRequiredResult{SsoRequired: held}
	}
	if required {
		connected, linked := false, false
		server.Raise(tx.QueryRow(
			ctx,
			`
				SELECT
					EXISTS (SELECT 1 FROM network_idp WHERE network_id = $1),
					EXISTS (
						SELECT 1
						FROM network_idp_identity
						INNER JOIN network_idp ON network_idp.idp_id = network_idp_identity.idp_id
						WHERE network_idp.network_id = $1 AND network_idp_identity.user_id = $2
					)
			`,
			networkId,
			clientSession.ByJwt.UserId,
		).Scan(&connected, &linked))
		if !connected {
			return &NetworkSsoRequiredResult{Error: &NetworkSsoRequiredError{Message: networkSsoRequiredNoIdpMessage}}
		}
		if !linked {
			return &NetworkSsoRequiredResult{Error: &NetworkSsoRequiredError{Message: networkSsoRequiredUnlinkedMessage}}
		}
	}
	server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = $2 WHERE network_id = $1`, networkId, required))
	action, change := AdminEventActionSsoRequiredRemove, SecurityNetworkAuthoritySsoOptional
	if required {
		action, change = AdminEventActionSsoRequiredSet, SecurityNetworkAuthoritySsoRequired
	}
	AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, action, AdminEventTargetSsoRequired, nil))
	oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
		ChangeTime: now,
		Action:     change,
		Via:        securityNoticeVia(ctx),
	})
	return &NetworkSsoRequiredResult{SsoRequired: required, Changed: true}
}
