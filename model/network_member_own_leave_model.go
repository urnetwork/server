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
//	         deletion, their staying mends nothing and they may go. A removal
//	         and the identity provider's end of a membership ask the same
//	         (owner decision 1446), and one they refuse ends the access alone
//	         (network_member_suspend_model.go). A suspended Owner or Admin
//	         counts as one who can sign, since the team can bring them back
//
// api knows the signatures only of a log it keeps. A team whose log its own
// devices keep is asked for its last Owner alone.

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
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
	return networkAdminSignaturesBy(ctx, networkId, CurrentConfigLogSequencer)
}

// GetNetworkAdminSignatures by taskworker's own reader of the log.
func GetNetworkAdminSignaturesAtWorker(ctx context.Context, networkId server.Id) (*NetworkAdminSignatures, error) {
	return networkAdminSignaturesBy(ctx, networkId, CurrentWorkerConfigLogSequencer)
}

func networkAdminSignaturesBy(ctx context.Context, networkId server.Id, current func() (*ConfigLogSequencer, error)) (*NetworkAdminSignatures, error) {
	local, _, err := NetworkLogLocal(ctx, networkId)
	if err != nil {
		return nil, err
	}
	if local {
		return nil, nil
	}
	sequencer, err := current()
	if err != nil {
		return nil, err
	}
	state, err := sequencer.CaughtUpState(ctx, networkId)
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
	// Owners and Admins whose signature the log takes, live or suspended, the
	// one who leaves not among them
	OtherSigners int
	// the log's Owners and Admins the server ended, whose end the others have
	// yet to sign, in the log's order
	UnsignedMemberIds []server.Id
}

// Reads what leaver leaves behind. The rows of the team's Owners and Admins, live
// and suspended, stay locked FOR UPDATE until tx ends, taken in member_id order as
// CountNetworkOwnersInTx takes the Owners', so of two who leave at once the
// second counts without the first.
func NetworkAdminsLeftInTx(ctx context.Context, tx server.PgTx, leaver *NetworkMember, signatures *NetworkAdminSignatures) *NetworkAdminsLeft {
	return networkAdminsLeftWithQuery(ctx, tx, leaver, signatures, "FOR UPDATE")
}

func networkAdminsLeftWithQuery(ctx context.Context, query server.PgCanQuery, leaver *NetworkMember, signatures *NetworkAdminSignatures, lockClause string) *NetworkAdminsLeft {
	left := &NetworkAdminsLeft{}
	signerIds := []server.Id{}
	result, err := query.Query(
		ctx,
		`
			SELECT member_id, role, pending
			FROM network_member
			WHERE network_id = $1 AND role = ANY($2::varchar[]) AND (NOT pending OR `+networkMemberSuspendedSql()+`)
			ORDER BY member_id
		`+lockClause,
		leaver.NetworkId,
		[]string{string(NetworkMemberRoleOwner), string(NetworkMemberRoleAdmin)},
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var memberId server.Id
			var role NetworkMemberRole
			var suspended bool
			server.Raise(result.Scan(&memberId, &role, &suspended))
			signerIds = append(signerIds, memberId)
			switch {
			case memberId == leaver.MemberId:
				left.Role = role
			case role == NetworkMemberRoleOwner && !suspended:
				left.OtherOwners += 1
			}
		}
	})
	if signatures != nil {
		for _, memberId := range signatures.MemberIds {
			switch {
			case memberId == leaver.MemberId:
			case slices.Contains(signerIds, memberId):
				left.OtherSigners += 1
			default:
				left.UnsignedMemberIds = append(left.UnsignedMemberIds, memberId)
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

// Why the end of a membership waits, as the leaving, the removal and the
// identity provider's end say it.
const (
	NetworkMemberEndLastOwner = "last_owner"
	// an end that the others have yet to sign comes first
	NetworkMemberEndAdminsUnsigned = "admins_unsigned"
	NetworkMemberEndTooFewAdmins   = "too_few_admins"
)

// Why the end of member's membership has to wait, a NetworkMemberEnd* or "" where
// it doesn't.
func (self *NetworkAdminsLeft) Waits(member *NetworkMember, signatures *NetworkAdminSignatures) string {
	switch {
	case self.Role == "":
		// neither live nor suspended, so the end of their membership takes
		// nothing from the team
		return ""
	case self.Role == NetworkMemberRoleOwner && self.OtherOwners == 0:
		return NetworkMemberEndLastOwner
	case !signatures.LastTakenBy(member, self):
		return ""
	case 0 < len(self.UnsignedMemberIds):
		return NetworkMemberEndAdminsUnsigned
	default:
		return NetworkMemberEndTooFewAdmins
	}
}

// How a team stands whose log still counts an Owner or Admin who is gone.
type NetworkAdminsStanding string

const (
	NetworkAdminsStandingFine NetworkAdminsStanding = ""
	// one more who goes before the ends are signed leaves too few to sign
	NetworkAdminsStandingOneLeft NetworkAdminsStanding = "one_left"
	// too few are left to sign any change of the admins, the ends among them
	NetworkAdminsStandingShort NetworkAdminsStanding = "short"
)

// The team's standing as its members and its log are now. Fine where every end
// is signed, and where api keeps no log of the team.
func GetNetworkAdminsStanding(ctx context.Context, networkId server.Id, signatures *NetworkAdminSignatures) (standing NetworkAdminsStanding) {
	server.Db(ctx, func(conn server.PgConn) {
		standing = networkAdminsStandingWithQuery(ctx, conn, networkId, signatures)
	})
	return
}

func networkAdminsStandingWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, signatures *NetworkAdminSignatures) NetworkAdminsStanding {
	if signatures == nil || !server.SidecarMg6Linked() {
		return NetworkAdminsStandingFine
	}
	return signatures.standing(networkAdminsLeftWithQuery(ctx, query, &NetworkMember{NetworkId: networkId}, signatures, ""))
}

// Tells the team's Owners and Admins, once an Owner or Admin is gone whose end
// is not signed, that one more who goes leaves too few to sign, or that too few
// are left already. A task, so an account's deletion, a removal, a leaving and
// the identity provider's end say it alike and none of them reads the log.
func scheduleNoticeNetworkAdminsStandingInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	owner := session.NewLocalClientSession(ctx, "", nil)
	defer owner.Cancel()
	task.ScheduleTaskInTx(
		tx,
		NoticeNetworkAdminsStanding,
		&NoticeNetworkAdminsStandingArgs{NetworkId: networkId},
		owner,
		task.RunOnce("notice_network_admins_standing", networkId),
		task.MaxTime(5*time.Minute),
	)
}

type NoticeNetworkAdminsStandingArgs struct {
	NetworkId server.Id `json:"network_id"`
}

type NoticeNetworkAdminsStandingResult struct {
	Standing NetworkAdminsStanding `json:"standing,omitempty"`
}

func NoticeNetworkAdminsStanding(args *NoticeNetworkAdminsStandingArgs, clientSession *session.ClientSession) (*NoticeNetworkAdminsStandingResult, error) {
	ctx := clientSession.Ctx
	signatures, err := GetNetworkAdminSignaturesAtWorker(ctx, args.NetworkId)
	if err != nil {
		return nil, task.WithRetryDelay(err, time.Minute)
	}
	return noticeNetworkAdminsStanding(ctx, args.NetworkId, signatures, server.NowUtc()), nil
}

func noticeNetworkAdminsStanding(ctx context.Context, networkId server.Id, signatures *NetworkAdminSignatures, now time.Time) *NoticeNetworkAdminsStandingResult {
	standing := GetNetworkAdminsStanding(ctx, networkId, signatures)
	action := ""
	switch standing {
	case NetworkAdminsStandingOneLeft:
		action = SecurityNetworkAuthorityAdminEndOwed
	case NetworkAdminsStandingShort:
		action = SecurityNetworkAuthorityAdminsShort
	}
	if action != "" {
		server.Tx(ctx, func(tx server.PgTx) {
			oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{ChangeTime: now, Action: action})
		})
	}
	return &NoticeNetworkAdminsStandingResult{Standing: standing}
}

func NoticeNetworkAdminsStandingPost(
	args *NoticeNetworkAdminsStandingArgs,
	result *NoticeNetworkAdminsStandingResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	return nil
}

func (self *NetworkAdminSignatures) standing(left *NetworkAdminsLeft) NetworkAdminsStanding {
	switch {
	case len(left.UnsignedMemberIds) == 0:
		return NetworkAdminsStandingFine
	case left.OtherSigners < self.Needed:
		return NetworkAdminsStandingShort
	case left.OtherSigners == self.Needed && 1 < self.Needed:
		// where one signature is enough the one who is left is the last Owner,
		// who neither leaves nor is removed
		return NetworkAdminsStandingOneLeft
	default:
		return NetworkAdminsStandingFine
	}
}
