package controller

// A person's access to a team ended at once and given back, while they stay a
// member (§7.10's Suspended members; owner decision 1446):
// POST /network/member-suspend {member_id} and /network/member-restore
// {member_id}. It is what a removal that has to wait offers
// (network_member_remove_controller.go's waits), so no refusal keeps the access
// of somebody who was let go. What it ends and keeps is
// model/network_member_suspend_model.go's.
//
//	caller   the removal's own, whose sign-in or one command it is and whom of
//	         the team they may remove. Never oneself
//	statement  the act signed by a device of the caller's that the team let in,
//	         as the removal's (network_member_act_controller.go)
//	suspend  refused for the team's last Owner, whom only the identity provider
//	         suspends, and for a person not admitted yet, who reaches nothing. Of
//	         a person suspended already it answers the same
//	restore  a member of the AdminSet by an Owner, as they are suspended. While
//	         no live Owner is left an Admin brings back an Owner, since nobody
//	         else could, and nobody else of the AdminSet: they wait for that
//	         Owner. It takes back the identity provider's end too, which its next
//	         active=false makes again
//	log      member.suspend and member.restore, by who did it, and a notice to
//	         the Owners and Admins for somebody who may manage the network
//	tier     none is asked: access can end and come back in a team that is not
//	         paid

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Refusals, fixed text.
const (
	networkMemberSuspendSelfMessage        = "You cannot end your own access. You can leave the team."
	networkMemberSuspendLastOwnerMessage   = "The team's last Owner cannot be suspended."
	networkMemberSuspendNotAdmittedMessage = "This person has no access yet. Remove them instead."
)

// The codes of a suspension's refusals.
const (
	SuspendNetworkMemberSelfCode        = "self"
	SuspendNetworkMemberLastOwnerCode   = model.NetworkMemberEndLastOwner
	SuspendNetworkMemberNotAdmittedCode = "not_admitted"
)

func init() {
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/member-suspend")
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/member-restore")
}

type SuspendNetworkMemberArgs struct {
	MemberId server.Id `json:"member_id"`
	// the act, signed by a device of the caller's (sidecar's MemberAct)
	Statement []byte `json:"statement,omitempty"`
}

type SuspendNetworkMemberError struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
}

type SuspendNetworkMemberResult struct {
	MemberId *server.Id `json:"member_id,omitempty"`
	// whether the person's access is ended now
	Suspended bool                       `json:"suspended"`
	Error     *SuspendNetworkMemberError `json:"error,omitempty"`
}

// POST /network/member-suspend (see the file header).
func SuspendNetworkMember(args *SuspendNetworkMemberArgs, clientSession *session.ClientSession) (*SuspendNetworkMemberResult, error) {
	return setNetworkMemberSuspended(args, clientSession, true)
}

// POST /network/member-restore (see the file header).
func RestoreNetworkMember(args *SuspendNetworkMemberArgs, clientSession *session.ClientSession) (*SuspendNetworkMemberResult, error) {
	return setNetworkMemberSuspended(args, clientSession, false)
}

func setNetworkMemberSuspended(args *SuspendNetworkMemberArgs, clientSession *session.ClientSession, suspended bool) (*SuspendNetworkMemberResult, error) {
	if err := networkMemberManagingRefusal(clientSession); err != nil {
		return nil, err
	}
	if !server.SidecarMemberSuspensionLinked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkMemberRemoveUnavailableReason)
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	adminCommand := clientSession.AdminCommand
	now := server.NowUtc().Truncate(time.Microsecond)
	kind := protocol.MemberActKind_MEMBER_ACT_KIND_RESTORE
	if suspended {
		kind = protocol.MemberActKind_MEMBER_ACT_KIND_SUSPEND
	}
	act := checkNetworkMemberAct(clientSession, kind, args.MemberId, args.Statement, now)

	var answer *SuspendNetworkMemberResult
	var refusedErr error
	server.Tx(ctx, func(tx server.PgTx) {
		answer, refusedErr = nil, nil
		caller := model.GetNetworkMemberOfUserInTx(ctx, tx, networkId, clientSession.ByJwt.UserId)
		if caller == nil || caller.Pending || !caller.Access().Permits(model.RolePermissionPeople) {
			refusedErr = fmt.Errorf("%d %s", http.StatusForbidden, networkMemberRemoveRefusedMessage)
			return
		}
		if adminCommand != nil {
			storedResult, first, err := model.ClaimAdminTokenUseInTx(ctx, tx, adminCommand, now)
			server.Raise(err)
			if !first {
				replayed := &SuspendNetworkMemberResult{}
				server.Raise(json.Unmarshal(storedResult, replayed))
				answer = replayed
				return
			}
		}
		refuse := func(code string, message string) {
			answer = &SuspendNetworkMemberResult{Error: &SuspendNetworkMemberError{Code: code, Message: message}}
		}
		replayed := &SuspendNetworkMemberResult{}
		taken, actRefusal, err := act.ClaimInTx(ctx, tx, caller, now, replayed)
		server.Raise(err)
		target := model.GetNetworkMemberInTx(ctx, tx, args.MemberId)
		refusal := networkMemberTargetRefusal(networkId, caller, target)
		// the live Owners, locked until the transaction ends, so neither two
		// Owners who suspend each other nor two Admins who bring one back count
		// what the other changes
		ownerCount := model.CountNetworkOwnersInTx(ctx, tx, networkId)
		if refusal != nil && !suspended && target != nil && target.NetworkId == networkId &&
			target.Role == model.NetworkMemberRoleOwner && ownerCount == 0 && caller.Role == model.NetworkMemberRoleAdmin {
			refusal = nil
		}
		switch {
		case actRefusal != nil:
			refuse(actRefusal.Code, actRefusal.Message)
		case !taken:
			answer = replayed
		case refusal != nil:
			refuse(refusal.Code, refusal.Message)
		case target.MemberId == caller.MemberId:
			refuse(SuspendNetworkMemberSelfCode, networkMemberSuspendSelfMessage)
		case suspended && target.Role == model.NetworkMemberRoleOwner && !target.Pending && ownerCount <= 1:
			refuse(SuspendNetworkMemberLastOwnerCode, networkMemberSuspendLastOwnerMessage)
		default:
			memberId := target.MemberId
			changed := false
			if suspended {
				var member *model.NetworkMember
				member, err = model.SuspendNetworkMemberInTx(ctx, tx, &model.NetworkMemberSuspend{
					NetworkId: networkId,
					MemberId:  memberId,
					Time:      now,
					Event:     model.NewSessionAdminEvent(clientSession, model.AdminEventActionMemberSuspend, model.AdminEventTargetMember, &memberId),
				})
				changed = member != nil && !member.Pending
			} else {
				changed, err = model.RestoreNetworkMemberInTx(ctx, tx, networkId, memberId, false,
					model.NewSessionAdminEvent(clientSession, model.AdminEventActionMemberRestore, model.AdminEventTargetMember, &memberId))
			}
			switch {
			case errors.Is(err, model.ErrNetworkMemberNotFound):
				refuse("", model.ErrNetworkMemberNotFound.Error())
			case errors.Is(err, model.ErrNetworkMemberNotAdmitted):
				refuse(SuspendNetworkMemberNotAdmittedCode, networkMemberSuspendNotAdmittedMessage)
			case err != nil:
				server.Raise(err)
			default:
				if changed {
					model.OweNetworkMemberSuspensionNoticeInTx(ctx, tx, networkId, target.Access(), suspended, "", now)
				}
				answer = &SuspendNetworkMemberResult{MemberId: &memberId, Suspended: suspended}
			}
		}
		if taken {
			server.Raise(act.StoreAnswerInTx(ctx, tx, answer))
		}
		if adminCommand != nil {
			resultJson, err := json.Marshal(answer)
			server.Raise(err)
			server.Raise(model.StoreAdminTokenUseResultInTx(ctx, tx, adminCommand.Jti, resultJson))
		}
	})
	if refusedErr != nil {
		return nil, refusedErr
	}
	return answer, nil
}
