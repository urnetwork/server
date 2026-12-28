package controller

// §7.10's member removal at api (TEAM-M6-11; R-TEAM-11, D-TEAM-10, I-15,
// FS-87): POST /network/member-remove {member_id} denies a team's member at
// once and leaves its removal owed to an admin device's signature.
//
//	caller   a network credential of an Owner or Admin of a team, or of a
//	         member whose own role gives the people right, or a
//	         one-command admin token with the all scope whose use the removal's
//	         transaction spends; never a client token or an API key. No tier is
//	         asked: a lapsed team keeps its members and their sign-ins (§20.7's
//	         downgrade row), and one who has to go must not stay for it (§7.6's
//	         "an Owner removes whoever it had", on every tier). A member
//	         of the AdminSet (§7.5's first four roles), or one who holds a right
//	         that changes the team (NetworkMemberAccess.Protected), is removed
//	         only by an Owner, since the admin set is the Owner's (§7.5's
//	         table). Who holds people alone removes a Member who holds no right
//	         at all. The team keeps at least one Owner, one who has signed in
//	         through the IdP where it takes no other sign-in (§7.6)
//	statement  the act signed by a device of the caller's that the team let in
//	         (network_member_act_controller.go; owner decision 1590): a sign-in
//	         alone, a stolen one's too, removes nobody
//	waits    an Owner or Admin whose end would take the last signature that a
//	         change of the team's admins needs, for leaving's reasons
//	         (network_member_own_leave_model.go; owner decision 1446):
//	         admins_unsigned names the ends to sign first, too_few_admins asks
//	         for another admin, and log_unread is a log that didn't read.
//	         Nobody keeps access by it: can_suspend says that POST
//	         /network/member-suspend ends the person's access at once
//	         (network_member_suspend_controller.go)
//	deny     model.DenyNetworkMemberInTx in one transaction: the membership's
//	         row, its untagged clients through the deactivation path, every
//	         auth key the member's user made in the team (QD-1211), each with
//	         its auth_key.revoke admin event and all of them in one auth key
//	         notice, every API key it made there with its auth codes
//	         (QD-1214), each with its api_key.delete admin event and all of
//	         them in one API key notice, every application it approved for the
//	         team at the consent page, every charge it let the team pay for at
//	         a site it signed in to, and the member's rev/ object; the
//	         removal's admin event, member.remove; the network authority
//	         notice when the member was in the AdminSet or held a right
//	answer   the member, whether its MemberRevoke needs k of n, how many
//	         clients, auth keys, API keys, applications and charges the denial
//	         ended, and signature_owed, always set: the server's denial is not the
//	         removal (owner decisions 5, 59). Until an admin device signs the
//	         MemberRevoke, an authority statement for a protected member, with
//	         its presence countersignature where §7.9's presence row asks,
//	         members still encrypt to the member's devices; `ur admin members
//	         remove` signs it beside this call. When an ended auth key was
//	         pre-approved, bundle_still_admits and its note say that a copy of
//	         its bundle still admits devices until its Delegation ends, as a
//	         key's revoke answers (D-TEAM-31). The answer counts the API keys
//	         beside the auth keys §7.10 names, since owner decision 717 ends
//	         both, so the remover learns what automation stopped; an API key
//	         has no bundle, so nothing of a deleted one still admits
//
// A refusal names no member it did not find.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The scope an admin token needs to remove a member: §7.8's OAuth client scopes
// hold none narrower for members, so only all.
const networkMemberRemoveAdminScope = "all"

// Refusals, fixed text.
const (
	networkMemberRemoveRefusedMessage     = "Only the team's Owners and Admins, and those who may manage its people, may remove members."
	networkMemberRemoveAdminSetMessage    = "Only the team's Owners may remove a member of the admin set, or a person who may change the team."
	networkMemberRemoveHoldsRightsMessage = "You may remove people whose role is Member and who hold no right. Ask an Owner or an Admin."
	networkMemberRemoveLastOwnerMessage   = "The team's last Owner cannot be removed."
	networkMemberRemoveLastIdpMessage     = "The team signs in only through its IdP, and no other Owner has signed in through it. Have another Owner sign in through it, or stop requiring the IdP, first."
	networkMemberRemoveScopeMessage       = "The admin token does not carry the all scope."
	networkMemberRemoveUnavailableReason  = "Teams are not available."
	networkMemberRemoveUnsignedMessage    = "An admin who left or was removed still counts in this team. Sign that removal first."
	networkMemberRemoveTooFewMessage      = "Without this person, too few admins are left to change the team's admins. Make somebody else an Owner or Admin first, or lower the number of signatures."
	networkMemberRemoveLogUnreadMessage   = "Could not read the team's log. Nothing changed. Please try again."
	networkMemberRemoveSuspendMessage     = "You can end this person's access at once."
)

// What a removal that ended a pre-approved auth key answers (D-TEAM-31), as
// the key's revoke does.
const networkMemberRemoveBundleNote = "Removing the member revoked the auth keys it made, which stops their bearers only. A copy of a pre-approved key's bundle still admits devices until its Delegation ends: run `ur admin delegations revoke` on an admin device to end it."

func init() {
	// a one-command admin token reaches the route, and its use is spent in the
	// removal's transaction (session.RegisterAdminCommandRoute)
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/member-remove")
}

type RemoveNetworkMemberArgs struct {
	MemberId server.Id `json:"member_id"`
	// the removal, signed by a device of the caller's (sidecar's MemberAct)
	Statement []byte `json:"statement,omitempty"`
}

// The code of a removal by somebody who holds people alone, of a member who
// isn't a Member or holds a right.
const RemoveNetworkMemberTargetHoldsRightsCode = "target_holds_rights"

// The code of a removal that waits since the team's log did not read, beside
// model.NetworkMemberEndAdminsUnsigned and NetworkMemberEndTooFewAdmins.
const RemoveNetworkMemberLogUnreadCode = "log_unread"

type RemoveNetworkMemberError struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	// the removal waits and the caller may end the person's access at once
	CanSuspend bool `json:"can_suspend,omitempty"`
	// admins_unsigned: whose ends the other admins have to sign first
	UnsignedMemberIds []server.Id `json:"unsigned_member_ids,omitempty"`
}

type RemoveNetworkMemberResult struct {
	MemberId *server.Id `json:"member_id,omitempty"`
	// the member was in the AdminSet or held a right that changes the team: its
	// MemberRevoke is an authority statement, k of n
	AdminSet bool `json:"admin_set,omitempty"`
	// the member's untagged clients the denial deactivated
	DeactivatedClientCount int64 `json:"deactivated_client_count,omitempty"`
	// the auth keys the member's user made in the team, which the denial
	// revoked: their bearers enroll nothing more
	RevokedAuthKeyCount int64 `json:"revoked_auth_key_count,omitempty"`
	// the API keys the member's user made in the team, which the denial
	// deleted with their auth codes: they authenticate nothing more, and the
	// network tokens they minted end with them (QD-1214)
	DeletedApiKeyCount int64 `json:"deleted_api_key_count,omitempty"`
	// the applications the member's user approved for the team, which the
	// denial ended: they renew nothing more, and the access tokens they still
	// hold are refused
	EndedApplicationCount int64 `json:"ended_application_count,omitempty"`
	// the sites that charged the team for the member's own traffic with its
	// consent, which the denial ended
	EndedChargeGrantCount int64 `json:"ended_charge_grant_count,omitempty"`
	// a revoked key was pre-approved: a copy of its bundle keeps admitting
	// devices until its Delegation ends (D-TEAM-31)
	BundleStillAdmits bool `json:"bundle_still_admits,omitempty"`
	// what to do about such a bundle
	Note string `json:"note,omitempty"`
	// the removal is cryptographic only once an admin device signs the
	// member's MemberRevoke; set on every removal
	SignatureOwed bool                      `json:"signature_owed,omitempty"`
	Error         *RemoveNetworkMemberError `json:"error,omitempty"`
}

// What removals depend on apart from the database, so tests can replace it.
type networkMemberRemovals struct {
	now func() time.Time
	// the refusal of a network that is no team
	requireTeam     func(ctx context.Context, networkId server.Id) error
	adminSignatures func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error)
}

func newNetworkMemberRemovals() *networkMemberRemovals {
	return &networkMemberRemovals{
		now:             server.NowUtc,
		requireTeam:     model.RequireTeam,
		adminSignatures: model.GetNetworkAdminSignatures,
	}
}

// Whose request it is: the person's own network sign-in, or one consented
// command with the all scope. The refusal, or nil.
func networkMemberManagingRefusal(clientSession *session.ClientSession) error {
	if !server.SidecarMg6Linked() {
		return fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkMemberRemoveUnavailableReason)
	}
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId != nil || clientSession.ApiKeyAuthenticated {
		return fmt.Errorf("%d %s", http.StatusForbidden, networkMemberRemoveRefusedMessage)
	}
	adminCommand := clientSession.AdminCommand
	if adminCommand != nil && !slices.Contains(adminCommand.Scopes, networkMemberRemoveAdminScope) {
		return fmt.Errorf("%d %s", http.StatusForbidden, networkMemberRemoveScopeMessage)
	}
	if clientSession.UnsignedIdentity && adminCommand == nil {
		return fmt.Errorf("%d %s", http.StatusForbidden, networkMemberRemoveRefusedMessage)
	}
	return nil
}

// Why caller may not end or suspend target's membership of networkId, or nil.
func networkMemberTargetRefusal(networkId server.Id, caller *model.NetworkMember, target *model.NetworkMember) *RemoveNetworkMemberError {
	switch {
	case target == nil || target.NetworkId != networkId:
		return &RemoveNetworkMemberError{Message: model.ErrNetworkMemberNotFound.Error()}
	case !caller.Access().Permits(model.RolePermissionMembers) &&
		(target.Role != model.NetworkMemberRoleMember || target.Access().HoldsRights()):
		return &RemoveNetworkMemberError{Message: networkMemberRemoveHoldsRightsMessage, Code: RemoveNetworkMemberTargetHoldsRightsCode}
	case target.Access().Protected() && !caller.Access().Permits(model.RolePermissionOwner):
		return &RemoveNetworkMemberError{Message: networkMemberRemoveAdminSetMessage}
	}
	return nil
}

// Why the removal of target waits, or nil: what the removal would leave of the
// team's admins, read in tx.
func (self *networkMemberRemovals) waitingInTx(
	ctx context.Context,
	tx server.PgTx,
	caller *model.NetworkMember,
	target *model.NetworkMember,
	signatures *model.NetworkAdminSignatures,
	signaturesErr error,
) *RemoveNetworkMemberError {
	if !target.Role.SignsForAdmins() {
		return nil
	}
	left := model.NetworkAdminsLeftInTx(ctx, tx, target, signatures)
	// after it, since it locks the Owners among the rows that are locked by now
	_, lastThroughIdp := model.LastNetworkOwnerInTx(ctx, tx, target.NetworkId, target.MemberId)
	waiting := &RemoveNetworkMemberError{Code: left.Waits(target, signatures)}
	switch {
	case waiting.Code == model.NetworkMemberEndLastOwner:
		return &RemoveNetworkMemberError{Message: networkMemberRemoveLastOwnerMessage}
	case lastThroughIdp:
		return &RemoveNetworkMemberError{
			Message:    networkMemberRemoveLastIdpMessage,
			CanSuspend: server.SidecarMemberSuspensionLinked() && target.MemberId != caller.MemberId,
		}
	case left.Role == "", !server.SidecarMemberSuspensionLinked():
		// with no suspension the access ends by the removal alone
		return nil
	case signaturesErr != nil:
		waiting.Code, waiting.Message = RemoveNetworkMemberLogUnreadCode, networkMemberRemoveLogUnreadMessage
	case waiting.Code == model.NetworkMemberEndAdminsUnsigned:
		waiting.Message, waiting.UnsignedMemberIds = networkMemberRemoveUnsignedMessage, left.UnsignedMemberIds
	case waiting.Code == model.NetworkMemberEndTooFewAdmins:
		waiting.Message = networkMemberRemoveTooFewMessage
	default:
		return nil
	}
	if !target.Pending && target.MemberId != caller.MemberId {
		waiting.CanSuspend = true
		waiting.Message += " " + networkMemberRemoveSuspendMessage
	}
	return waiting
}

// POST /network/member-remove (see the file header).
func RemoveNetworkMember(args *RemoveNetworkMemberArgs, clientSession *session.ClientSession) (*RemoveNetworkMemberResult, error) {
	return newNetworkMemberRemovals().remove(args, clientSession)
}

func (self *networkMemberRemovals) remove(args *RemoveNetworkMemberArgs, clientSession *session.ClientSession) (*RemoveNetworkMemberResult, error) {
	if err := networkMemberManagingRefusal(clientSession); err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	adminCommand := clientSession.AdminCommand
	if err := self.requireTeam(ctx, byJwt.NetworkId); err != nil {
		return nil, err
	}
	now := self.now().UTC().Truncate(time.Microsecond)
	// before the transaction, since the log is read over connections of its own.
	// Who becomes an Owner or Admin after this read is asked by an unread log
	var signatures *model.NetworkAdminSignatures
	signaturesErr := errNetworkMemberLogNotRead
	if target := model.GetNetworkMember(ctx, args.MemberId); target != nil && target.NetworkId == byJwt.NetworkId && target.Role.SignsForAdmins() {
		signatures, signaturesErr = self.adminSignatures(ctx, byJwt.NetworkId)
	}
	act := checkNetworkMemberAct(clientSession, protocol.MemberActKind_MEMBER_ACT_KIND_REMOVE, args.MemberId, args.Statement, now)

	var answer *RemoveNetworkMemberResult
	var refusedErr error
	server.Tx(ctx, func(tx server.PgTx) {
		answer, refusedErr = nil, nil
		// the caller first, so a refused caller writes nothing, its token's jti
		// included
		caller := model.GetNetworkMemberOfUserInTx(ctx, tx, byJwt.NetworkId, byJwt.UserId)
		if caller == nil || caller.Pending || !caller.Access().Permits(model.RolePermissionPeople) {
			refusedErr = fmt.Errorf("%d %s", http.StatusForbidden, networkMemberRemoveRefusedMessage)
			return
		}
		if adminCommand != nil {
			storedResult, first, err := model.ClaimAdminTokenUseInTx(ctx, tx, adminCommand, now)
			server.Raise(err)
			if !first {
				// a replay of the token: the first use's answer, and nothing runs
				replayed := &RemoveNetworkMemberResult{}
				server.Raise(json.Unmarshal(storedResult, replayed))
				answer = replayed
				return
			}
		}
		refuse := func(message string) {
			answer = &RemoveNetworkMemberResult{Error: &RemoveNetworkMemberError{Message: message}}
		}
		replayed := &RemoveNetworkMemberResult{}
		taken, actRefusal, err := act.ClaimInTx(ctx, tx, caller, now, replayed)
		server.Raise(err)
		if actRefusal != nil {
			answer = &RemoveNetworkMemberResult{Error: &RemoveNetworkMemberError{Code: actRefusal.Code, Message: actRefusal.Message}}
		} else if !taken {
			answer = replayed
		} else {
			// a role or a right that reaches the target after this read fails the
			// denial's lock on its row, and the removal runs again
			target := model.GetNetworkMemberInTx(ctx, tx, args.MemberId)
			refusal := networkMemberTargetRefusal(byJwt.NetworkId, caller, target)
			if refusal == nil {
				refusal = self.waitingInTx(ctx, tx, caller, target, signatures, signaturesErr)
			}
			if refusal != nil {
				answer = &RemoveNetworkMemberResult{Error: refusal}
			}
		}
		if answer == nil {
			// the removal's event, which the denial records after its keys'
			memberId := args.MemberId
			denied, err := model.DenyNetworkMemberInTx(ctx, tx, &model.NetworkMemberDenial{
				NetworkId: byJwt.NetworkId,
				MemberId:  args.MemberId,
				Time:      now,
				Event:     model.NewSessionAdminEvent(clientSession, model.AdminEventActionMemberRemove, model.AdminEventTargetMember, &memberId),
			})
			switch {
			case errors.Is(err, model.ErrNetworkMemberNotFound):
				refuse(model.ErrNetworkMemberNotFound.Error())
			case err != nil:
				server.Raise(err)
			default:
				model.OweNetworkMemberDeniedNoticeInTx(ctx, tx, byJwt.NetworkId, denied.Member.Access(), now)
				answer = &RemoveNetworkMemberResult{
					MemberId:               &memberId,
					AdminSet:               denied.Member.Access().Protected(),
					DeactivatedClientCount: denied.DeactivatedClientCount,
					RevokedAuthKeyCount:    int64(len(denied.RevokedAuthKeys)),
					DeletedApiKeyCount:     int64(len(denied.DeletedApiKeys)),
					EndedApplicationCount:  denied.EndedApplicationCount,
					EndedChargeGrantCount:  denied.EndedChargeGrantCount,
					SignatureOwed:          true,
				}
				if denied.BundleStillAdmits() {
					answer.BundleStillAdmits = true
					answer.Note = networkMemberRemoveBundleNote
				}
			}
		}
		if taken {
			server.Raise(act.StoreAnswerInTx(ctx, tx, answer))
		}
		if adminCommand != nil {
			// a refusal is the command's answer too, which a retry repeats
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
