package model

// What a member who leaves a team by themselves is asked (§7.5's Leaving; owner
// decision 1431), beside the denial that a removal makes (DenyNetworkMemberInTx).
//
//	own      NetworkMemberLeavingInTx answers the caller's own membership, and
//	         only where the request names it, its network and the team's name as
//	         they are now. A person who joins again has a new member_id, so an
//	         earlier request names nothing any more
//	admins   what an Owner or Admin who goes leaves behind. A change of the
//	         admins, the signed end of an admin's membership among them, takes
//	         as many Owners and Admins as the team asks signatures (sidecar's
//	         ConfigState.Threshold), and one who is gone gives none though the
//	         log counts them until their MemberRevoke lands. So the one whose
//	         leaving would take the last signature that such a change needs
//	         stays until the others confirmed who left before, or until there
//	         are more admins or fewer signatures. Else nobody could ever change
//	         the team's admins again. Where it is so already, by an account's
//	         deletion or a removal, their staying mends nothing and they may go
//
// api knows the signatures only of a log it keeps. A team whose log its own
// devices keep is asked for its last Owner alone.

import (
	"context"
	"slices"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The admin event word of a member who left by themselves.
const AdminEventActionMemberLeave = "member.leave"

// The caller's membership that a request to leave names, with its team's name,
// or nil: credential's own, live in tx, and in networkId as memberId. A signed
// credential's session and state are checked again in tx; an admin command's
// were checked with its token.
func NetworkMemberLeavingInTx(
	ctx context.Context,
	tx server.PgTx,
	clientSession *session.ClientSession,
	networkId server.Id,
	networkName string,
	memberId server.Id,
) *NetworkMember {
	if !server.SidecarMg6Linked() || clientSession.ByJwt == nil {
		return nil
	}
	// a copy: the state check may adopt an earlier credential as its membership
	credential := *clientSession.ByJwt
	if clientSession.AdminCommand == nil && session.ValidateByJwtStateInTx(ctx, tx, &credential, false) != nil {
		return nil
	}
	if credential.NetworkId != networkId || credential.MemberId == nil || *credential.MemberId != memberId || networkName == "" {
		return nil
	}
	member := GetNetworkMemberOfUserInTx(ctx, tx, networkId, credential.UserId)
	if member == nil || member.Pending || member.MemberId != memberId {
		return nil
	}
	named := false
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM network_team
				INNER JOIN network ON network.network_id = network_team.network_id
				WHERE network_team.network_id = $1 AND network.network_name = $2
			)
		`,
		networkId,
		networkName,
	).Scan(&named))
	if !named {
		return nil
	}
	if !member.Role.SignsForAdmins() {
		// a role that signs is read again as NetworkAdminsLeftInTx locks the
		// team's Owners and Admins; another's is held as it is from here, so
		// nobody goes unasked who became an Owner meanwhile
		var role NetworkMemberRole
		result, err := tx.Query(ctx, `SELECT role FROM network_member WHERE member_id = $1 AND network_id = $2 FOR UPDATE`, memberId, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&role))
			}
		})
		if role != member.Role {
			return nil
		}
	}
	return member
}

// Whether the role's signature counts toward a change of the team's admins.
func (self NetworkMemberRole) SignsForAdmins() bool {
	return self == NetworkMemberRoleOwner || self == NetworkMemberRoleAdmin
}

// The signatures a change of the team's admins takes, as the log asks them now.
type NetworkAdminSignatures struct {
	Needed int
	// the log's Owners and Admins, those among them the server ended already
	MemberIds []server.Id
}

// The signatures a change of the admins takes in networkId, nil where api keeps
// no log of it or the log has no state yet.
func GetNetworkAdminSignatures(ctx context.Context, networkId server.Id) (*NetworkAdminSignatures, error) {
	local, _, err := NetworkLogLocal(ctx, networkId)
	if err != nil {
		return nil, err
	}
	if local {
		return nil, nil
	}
	state, err := configTipState(ctx, networkId)
	if err != nil || state == nil {
		return nil, err
	}
	return networkAdminSignaturesOf(state), nil
}

func networkAdminSignaturesOf(state *sidecar.ConfigState) *NetworkAdminSignatures {
	signatures := &NetworkAdminSignatures{}
	signatures.Needed, _ = state.Threshold()
	for _, memberId := range state.MemberIds() {
		switch state.Member(memberId).GetRole() {
		case bridge.MemberRole_MEMBER_ROLE_OWNER, bridge.MemberRole_MEMBER_ROLE_ADMIN:
			signatures.MemberIds = append(signatures.MemberIds, server.Id(memberId))
		}
	}
	return signatures
}

// What an Owner or Admin who leaves would leave behind, read in tx.
type NetworkAdminsLeft struct {
	// the leaver's role under the lock, "" for one who is no Owner or Admin any
	// more
	Role NetworkMemberRole
	// live Owners, the one who leaves not among them
	OtherOwners int
	// live Owners and Admins whose signature the log takes, the one who leaves
	// not among them
	OtherSigners int
	// the log's Owners and Admins the server ended, whose end the others have
	// yet to sign
	Unsigned int
}

// Reads what leaver leaves behind. The rows of the team's live Owners and Admins
// stay locked FOR UPDATE until tx ends, taken in member_id order as
// CountNetworkOwnersInTx takes the Owners', so of two who leave at once the
// second counts without the first.
func NetworkAdminsLeftInTx(ctx context.Context, tx server.PgTx, leaver *NetworkMember, signatures *NetworkAdminSignatures) *NetworkAdminsLeft {
	left := &NetworkAdminsLeft{}
	liveIds := []server.Id{}
	result, err := tx.Query(
		ctx,
		`
			SELECT member_id, role
			FROM network_member
			WHERE network_id = $1 AND role = ANY($2::varchar[]) AND NOT pending
			ORDER BY member_id
			FOR UPDATE
		`,
		leaver.NetworkId,
		[]string{string(NetworkMemberRoleOwner), string(NetworkMemberRoleAdmin)},
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var memberId server.Id
			var role NetworkMemberRole
			server.Raise(result.Scan(&memberId, &role))
			liveIds = append(liveIds, memberId)
			switch {
			case memberId == leaver.MemberId:
				left.Role = role
			case role == NetworkMemberRoleOwner:
				left.OtherOwners += 1
			}
		}
	})
	if signatures != nil {
		for _, memberId := range signatures.MemberIds {
			switch {
			case memberId == leaver.MemberId:
			case slices.Contains(liveIds, memberId):
				left.OtherSigners += 1
			default:
				left.Unsigned += 1
			}
		}
	}
	return left
}

// Whether it is the leaver who takes the last signature that a change of the
// admins needs.
func (self *NetworkAdminSignatures) LastTakenBy(leaver *NetworkMember, left *NetworkAdminsLeft) bool {
	return self != nil && slices.Contains(self.MemberIds, leaver.MemberId) &&
		left.OtherSigners < self.Needed && self.Needed <= left.OtherSigners+1
}
