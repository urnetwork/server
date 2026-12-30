package controller

// GET /account/removal-teams: what a person should know of their Teams before
// they delete their account (owner decision 1446). The deletion goes on either
// way. But where the Team's log still counts an Owner or Admin who is gone, and
// this person's signature is the last one their end needs, nobody can sign it
// any more once this person's account is deleted: the Team, its data and its
// members go on, while its admins and their number of signatures can't be
// changed any more. So whoever deletes their account is told which end still
// needs a signature, and can sign it before they go.
//
//	admins_unsigned  the ends to sign first, by member id
//	too_few_admins   nothing is owed: another Owner or Admin first, or a lower
//	                 number of signatures
//	log_unread       a Team whose log did not read, of which nothing is known
//	                 now
//
// The team's last Owner is not among them: that deletion is refused
// (network_remove_providers.go), and the answer's refusal says so beforehand. An
// app ends the person's sign-ins at other companies before it asks for the
// deletion, since nothing can end them after, and it asks here first, so that a
// refused deletion has ended none.
//
// The sign-in is the deletion's own (model.PrepareAccountRemoval), and one to a
// Team hears of that Team alone, since the Team's admins may have a hand in such
// a sign-in. The refusal names the Team that the deletion itself would name.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// One Team that would be left short.
type AccountRemovalTeam struct {
	NetworkId   server.Id `json:"network_id"`
	NetworkName string    `json:"network_name"`
	// admins_unsigned, too_few_admins or log_unread
	Code string `json:"code"`
	// admins_unsigned: whose ends the person can still sign
	UnsignedMemberIds []server.Id `json:"unsigned_member_ids,omitempty"`
}

type GetAccountRemovalTeamsResult struct {
	Teams []*AccountRemovalTeam `json:"teams"`
	// what POST /auth/network-delete would answer now, before it changes
	// anything: the caller is a Team's last Owner, or their sign-in is too old
	// for it. Left out where neither refuses it
	Refusal *NetworkRemoveResultError `json:"refusal,omitempty"`
}

func accountRemovalRefusal(clientSession *session.ClientSession, removal *model.AccountRemoval) *NetworkRemoveResultError {
	if clientSession.LimitedSignIn() {
		return &NetworkRemoveResultError{Code: session.SignInAgainCode, Message: session.SignInAgainMessage()}
	}
	if last := removal.LastOwnerTeam(clientSession.Ctx); last != nil {
		return networkRemoveLastTeamOwnerError(last).Error
	}
	return nil
}

func GetAccountRemovalTeams(clientSession *session.ClientSession) (*GetAccountRemovalTeamsResult, error) {
	return accountRemovalTeams(clientSession, model.GetNetworkAdminSignatures)
}

func accountRemovalTeams(
	clientSession *session.ClientSession,
	adminSignatures func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error),
) (*GetAccountRemovalTeamsResult, error) {
	removal := model.PrepareAccountRemoval(clientSession)
	if removal == nil {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Sign in to your account first.")
	}
	ctx := clientSession.Ctx
	result := &GetAccountRemovalTeamsResult{Teams: []*AccountRemovalTeam{}, Refusal: accountRemovalRefusal(clientSession, removal)}
	for _, membership := range removal.SigningMemberships(ctx) {
		member := membership.Member
		signatures, err := adminSignatures(ctx, member.NetworkId)
		if err != nil {
			glog.Warningf("[account]%s a removal's team: %v\n", member.NetworkId, err)
		}
		team := &AccountRemovalTeam{NetworkId: member.NetworkId, NetworkName: membership.NetworkName}
		server.Tx(ctx, func(tx server.PgTx) {
			left := model.NetworkAdminsLeftInTx(ctx, tx, member, signatures)
			team.Code, team.UnsignedMemberIds = left.Waits(member, signatures), nil
			switch {
			case team.Code == model.NetworkMemberEndAdminsUnsigned:
				team.UnsignedMemberIds = left.UnsignedMemberIds
			case team.Code == "" && left.Role != "" && err != nil:
				team.Code = RemoveNetworkMemberLogUnreadCode
			}
		})
		if team.Code != "" && team.Code != model.NetworkMemberEndLastOwner {
			result.Teams = append(result.Teams, team)
		}
	}
	return result, nil
}
