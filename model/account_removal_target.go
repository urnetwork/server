// Deletion binds the sign-in and the account it may remove before touching a
// provider, then checks the same binding again in the deletion's transaction.
// A Team sign-in has two distinct actions (QD-2014). The person's account may
// have no network of its own. Only the separate confirmed action removes a Team.
package model

import (
	"context"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The active Team and membership shown to the Owner at confirmation. None of
// these values selects a network other than the one the sign-in names.
type DeleteNetworkTeamArgs struct {
	NetworkId   server.Id `json:"network_id"`
	NetworkName string    `json:"network_name"`
	MemberId    server.Id `json:"member_id"`
}

// The authority and the one billing target determined by the preflight. The
// zero network is the account of a person with only Team memberships.
type AccountRemoval struct {
	credential  session.ByJwt
	team        bool
	networkId   server.Id
	networkName string
}

// The signed-in person's account, irrespective of which network they used.
func PrepareAccountRemoval(clientSession *session.ClientSession) *AccountRemoval {
	return prepareRemoval(clientSession, nil)
}

// An Owner's explicit Team deletion, never an account deletion.
func PrepareTeamRemoval(clientSession *session.ClientSession, args *DeleteNetworkTeamArgs) *AccountRemoval {
	if args == nil || args.NetworkName == "" || args.MemberId == (server.Id{}) || args.NetworkId == (server.Id{}) {
		return nil
	}
	return prepareRemoval(clientSession, args)
}

// Exclude device and delegated credentials even for direct controller callers.
// A retry starts with a fresh copy since the state check can adopt a personal
// credential as the first Owner's membership on an in-place conversion.
func prepareRemoval(clientSession *session.ClientSession, confirmation *DeleteNetworkTeamArgs) (removal *AccountRemoval) {
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId != nil || byJwt.ApiKeyId != nil || byJwt.StrictExp || byJwt.LagGuest ||
		clientSession.ApiKeyAuthenticated || clientSession.ApiKeyId != nil || clientSession.UnsignedIdentity || clientSession.AdminCommand != nil || clientSession.OauthClient != nil {
		return nil
	}
	ctx := clientSession.Ctx
	server.Tx(ctx, func(tx server.PgTx) {
		removal = nil
		candidate := &AccountRemoval{credential: *byJwt, team: confirmation != nil}
		if byJwt.MemberId != nil {
			memberId := *byJwt.MemberId
			candidate.credential.MemberId = &memberId
		}
		if !candidate.resolveInTx(ctx, tx) {
			return
		}
		if confirmation != nil && (candidate.networkId != confirmation.NetworkId ||
			candidate.networkName != confirmation.NetworkName || *candidate.credential.MemberId != confirmation.MemberId) {
			return
		}
		removal = candidate
	}, server.TxReadCommitted)
	return
}

// Lock the person against a join, credential change or fallback network, and
// the active membership against removal or demotion. No provider call runs
// while these locks are held. The deletion also holds the target network lock.
func (self *AccountRemoval) resolveInTx(ctx context.Context, tx server.PgTx) bool {
	credential := &self.credential
	if !lockAccountUserInTx(ctx, tx, credential.UserId) ||
		session.ValidateByJwtStateInTx(ctx, tx, credential, false) != nil {
		return false
	}
	if credential.MemberId != nil {
		if !server.SidecarMg6Linked() {
			return false
		}
		var name string
		var access NetworkMemberAccess
		found := false
		result, err := tx.Query(ctx, `
			SELECT n.network_name, m.role, m.rights
			FROM network_member m
			JOIN network_team t ON t.network_id = m.network_id
			JOIN network n ON n.network_id = t.network_id
			JOIN network_user owner ON owner.user_id = n.admin_user_id
			WHERE m.network_id = $1 AND m.member_id = $2 AND m.user_id = $3
				AND NOT m.pending AND owner.auth_type = $4
				AND (m.reauth_deadline IS NULL OR $5 < m.reauth_deadline)
			FOR UPDATE OF m
		`, credential.NetworkId, *credential.MemberId, credential.UserId, AuthTypeTeamOwnerOfRecord, server.NowUtc())
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&name, &access.Role, &access.Rights))
				found = true
			}
		})
		if !found || !access.Permits(RolePermissionAccount) {
			return false
		}
		if self.team {
			self.networkId, self.networkName = credential.NetworkId, name
			return access.Permits(RolePermissionOwner)
		}
	} else if self.team {
		return false
	}

	// No membership is a personal billing target. Refuse ambiguity instead
	// of leaving a second network pointing at a removed user.
	unique := true
	result, err := tx.Query(ctx, `
		SELECT network_id, network_name FROM network
		WHERE admin_user_id = $1
		ORDER BY network_id LIMIT 2 FOR UPDATE
	`, credential.UserId)
	self.networkId, self.networkName = server.Id{}, ""
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&self.networkId, &self.networkName))
			unique = !result.Next()
		}
	})
	if !unique || (credential.MemberId == nil && self.networkId != credential.NetworkId) {
		return false
	}
	return self.networkId == (server.Id{}) || GetNetworkTeamInTx(ctx, tx, self.networkId) == nil
}

// The user row also serializes a first Owner's personal network fallback.
func lockAccountUserInTx(ctx context.Context, tx server.PgTx, userId server.Id) (found bool) {
	result, err := tx.Query(ctx, `SELECT 1 FROM network_user WHERE user_id = $1 AND auth_type IS DISTINCT FROM $2 FOR UPDATE`, userId, AuthTypeTeamOwnerOfRecord)
	server.WithPgResult(result, err, func() { found = result.Next() })
	return
}

// A change of sign-in kind, membership or target after the store steps
// requires a fresh request. Renaming the confirmed Team invalidates its name.
func (self *AccountRemoval) stillAuthorizedInTx(ctx context.Context, tx server.PgTx) bool {
	current := *self
	return current.resolveInTx(ctx, tx) &&
		(current.credential.MemberId == nil) == (self.credential.MemberId == nil) &&
		current.networkId == self.networkId && (!self.team || current.networkName == self.networkName)
}

// Whether the active sign-in itself owns the personal subscription. The
// deletion warning cannot read a Team's subscription on the account's behalf.
func (self *AccountRemoval) PersonalSignIn() bool {
	return self != nil && !self.team && self.credential.MemberId == nil && self.networkId == self.credential.NetworkId
}

// The provider steps need only their network and actor. A person's Team
// credential never becomes a sign-in to their personal network.
func (self *AccountRemoval) StoreSession(clientSession *session.ClientSession) *session.ClientSession {
	if self.networkId == (server.Id{}) {
		return nil
	}
	if self.networkId == self.credential.NetworkId {
		credential := self.credential
		return clientSession.WithByJwt(&credential)
	}
	return clientSession.WithByJwt(&session.ByJwt{
		NetworkId:   self.networkId,
		NetworkName: self.networkName,
		UserId:      self.credential.UserId,
	})
}

// A Team deletion preserves every person's membership in every other Team.
func (self *AccountRemoval) LastOwnerTeam(ctx context.Context) *LastOwnerTeam {
	if self.team {
		return nil
	}
	return GetLastOwnerTeam(ctx, self.credential.UserId, self.networkId)
}

// A live Owner's or Admin's place of the account in a Team.
type AccountRemovalMembership struct {
	Member      *NetworkMember
	NetworkName string
}

// The Teams whose changes of the admins the person signs, in network_id order:
// all of them for a personal sign-in, and for a Team's that Team alone.
func (self *AccountRemoval) SigningMemberships(ctx context.Context) (memberships []*AccountRemovalMembership) {
	if self.team || !server.SidecarMg6Linked() {
		return nil
	}
	var networkId *server.Id
	if self.credential.MemberId != nil {
		networkId = &self.credential.NetworkId
	}
	server.Db(ctx, func(conn server.PgConn) {
		memberships = memberships[:0]
		result, err := conn.Query(ctx, `
			SELECT `+networkMemberColumns+`
			FROM network_member
			WHERE user_id = $1 AND role = ANY($2::varchar[]) AND NOT pending AND ($3::uuid IS NULL OR network_id = $3)
				AND EXISTS (SELECT 1 FROM network_team WHERE network_team.network_id = network_member.network_id)
			ORDER BY network_id
		`, self.credential.UserId, []string{string(NetworkMemberRoleOwner), string(NetworkMemberRoleAdmin)}, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				memberships = append(memberships, &AccountRemovalMembership{Member: scanNetworkMember(result)})
			}
		})
		for _, membership := range memberships {
			result, err := conn.Query(ctx, `SELECT network_name FROM network WHERE network_id = $1`, membership.Member.NetworkId)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&membership.NetworkName))
				}
			})
		}
	})
	return
}

// A read from a store can outlast an Owner's authority or the network's
// conversion. Recheck before a cancellation or balance closure. Never
// hold a database transaction across an external request.
func (self *AccountRemoval) StoreRefusal(ctx context.Context) (refusal *RemoveNetworkResult) {
	server.Tx(ctx, func(tx server.PgTx) {
		refusal = nil
		if !self.stillAuthorizedInTx(ctx, tx) {
			refusal = &RemoveNetworkResult{Outcome: RemoveNetworkNotFound}
			return
		}
		if !self.team {
			if last := lockLastOwnerTeamInTx(ctx, tx, []server.Id{self.credential.UserId}, self.networkId); last != nil {
				refusal = &RemoveNetworkResult{Outcome: RemoveNetworkLastTeamOwner, LastOwnerTeam: last}
			}
		}
	}, server.TxReadCommitted)
	return
}

// Apply the checked removal to exactly the target the store steps covered.
func (self *AccountRemoval) Remove(ctx context.Context, snapshot *RemoveNetworkStoreSnapshot, schedule ScheduleNetworkRemovalsInTx) *RemoveNetworkResult {
	if self.networkId == (server.Id{}) {
		return self.removeUserOnly(ctx, schedule)
	}
	if self.team {
		return removeNetworkWithAuthority(ctx, self.networkId, nil, snapshot, schedule, self)
	}
	return removeNetworkWithAuthority(ctx, self.networkId, &self.credential.UserId, snapshot, schedule, self)
}

// A person without a personal network has no network to close, bill, mark
// deleted or replace. A fallback created in the meantime invalidates this
// attempt, so a new request runs that network's store steps.
func (self *AccountRemoval) removeUserOnly(ctx context.Context, schedule ScheduleNetworkRemovalsInTx) (removal *RemoveNetworkResult) {
	server.Tx(ctx, func(tx server.PgTx) {
		removal = &RemoveNetworkResult{Outcome: RemoveNetworkNotFound}
		if self.team || !self.stillAuthorizedInTx(ctx, tx) {
			return
		}
		userId := self.credential.UserId
		if last := lockLastOwnerTeamInTx(ctx, tx, []server.Id{userId}, server.Id{}); last != nil {
			removal = &RemoveNetworkResult{Outcome: RemoveNetworkLastTeamOwner, LastOwnerTeam: last}
			return
		}
		auths := removeAccountUserInTx(ctx, tx, server.Id{}, userId, schedule)
		removal = &RemoveNetworkResult{Outcome: RemoveNetworkRemoved, UserAuths: auths}
	}, server.TxReadCommitted)
	return
}

// Remove the single account of record and queue the bounded cleanup in this
// transaction. For a Team that account is synthetic. A member's own deletion
// leaves all Teams in place, ending only that person's access to each.
func removeAccountUserInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, schedule ScheduleNetworkRemovalsInTx) map[string]bool {
	auths := map[string]bool{}
	result, err := tx.Query(ctx, `
		SELECT user_auth FROM network_user_auth_password WHERE user_id = $1
		UNION ALL
		SELECT user_auth FROM network_user_auth_sso WHERE user_id = $1
	`, userId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var address string
			server.Raise(result.Scan(&address))
			auths[address] = true
		}
	})
	deleted := &DeletedNetwork{
		NetworkId: networkId,
		UserIds:   []server.Id{userId},
		UserOnly:  networkId == (server.Id{}),
		MemberIds: deletedUserMemberIdsInTx(ctx, tx, userId),
	}
	if !deleted.UserOnly {
		copyHeldNetworkRowsBeforeRemovalInTx(ctx, tx, networkId, deleted.UserIds, server.NowUtc())
	}
	if schedule != nil {
		schedule(tx, deleted, auths)
	}

	// Remove the user before ending memberships. A remaining person would
	// otherwise receive a replacement network on losing their last one.
	server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
		batch.Queue(`DELETE FROM network_user WHERE user_id = $1`, userId)
		batch.Queue(`DELETE FROM network_user_auth_wallet WHERE user_id = $1`, userId)
		batch.Queue(`DELETE FROM network_user_auth_password WHERE user_id = $1`, userId)
		batch.Queue(`DELETE FROM network_user_auth_sso WHERE user_id = $1`, userId)
		batch.Queue(`DELETE FROM network_user_auth_seedphrase WHERE user_id = $1`, userId)
		if server.SidecarMg7Linked() {
			// a Team's mail that this person turned off stays off, by nobody
			batch.Queue(`UPDATE mail_network_off SET user_id = NULL WHERE user_id = $1`, userId)
		}
	})
	removeNetworkMembershipsOfUserInTx(ctx, tx, userId)
	return auths
}
