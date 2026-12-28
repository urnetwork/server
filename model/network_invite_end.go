package model

// When an invite ends before its time (§7.5): with the right it was made by, and with the person it was made for.
//
//	removal   ending a membership ends, in its own transaction, every invite
//	          that member made, the one they accepted, and the open ones to an
//	          address of theirs, whoever made those: the one they joined with and
//	          every one they can sign in with
//	role      a member whose role or rights changed loses the invites they made
//	          and may no longer make (NetworkMemberAccess.InvitesAs)
//	accept    accepting one ends the team's other open invites to an address of
//	          the same person, but for one that alone still says by which id the
//	          team's IdP knows a person whose membership has another
//
// Deleting them is the tidy half. The guard is accept's own question, whether
// the inviter may invite people at that moment (offeredNetworkInvite): a
// transaction here reads as of its start, so one that waited for an invite being
// made doesn't see it and leaves its row; and a removal or a role that a device
// signed reaches these tables a moment after the log, or minutes after it where
// the task that carries it over is late. So accept asks the log first, and then
// the inviter's membership under a lock that a removal and a change of role wait
// for. An acceptance is then wholly before the removal, a member the team sees
// and an admin's device has yet to let in, or it is refused.
//
// The device that made an invite alone holds the secret that lets the invited
// person's first device in, so an invite whose maker is gone could finish
// nothing: ending it takes nothing from anybody.

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Whether an email of an open invite, its first argument's column, is an
// address of the user its second names: a verified sign-in email or an IdP
// identity's.
func networkInviteEmailOfUserSql(emailSql string, userIdSql string) string {
	return `(
		EXISTS (
			SELECT 1
			FROM network_user_auth_password
			WHERE
				network_user_auth_password.user_id = ` + userIdSql + ` AND
				network_user_auth_password.auth_type = '` + string(UserAuthTypeEmail) + `' AND
				network_user_auth_password.verified AND
				lower(network_user_auth_password.user_auth) = ` + emailSql + `
		) OR
		EXISTS (
			SELECT 1
			FROM network_user_auth_sso
			WHERE
				network_user_auth_sso.user_id = ` + userIdSql + ` AND
				lower(network_user_auth_sso.user_auth) = ` + emailSql + `
		)
	)`
}

// Ends the invites of the members a removal ends ($1 their networks, $2 their
// member ids), before their memberships' rows go: those name the addresses.
func endRemovedMembersNetworkInvitesSql() string {
	return `
		DELETE FROM network_invite
		USING unnest($1::uuid[], $2::uuid[]) AS subject (network_id, member_id)
		WHERE
			network_invite.network_id = subject.network_id AND
			(
				network_invite.accept_member_id = subject.member_id OR
				network_invite.inviter_member_id = subject.member_id OR
				network_invite.accept_user_id IS NULL AND EXISTS (
					SELECT 1
					FROM network_member
					WHERE
						network_member.network_id = subject.network_id AND
						network_member.member_id = subject.member_id AND
						(
							lower(network_member.email) = network_invite.email OR
							` + networkInviteEmailOfUserSql("network_invite.email", "network_member.user_id") + `
						)
				)
			)
	`
}

// Ends the invites a member made to a role that their access invites nobody as
// any more.
func endInviterNetworkInvitesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, access NetworkMemberAccess) error {
	_, err := tx.Exec(
		ctx,
		`DELETE FROM network_invite WHERE network_id = $1 AND inviter_member_id = $2 AND NOT (role = ANY($3))`,
		networkId,
		memberId,
		access.invitedRoles(),
	)
	return err
}

// Ends the team's open invites to email and to the user's other addresses, once
// the user has joined it by one, which is spent by now and stays. An invite that
// keeps the id the team's IdP knows the person by stays too: a join under that
// id has taken it off every invite by now (takeNetworkScimUserIdInTx), so here
// the membership has another, which a first sign-in through the IdP made, and
// the IdP's active=false finds the person by the invite alone once the queue has
// forgotten them (§7.6). It lets nobody in: its person is a member, and their
// removal ends it.
func endJoinedUserNetworkInvitesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, email string) {
	keepsNoIdpId := "true"
	if server.SidecarInviteScimUserLinked() {
		keepsNoIdpId = "scim_user_id IS NULL"
	}
	server.RaisePgResult(tx.Exec(ctx, `
		DELETE FROM network_invite
		WHERE
			network_id = $1 AND
			accept_user_id IS NULL AND
			`+keepsNoIdpId+` AND
			(email = $3 OR `+networkInviteEmailOfUserSql("network_invite.email", "$2::uuid")+`)
	`, networkId, userId, email))
}

// What accept knows of an invite before its transaction: who made it, the role
// it names, and whether the log let them invite a person as that then.
type offeredNetworkInvite struct {
	networkId server.Id
	role      NetworkMemberRole
	// nil for an invite that names no maker, which nobody can accept
	inviterMemberId *server.Id
	logPermits      bool
}

// Reads the maker of the open, unexpired invite whose secret the caller holds,
// and the log's word on them; nil for any other invite, which accept answers
// from its row. The log is read with no Postgres connection held, and only for a
// caller who holds the bearer.
func (self *networkInvites) offered(ctx context.Context, inviteId server.Id, secretSha256 []byte, now time.Time) (*offeredNetworkInvite, error) {
	var offered *offeredNetworkInvite
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id, inviter_member_id, role, token_sha256
				FROM network_invite
				WHERE invite_id = $1 AND accept_user_id IS NULL AND $2 < expire_time
			`,
			inviteId,
			now,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				read := &offeredNetworkInvite{}
				var tokenSha256 []byte
				server.Raise(result.Scan(&read.networkId, &read.inviterMemberId, &read.role, &tokenSha256))
				if subtle.ConstantTimeCompare(tokenSha256, secretSha256) == 1 {
					offered = read
				}
			}
		})
	})
	if offered == nil || offered.inviterMemberId == nil {
		return offered, nil
	}
	state, err := self.tipState(ctx, offered.networkId)
	if err != nil {
		glog.Infof("[invite]%s: the log's tip did not read for an invite's maker: %s\n", offered.networkId, err)
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, "The authorization log is unavailable.")
	}
	offered.logPermits = networkInviterOfLog(state, *offered.inviterMemberId, offered.role)
	return offered, nil
}

// Whether the network's verified log lets the member invite a person as
// invitedRole. A network whose log has not begun has signed no role: its
// membership alone says.
func networkInviterOfLog(state *sidecar.ConfigState, memberId server.Id, invitedRole NetworkMemberRole) bool {
	if state == nil {
		return true
	}
	member := state.Member(sidecar.Id(memberId))
	if member == nil {
		return false
	}
	role, ok := NetworkMemberRoleOfBridge(member.GetRole())
	access := NetworkMemberAccess{Role: role, Rights: state.GivenRights(sidecar.Id(memberId))}
	return ok && access.InvitesAs(invitedRole)
}

// Why the invite cannot be accepted for its maker's sake, "" where it can. The
// maker's membership is locked to the end of tx before the invite's row, the
// order a removal takes them.
func (self *offeredNetworkInvite) refusalInTx(ctx context.Context, tx server.PgTx, now time.Time) string {
	if self == nil || self.inviterMemberId == nil || !self.logPermits {
		return networkInviteInvalidMessage
	}
	access, signInDue := networkInviterStandingInTx(ctx, tx, self.networkId, *self.inviterMemberId, nil, now)
	switch {
	case !access.InvitesAs(self.role):
		return networkInviteInvalidMessage
	case signInDue:
		return networkInviteInviterSignInMessage
	}
	return ""
}

// What the member, userId's where it is given, may do, nothing for no such
// membership, and whether they have to sign in through the team's IdP again
// before they invite anybody. The membership is held to the end of tx, so a
// removal or a change of its role or rights waits for what tx does or comes
// first.
func networkInviterStandingInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, userId *server.Id, now time.Time) (access NetworkMemberAccess, signInDue bool) {
	result, err := tx.Query(ctx, `
		SELECT role, rights, reauth_deadline
		FROM network_member
		WHERE network_id = $1 AND member_id = $2 AND ($3::uuid IS NULL OR user_id = $3::uuid) AND NOT pending
		FOR SHARE
	`, networkId, memberId, userId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var reauthDeadline *time.Time
			server.Raise(result.Scan(&access.Role, &access.Rights, &reauthDeadline))
			signInDue = reauthDeadline != nil && !now.Before(*reauthDeadline)
		}
	})
	return
}
