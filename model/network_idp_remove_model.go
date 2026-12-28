package model

// POST /network/idp-remove (§7.6): an Owner takes an IdP away from its team
// (RemoveNetworkIdp, network_idp_change_model.go). A verified domain leads to the
// IdP the team uses, its oldest (NetworkSsoIdpOfEmail), so while one that closed,
// or that the team left, stands in front, nobody reaches a later one.
//
//	domains      lead to the team's next oldest IdP from the commit on, or to
//	             none
//	rule         while the team signs in only through its IdP, the one it uses
//	             goes only if the next one lets in the caller and the person whose
//	             network became the team, as the rule asks when it is set
//	             (changeSsoRequiredInTx). Nobody reaches the next one before
//	             that, so in practice an Owner stops the rule first: a change of
//	             its own, with its own event and notice. The last IdP takes the
//	             rule with it, which is an event and a notice too. One no domain
//	             leads to goes freely. An Owner whom the IdP keeps out is asked
//	             none of this: a repair ends the rule by itself where it has to
//	identities   go with their IdP. Another IdP's sub is another identity, and
//	             the same issuer added again is another IdP
//	sign-ins     one under way ends refused (HoldNetworkIdpInTx)
//	sessions     stay, as they do when the rule is set, but a session the IdP
//	             signed in is none of the team's IdP's any more where the rule
//	             asks for one (session.RefuseOutsideTeamIdpInTx), until its
//	             person signs in through an IdP the team has
//	deadlines    with another IdP left a reauth_deadline stands, and a sign-in
//	             there moves it. The person whose network became the team has no
//	             other account to link from there, so its own is cleared where it
//	             is not linked yet. With none left no sign-in could ever move
//	             one, so whoever still stands keeps the access without it. One
//	             that has passed stays: the IdP may have ended that person. The
//	             Owner whose repair removes the IdP is the one exception, under
//	             the repair's own conditions
//	names        without SCIM the IdP may also have ended somebody whose deadline
//	             is still ahead, and nothing here can tell. The answer names whose
//	             access stays open, the longest away from the IdP first, a plan
//	             names them before the Owner decides, and the team's log keeps
//	             each one's member.reauth_clear, as the operator's run does
//	SCIM         the team's one bearer is the directory's of the IdP the domains
//	             lead to: it goes with that IdP and stays with any other. Who
//	             was denied stays denied, and what is queued for an admin device
//	             stays queued
//	invitations  stay, and so do memberships that wait for one: each is an
//	             Owner's or Admin's word on an email address, not the IdP's

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// Refused while the team signs in only through its IdP: fixed text that names no
// id.
const networkIdpRemoveNextMessage = "The team signs in only through its IdP, and the one that would take this one's place has not let in both you and the person whose account became this team. Stop requiring the IdP before you remove this one, and require the next one once it has."

// What a removal leaves a member's access at.
const (
	// no reauth_deadline ends it any more, so an Owner removes whoever the IdP
	// had ended
	NetworkIdpRemoveAccessOpen = "open"
	// it ends at the reauth_deadline unless the member signs in through the
	// team's next IdP, which has not let the member in yet
	NetworkIdpRemoveAccessBounded = "bounded"
	// the reauth_deadline has passed, and the member stays out
	NetworkIdpRemoveAccessOver = "over"
)

// A member whose access the IdP's removal bears on, named as GET /network/members
// names one.
type NetworkIdpRemoveMember struct {
	MemberId server.Id         `json:"member_id"`
	Email    *string           `json:"email,omitempty"`
	Role     NetworkMemberRole `json:"role"`
	// NetworkIdpRemoveAccessOpen, Bounded or Over
	Access string `json:"access"`
	// the deadline before the removal, a set time after the member's newest
	// sign-in through an IdP
	ReauthDeadline time.Time `json:"reauth_deadline"`
}

// What POST /network/idp-remove answers beside the team's IdPs, a plan's
// included. Of an IdP the team does not use it says nothing.
type NetworkIdpRemoveAnswer struct {
	// the team's SCIM bearer goes with the IdP
	ScimRemoved bool `json:"scim_removed,omitempty"`
	// members whose access no longer ends at a reauth_deadline
	FreedMemberCount int `json:"freed_member_count,omitempty"`
	// members whose access ends at theirs unless they sign in through the
	// team's next IdP, which has let none of them in yet
	UnlinkedMemberCount int `json:"unlinked_member_count,omitempty"`
	// members past theirs, who stay out
	LapsedMemberCount int `json:"lapsed_member_count,omitempty"`
	// the members the counts count, the freed first, then the unlinked and the
	// lapsed, each the earliest deadline first
	Members []*NetworkIdpRemoveMember `json:"members,omitempty"`
	// the counts hold more than Members names
	MoreMembers bool `json:"more_members,omitempty"`
}

// Removes args' IdP in tx, or says for a plan what that would do (the file
// header). ssoRequired is the team's rule, held as lockTeamInTx left it.
func (self *networkIdpChange) removeInTx(tx server.PgTx, args *NetworkIdpRemoveArgs, ssoRequired bool, answer *NetworkIdpRemoveAnswer) (refusal string) {
	ctx, networkId, idpId := self.ctx, self.networkId, args.IdpId
	// the IdPs before the members, the order a sign-in through one holds them in
	// (ResolveNetworkSsoLoginInTx). Every later read sees what the locks waited for
	idpIds := lockNetworkIdpsInTx(ctx, tx, networkId)
	lockNetworkMembersOfIdpInTx(ctx, tx, networkId)
	if !slices.Contains(idpIds, idpId) {
		return networkIdpGoneMessage
	}
	used, last := idpIds[0] == idpId, len(idpIds) == 1
	if ssoRequired && used && !last && !self.repair && !networkIdpLetsInWithQuery(ctx, tx, networkId, idpIds[1], self.userId) {
		return networkIdpRemoveNextMessage
	}

	settled := &networkIdpRemoveSettled{}
	if used {
		var nextId *server.Id
		if !last {
			nextId = &idpIds[1]
		}
		var repairUserId *server.Id
		if self.repair {
			repairUserId = &self.userId
		}
		settled = settleNetworkIdpDeadlinesWithQuery(ctx, tx, networkId, nextId, repairUserId, self.now)
		settled.answer(answer, max(self.memberReadLimit, 1))
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM network_team WHERE network_id = $1 AND scim_token_sha256 IS NOT NULL)`,
			networkId,
		).Scan(&answer.ScimRemoved))
	}
	if args.Plan {
		return ""
	}

	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_idp_identity WHERE idp_id = $1`, idpId))
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_idp WHERE network_id = $1 AND idp_id = $2`, networkId, idpId))
	removeNetworkDirectoryGroupsOfIdpInTx(ctx, tx, networkId, idpId)
	self.record(tx, AdminEventActionIdpRemove, &idpId, SecurityNetworkAuthorityIdpRemoved)
	if used && ssoRequired {
		// Changes nothing but the rows' version: a removal or role change of an
		// Owner that counted who is linked before tx fails and counts again, by
		// the next IdP (LastNetworkOwnerInTx, GetLastOwnerTeam). It writes pending
		// to itself, never role, which only a landed config log entry writes (§7.5,
		// mirrorConfigMemberAccessesInTx).
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				WITH live_owner AS (
					SELECT member_id FROM network_member
					WHERE network_id = $1 AND role = $2 AND NOT pending
				)
				UPDATE network_member SET pending = network_member.pending
				FROM live_owner
				WHERE network_member.member_id = live_owner.member_id
			`,
			networkId,
			string(NetworkMemberRoleOwner),
		))
	}
	if answer.ScimRemoved {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET scim_token_sha256 = NULL WHERE network_id = $1`, networkId))
		AddAdminEventInTx(ctx, tx, self.event(AdminEventActionScimTokenRemove, AdminEventTargetScimToken, nil))
	}
	openMemberIds := settled.openMemberIds()
	clearNetworkMembersReauthInTx(ctx, tx, slices.Concat(openMemberIds, settled.pendingMemberIds))
	// a pending member's cleared deadline ended no access, and is no event
	AddAdminEventOfTargetsInTx(ctx, tx, self.event(AdminEventActionMemberReauthClear, AdminEventTargetMember, nil), openMemberIds)
	if last && ssoRequired {
		// a team with no IdP can require none
		self.setSsoRequiredInTx(tx, false)
	}
	return ""
}

// Whom the removal of the IdP the team's domains lead to leaves in and out, each
// list the earliest deadline first.
type networkIdpRemoveSettled struct {
	open    []*NetworkIdpRemoveMember
	bounded []*NetworkIdpRemoveMember
	over    []*NetworkIdpRemoveMember
	// memberships that wait for an admission, whose deadlines go too
	pendingMemberIds []server.Id
}

// The members no deadline ends any more.
func (self *networkIdpRemoveSettled) openMemberIds() []server.Id {
	memberIds := []server.Id{}
	for _, member := range self.open {
		memberIds = append(memberIds, member.MemberId)
	}
	return memberIds
}

// Counts them all in result, and names the first memberReadLimit.
func (self *networkIdpRemoveSettled) answer(result *NetworkIdpRemoveAnswer, memberReadLimit int) {
	result.FreedMemberCount, result.UnlinkedMemberCount, result.LapsedMemberCount = len(self.open), len(self.bounded), len(self.over)
	members := slices.Concat(self.open, self.bounded, self.over)
	result.Members, result.MoreMembers = members[:min(len(members), memberReadLimit)], memberReadLimit < len(members)
}

// Reads who keeps, has to renew or has lost the access a reauth_deadline bounds,
// once the IdP the team's domains lead to is gone: nextId is the one they lead to
// then, nil for none, and repairUserId the Owner whose repair removes it, nil for
// a full sign-in, whose own deadline is ahead.
func settleNetworkIdpDeadlinesWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, nextId *server.Id, repairUserId *server.Id, now time.Time) *networkIdpRemoveSettled {
	settled := &networkIdpRemoveSettled{}
	rows, err := query.Query(
		ctx,
		`
			SELECT
				member_id, email, role, reauth_deadline,
				member_id = user_id, pending, $2 < reauth_deadline, COALESCE(user_id = $4, false),
				EXISTS (
					SELECT 1 FROM network_idp_identity
					WHERE network_idp_identity.idp_id = $3 AND network_idp_identity.user_id = network_member.user_id
				)
			FROM network_member
			WHERE network_id = $1 AND reauth_deadline IS NOT NULL
			ORDER BY reauth_deadline, member_id
		`,
		networkId,
		now,
		nextId,
		repairUserId,
	)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			member := &NetworkIdpRemoveMember{}
			var founder, pending, standing, repairs, linked bool
			server.Raise(rows.Scan(&member.MemberId, &member.Email, &member.Role, &member.ReauthDeadline, &founder, &pending, &standing, &repairs, &linked))
			switch {
			case pending:
				if nextId == nil {
					// it reaches nothing before an admin's device admits it, and
					// no deadline of a gone IdP cuts that admission short
					settled.pendingMemberIds = append(settled.pendingMemberIds, member.MemberId)
				}
			case repairs && !linked:
				member.Access = NetworkIdpRemoveAccessOpen
				settled.open = append(settled.open, member)
			case !standing:
				member.Access = NetworkIdpRemoveAccessOver
				settled.over = append(settled.over, member)
			case nextId == nil || founder && !linked:
				member.Access = NetworkIdpRemoveAccessOpen
				settled.open = append(settled.open, member)
			case !linked:
				member.Access = NetworkIdpRemoveAccessBounded
				settled.bounded = append(settled.bounded, member)
			}
		}
	})
	return settled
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
