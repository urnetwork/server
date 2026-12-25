package model

// POST /network/idp-remove (§7.6): an Owner takes an IdP away from its team. A
// verified domain leads to the team's oldest IdP (NetworkSsoIdpOfEmail), so while
// one that closed, or that the team left, stands in front, nobody reaches a later
// one.
//
//	domains      lead to the team's next oldest IdP from the commit on, or to
//	             none
//	rule         while the team signs in only through its IdP, the one its
//	             domains lead to goes only if the next one lets in the caller and
//	             the person whose network became the team, as the rule asks when
//	             it is set (setNetworkSsoRequiredInTx). Nobody reaches the next
//	             one before that, so in practice an Owner stops the rule first:
//	             a change of its own, with its own event and notice, and never a
//	             side of this one. The only IdP does not go while the rule
//	             stands. One no domain leads to goes freely
//	identities   go with their IdP. Another IdP's sub is another identity, and
//	             the same issuer added again is another IdP
//	sign-ins     one under way ends refused (holdNetworkIdpInTx)
//	sessions     stay, as they do when the rule is set, but a session the IdP
//	             signed in is none of the team's IdP's any more where the rule
//	             asks for one (session.RefuseOutsideTeamIdpInTx), until its
//	             person signs in through an IdP the team has
//	deadlines    with another IdP left a reauth_deadline stands, and a sign-in
//	             there moves it. The person whose network became the team has no
//	             other account to link from there, so its own is cleared where it
//	             is not linked yet. With none left no sign-in could ever move
//	             one, so whoever still stands keeps the access without it. One
//	             that has passed stays: the IdP may have ended that person
//	SCIM         the team's one bearer is the directory's of the IdP the domains
//	             lead to: it goes with that IdP and stays with any other. Who
//	             was denied stays denied, and what is queued for an admin device
//	             stays queued
//	invitations  stay, and so do memberships that wait for one: each is an
//	             Owner's or Admin's word on an email address, not the IdP's
//
// The Owner's alone, by a fresh sign-in of its own or a one-command admin token
// (`ur admin idp remove`), and on every tier, as the rule's stop: a team that fell
// off its plan gets out of a dead IdP too. A removal writes idp.remove, with what
// it ended beside it, and owes Owners and Admins the network authority notice.

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// An Owner took an IdP away. The target is the IdP.
const AdminEventActionIdpRemove = "idp.remove"

// The refusals of the IdP's removal, fixed text that names no id.
const (
	networkIdpRemoveRefusedMessage  = "Only the team's Owners may remove its IdPs."
	networkIdpRemoveUnknownMessage  = "The team has no such IdP."
	networkIdpRemoveRequiredMessage = "The team signs in only through this IdP. Stop requiring it before you remove it."
	networkIdpRemoveNextMessage     = "The team signs in only through its IdP, and the one that would take this one's place has not let in both you and the person whose account became this team. Stop requiring the IdP before you remove this one, and require the next one once it has."
)

func init() {
	// `ur admin idp remove`: a one-command admin token reaches the route, its
	// use spent in the removal's transaction
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/idp-remove")
}

// POST /network/idp-remove's body.
type RemoveNetworkIdpArgs struct {
	// the IdP to remove; without it nothing changes, and the answer lists the
	// team's
	IdpId *server.Id `json:"idp_id,omitempty"`
}

type RemoveNetworkIdpError struct {
	Message string `json:"message"`
}

type RemoveNetworkIdpResult struct {
	Removed bool `json:"removed"`
	// the team's IdPs after the call, oldest first: its domains lead to the
	// first
	Providers []*NetworkTeamIdpProvider `json:"providers"`
	// IdPs follow the last one listed
	More bool `json:"more,omitempty"`
	// the team signs in only through its IdP
	SsoRequired bool `json:"sso_required"`
	// the team's SCIM bearer went with the IdP
	ScimRemoved bool `json:"scim_removed,omitempty"`
	// members whose access no longer ends at a reauth_deadline
	FreedMemberCount int `json:"freed_member_count,omitempty"`
	// members whose access ends at theirs unless they sign in through the
	// team's next IdP, which has let none of them in yet
	UnlinkedMemberCount int `json:"unlinked_member_count,omitempty"`
	// members past theirs, who stay out
	LapsedMemberCount int                    `json:"lapsed_member_count,omitempty"`
	Error             *RemoveNetworkIdpError `json:"error,omitempty"`
}

// POST /network/idp-remove (the file header). The route's role gate asks the
// Owner's permission, and the removal's transaction checks it again. A
// one-command admin token with the all scope runs it once, a replay answering
// the first.
func RemoveNetworkIdp(args *RemoveNetworkIdpArgs, clientSession *session.ClientSession) (*RemoveNetworkIdpResult, error) {
	return newNetworkTeams().removeIdp(args, clientSession)
}

func (self *networkTeams) removeIdp(args *RemoveNetworkIdpArgs, clientSession *session.ClientSession) (*RemoveNetworkIdpResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if err := requireTeamOwnerCredential(clientSession, networkIdpRemoveRefusedMessage); err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	adminCommand := clientSession.AdminCommand
	now := self.now().UTC().Truncate(time.Microsecond)

	refused := false
	var answer *RemoveNetworkIdpResult
	server.Tx(ctx, func(tx server.PgTx) {
		refused, answer = false, nil
		// The IdPs before the team and its members, the order a sign-in through
		// one holds them in (ResolveNetworkSsoLoginInTx). Every later read sees
		// what the locks waited for.
		idpIds := lockNetworkIdpsInTx(ctx, tx, networkId)
		ssoRequired := lockNetworkSsoRuleInTx(ctx, tx, networkId)
		lockNetworkMembersOfIdpInTx(ctx, tx, networkId)
		// the caller before the token, so a refused caller spends no use
		if !teamCallerPermitsWithQuery(ctx, tx, clientSession, RolePermissionOwner) {
			refused = true
			return
		}
		if adminCommand != nil {
			stored := &RemoveNetworkIdpResult{}
			replay, err := ReplayAdminTokenUseInTx(ctx, tx, adminCommand, now, stored)
			server.Raise(err)
			if replay {
				// the first use's answer, and nothing runs
				answer = stored
				return
			}
		}
		answer = &RemoveNetworkIdpResult{}
		if args.IdpId != nil {
			answer = removeNetworkIdpInTx(clientSession, tx, idpIds, *args.IdpId, ssoRequired, now)
		}
		answer.SsoRequired = ssoRequired
		answer.Providers, answer.More = networkIdpProvidersWithQuery(ctx, tx, networkId, DefaultNetworkTeamSettingsReadSettings().IdpReadLimit)
		if adminCommand != nil {
			server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, answer))
		}
	}, server.TxReadCommitted)
	if refused {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkIdpRemoveRefusedMessage)
	}
	return answer, nil
}

// Removes the IdP in tx for an Owner removeIdp has checked. idpIds are the
// team's, oldest first, and ssoRequired its rule, both held, as are the members'
// rows this writes.
func removeNetworkIdpInTx(
	clientSession *session.ClientSession,
	tx server.PgTx,
	idpIds []server.Id,
	idpId server.Id,
	ssoRequired bool,
	now time.Time,
) *RemoveNetworkIdpResult {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	refuse := func(message string) *RemoveNetworkIdpResult {
		return &RemoveNetworkIdpResult{Error: &RemoveNetworkIdpError{Message: message}}
	}
	if !slices.Contains(idpIds, idpId) {
		return refuse(networkIdpRemoveUnknownMessage)
	}
	routed, last := idpIds[0] == idpId, len(idpIds) == 1
	if ssoRequired && routed {
		if last {
			return refuse(networkIdpRemoveRequiredMessage)
		}
		if !networkIdpLetsInWithQuery(ctx, tx, networkId, idpIds[1], clientSession.ByJwt.UserId) {
			return refuse(networkIdpRemoveNextMessage)
		}
	}

	result := &RemoveNetworkIdpResult{Removed: true}
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_idp_identity WHERE idp_id = $1`, idpId))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_idp WHERE idp_id = $1`, idpId))
	AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionIdpRemove, AdminEventTargetIdp, &idpId))
	if routed {
		if ssoRequired {
			// Changes nothing but the rows' version: a removal or role change of
			// an Owner that counted who is linked before tx fails and counts
			// again, by the next IdP (LastNetworkOwnerInTx, GetLastOwnerTeam).
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_member SET role = role WHERE network_id = $1 AND role = $2 AND NOT pending`,
				networkId,
				string(NetworkMemberRoleOwner),
			))
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_team SET scim_token_sha256 = NULL WHERE network_id = $1 AND scim_token_sha256 IS NOT NULL`,
			networkId,
		))
		if result.ScimRemoved = tag.RowsAffected() == 1; result.ScimRemoved {
			AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionScimTokenRemove, AdminEventTargetScimToken, nil))
		}
		settleNetworkIdpDeadlinesInTx(ctx, tx, networkId, last, now, result)
		if 0 < result.FreedMemberCount {
			AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionMemberReauthClear, AdminEventTargetIdp, &idpId))
		}
	}
	oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
		ChangeTime: now,
		Action:     SecurityNetworkAuthorityIdpRemoved,
		Via:        securityNoticeVia(ctx),
	})
	return result
}

// Clears the reauth_deadlines that nothing could move once the IdP the team's
// domains led to is deleted, and counts in result whose access is open, bounded
// or over. last says the team has no IdP left.
func settleNetworkIdpDeadlinesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, last bool, now time.Time, result *RemoveNetworkIdpResult) {
	clearedMemberIds := []server.Id{}
	rows, err := tx.Query(
		ctx,
		`
			SELECT member_id, member_id = user_id, pending, $2 < reauth_deadline, `+networkMemberSsoLinkedSql+`
			FROM network_member
			WHERE network_id = $1 AND reauth_deadline IS NOT NULL
			ORDER BY member_id
		`,
		networkId,
		now,
	)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var memberId server.Id
			var founder, pending, standing, linked bool
			server.Raise(rows.Scan(&memberId, &founder, &pending, &standing, &linked))
			switch {
			case pending:
				if last {
					// it reaches nothing before an admin's device admits it, and
					// no deadline of a gone IdP cuts that admission short
					clearedMemberIds = append(clearedMemberIds, memberId)
				}
			case !standing:
				result.LapsedMemberCount += 1
			case last || founder && !linked:
				clearedMemberIds = append(clearedMemberIds, memberId)
				result.FreedMemberCount += 1
			case !linked:
				result.UnlinkedMemberCount += 1
			}
		}
	})
	clearNetworkMembersReauthInTx(ctx, tx, clearedMemberIds)
}

// The team's IdPs, oldest first, held to tx's end: a sign-in through one of them
// that is under way ends first, or finds it gone.
func lockNetworkIdpsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) []server.Id {
	idpIds := []server.Id{}
	rows, err := tx.Query(ctx, `SELECT idp_id FROM network_idp WHERE network_id = $1 ORDER BY idp_id FOR UPDATE`, networkId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var idpId server.Id
			server.Raise(rows.Scan(&idpId))
			idpIds = append(idpIds, idpId)
		}
	})
	return idpIds
}

// Holds the rows of the team's Owners and of everyone with a reauth_deadline, in
// member_id order as every path that locks a team's Owners.
func lockNetworkMembersOfIdpInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			SELECT 1 FROM network_member
			WHERE network_id = $1 AND (role = $2 OR reauth_deadline IS NOT NULL)
			ORDER BY member_id
			FOR UPDATE
		`,
		networkId,
		string(NetworkMemberRoleOwner),
	))
}

// Whether the IdP has let in the user and, where it is a member still, the person
// whose network became the team.
func networkIdpLetsInWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, idpId server.Id, userId server.Id) (letsIn bool) {
	result, err := query.Query(
		ctx,
		`
			SELECT NOT EXISTS (
				SELECT 1 FROM network_member
				WHERE
					network_id = $1 AND
					(user_id = $2 OR member_id = user_id AND NOT pending) AND
					NOT EXISTS (
						SELECT 1 FROM network_idp_identity
						WHERE network_idp_identity.idp_id = $3 AND network_idp_identity.user_id = network_member.user_id
					)
			)
		`,
		networkId,
		userId,
		idpId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&letsIn))
		}
	})
	return
}
