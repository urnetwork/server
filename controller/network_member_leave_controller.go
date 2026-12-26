package controller

// §7.5's Leaving (owner decision 1431): POST /network/member-leave ends the
// caller's own membership of a team. It is a removal in every way but who asks:
// the same denial at once (model.DenyNetworkMemberInTx; what it ends is
// network_member_remove_controller.go's deny row), the same MemberRevoke owed to
// an admin's device, and the team keeps its data.
//
//	caller   the person's own signed-in network credential, whatever their role,
//	         or `ur`'s one-command admin token for this one command, which the
//	         person consented to and whose use the leaving's transaction spends.
//	         Never a client token, an API key or a sign-in one of them made, an
//	         application, a team's OAuth client or a limited sign-in: no program
//	         leaves for a person
//	whose    the request names the network, the team's exact name and the
//	         caller's member_id, as they were confirmed. It names nobody else,
//	         and what is not so any more is refused with `changed`
//	refused  the team's last Owner (`last_owner`); an Owner or Admin whose
//	         leaving takes the last signature a change of the admins needs, with
//	         `admins_unsigned` while the others have an earlier end to confirm and
//	         `too_few_admins` otherwise (network_member_own_leave_model.go)
//	log      member.leave, by the person, after the events of the keys it ended
//	tier     none is asked: who is in a team that is not paid may leave it
//	again    nothing: the credential ends with the membership, a token's use is
//	         spent, and a membership of the same person later has another id
//
// api may not end the membership in the team's signed log, and the person's own
// signature doesn't count there for their own end (§7.9). So until an admin's
// device signs the MemberRevoke, members still encrypt to the person's devices,
// which reach nothing of it at our servers.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Why a leaving was refused.
const (
	// what was confirmed is not so any more
	LeaveNetworkTeamChangedCode        = "changed"
	LeaveNetworkTeamLastOwnerCode      = "last_owner"
	LeaveNetworkTeamAdminsUnsignedCode = "admins_unsigned"
	LeaveNetworkTeamAdminsTooFewCode   = "too_few_admins"
)

const (
	networkMemberLeaveRefusedMessage     = "Only the person themselves may leave a Team, with their own sign-in."
	networkMemberLeaveUnavailableMessage = "Teams are not available."
	networkMemberLeaveLogMessage         = "Could not read the Team's log. You are still in the Team. Please try again."
	networkMemberLeaveChangedMessage     = "The Team or your place in it changed. You are still in the Team. Please look again."
	networkMemberLeaveLastOwnerMessage   = "You are the Team's last Owner. Make somebody else an Owner first, or delete the Team."
	networkMemberLeaveUnsignedMessage    = "An admin who left or was removed still counts in this Team. Ask the other admins to confirm that first. Then you can leave."
	networkMemberLeaveTooFewMessage      = "Without you, too few admins are left to change the Team's admins. Let somebody else become an Owner or Admin first, or lower the number of signatures."
)

func init() {
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodPost, "/network/member-leave", checkLeaveNetworkTeamCommand)
}

// The command of `ur` names the three things the person confirms and nothing
// else, since the consent page shows it.
func checkLeaveNetworkTeamCommand(body []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	args := &LeaveNetworkTeamArgs{}
	if err := decoder.Decode(args); err != nil || !args.whole() {
		return errors.New("leaving a team names its network_id, its network_name and the person's member_id")
	}
	return nil
}

// The team and the caller's own membership of it, as the person confirmed them.
type LeaveNetworkTeamArgs struct {
	NetworkId   server.Id `json:"network_id"`
	NetworkName string    `json:"network_name"`
	MemberId    server.Id `json:"member_id"`
}

func (self *LeaveNetworkTeamArgs) whole() bool {
	return self.NetworkId != (server.Id{}) && self.NetworkName != "" && self.MemberId != (server.Id{})
}

type LeaveNetworkTeamError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type LeaveNetworkTeamResult struct {
	// the membership ended, and every credential of it
	Left bool `json:"left,omitempty"`
	// the end is in the team's signed log only once an admin's device signed the
	// MemberRevoke; set on every leaving
	SignatureOwed bool                   `json:"signature_owed,omitempty"`
	Error         *LeaveNetworkTeamError `json:"error,omitempty"`
}

// What leavings depend on apart from the database, so tests can replace it.
type networkMemberLeavings struct {
	now             func() time.Time
	adminSignatures func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error)
}

func newNetworkMemberLeavings() *networkMemberLeavings {
	return &networkMemberLeavings{
		now:             server.NowUtc,
		adminSignatures: model.GetNetworkAdminSignatures,
	}
}

// POST /network/member-leave (see the file header).
func LeaveNetworkTeam(args *LeaveNetworkTeamArgs, clientSession *session.ClientSession) (*LeaveNetworkTeamResult, error) {
	return newNetworkMemberLeavings().leave(args, clientSession)
}

var errNetworkMemberLeaveLogNotRead = errors.New("the team's log was not read")

// Whether the request came with the person's own sign-in, or with the one
// command they consented to.
func leaveNetworkTeamCredential(clientSession *session.ClientSession) bool {
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.MemberId == nil || byJwt.ClientId != nil || byJwt.ApiKeyId != nil || byJwt.StrictExp || byJwt.LagGuest ||
		clientSession.ApiKeyAuthenticated || clientSession.ApiKeyId != nil || clientSession.OauthClient != nil {
		return false
	}
	if adminCommand := clientSession.AdminCommand; adminCommand != nil {
		return slices.Equal(adminCommand.Scopes, []string{model.AdminTokenScopeMemberLeave})
	}
	return !clientSession.UnsignedIdentity
}

func (self *networkMemberLeavings) leave(args *LeaveNetworkTeamArgs, clientSession *session.ClientSession) (*LeaveNetworkTeamResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkMemberLeaveUnavailableMessage)
	}
	if !leaveNetworkTeamCredential(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkMemberLeaveRefusedMessage)
	}
	refusal := func(code string, message string) *LeaveNetworkTeamResult {
		return &LeaveNetworkTeamResult{Error: &LeaveNetworkTeamError{Code: code, Message: message}}
	}
	if !args.whole() || args.NetworkId != clientSession.ByJwt.NetworkId || args.MemberId != *clientSession.ByJwt.MemberId {
		return refusal(LeaveNetworkTeamChangedCode, networkMemberLeaveChangedMessage), nil
	}
	ctx := clientSession.Ctx
	// before the transaction, since the log is read over connections of its own,
	// and only for whom it is asked. Who becomes an Owner or Admin after this
	// read tries again
	var signatures *model.NetworkAdminSignatures
	signaturesErr := errNetworkMemberLeaveLogNotRead
	if access, ok := model.MemberRole(ctx, args.NetworkId, args.MemberId); ok && access.Role.SignsForAdmins() {
		signatures, signaturesErr = self.adminSignatures(ctx, args.NetworkId)
	}
	now := self.now().UTC().Truncate(time.Microsecond)

	var answer *LeaveNetworkTeamResult
	var refusedErr error
	server.Tx(ctx, func(tx server.PgTx) {
		answer, refusedErr = nil, nil
		member := model.NetworkMemberLeavingInTx(ctx, tx, clientSession, args.NetworkId, args.NetworkName, args.MemberId)
		if member == nil {
			answer = refusal(LeaveNetworkTeamChangedCode, networkMemberLeaveChangedMessage)
			return
		}
		if member.Role.SignsForAdmins() {
			left := model.NetworkAdminsLeftInTx(ctx, tx, member, signatures)
			switch {
			case left.Role != member.Role:
				answer = refusal(LeaveNetworkTeamChangedCode, networkMemberLeaveChangedMessage)
			case member.Role == model.NetworkMemberRoleOwner && left.OtherOwners == 0:
				answer = refusal(LeaveNetworkTeamLastOwnerCode, networkMemberLeaveLastOwnerMessage)
			case signaturesErr != nil:
				refusedErr = fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkMemberLeaveLogMessage)
			case !signatures.LastTakenBy(member, left):
			case 0 < left.Unsigned:
				answer = refusal(LeaveNetworkTeamAdminsUnsignedCode, networkMemberLeaveUnsignedMessage)
			default:
				answer = refusal(LeaveNetworkTeamAdminsTooFewCode, networkMemberLeaveTooFewMessage)
			}
			if answer != nil || refusedErr != nil {
				// nothing was written, a token's use included: the same command
				// may be tried again until the token ends
				return
			}
		}
		if adminCommand := clientSession.AdminCommand; adminCommand != nil {
			_, first, err := model.ClaimAdminTokenUseInTx(ctx, tx, adminCommand, now)
			server.Raise(err)
			if !first {
				// only a leaving spends it, so the membership it names is gone
				answer = refusal(LeaveNetworkTeamChangedCode, networkMemberLeaveChangedMessage)
				return
			}
		}
		memberId := member.MemberId
		denied, err := model.DenyNetworkMemberInTx(ctx, tx, &model.NetworkMemberDenial{
			NetworkId: args.NetworkId,
			MemberId:  memberId,
			Time:      now,
			Event:     model.NewSessionAdminEvent(clientSession, model.AdminEventActionMemberLeave, model.AdminEventTargetMember, &memberId),
		})
		if errors.Is(err, model.ErrNetworkMemberNotFound) {
			answer = refusal(LeaveNetworkTeamChangedCode, networkMemberLeaveChangedMessage)
			return
		}
		server.Raise(err)
		model.OweNetworkMemberDeniedNoticeInTx(ctx, tx, args.NetworkId, denied.Member.Access(), now)
		answer = &LeaveNetworkTeamResult{Left: true, SignatureOwed: true}
		if adminCommand := clientSession.AdminCommand; adminCommand != nil {
			resultJson, err := json.Marshal(answer)
			server.Raise(err)
			server.Raise(model.StoreAdminTokenUseResultInTx(ctx, tx, adminCommand.Jti, resultJson))
		}
	})
	if refusedErr != nil {
		if signaturesErr != nil {
			glog.Warningf("[team]%s an admin's leaving waits: the log was not read: %v\n", args.NetworkId, signaturesErr)
		}
		return nil, refusedErr
	}
	return answer, nil
}
