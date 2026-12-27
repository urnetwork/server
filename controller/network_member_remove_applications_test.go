//go:build sidecar_pending

package controller

// A member's removal and the applications the member approved for the team (network_member_deny_model.go's
// applications row): an application acts for the team as its approver, so it ends with the membership.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// A person with an account of its own who is an Admin of the fixture's team, an application it approved for the team,
// and one it approved for its own network.
func (self *memberRemoveFixture) addApprovingAdmin(t testing.TB, label string) (member *model.NetworkMember, teamGrant *oauth.Testing_Grant, ownGrant *oauth.Testing_Grant) {
	t.Helper()
	personalNetworkId, userId, _ := testSwitchPersonalNetwork(t, self.ctx, label)
	server.Tx(self.ctx, func(tx server.PgTx) {
		var err error
		member, err = model.AddNetworkMemberInTx(self.ctx, tx, &model.AddNetworkMemberArgs{
			NetworkId: self.teamNetworkId,
			UserId:    userId,
			Role:      model.NetworkMemberRoleAdmin,
		})
		server.Raise(err)
	})
	teamGrant, err := oauth.Testing_CreateGrant(self.ctx, userId, self.teamNetworkId, server.NowUtc())
	connect.AssertEqual(t, err, nil)
	ownGrant, err = oauth.Testing_CreateGrant(self.ctx, userId, personalNetworkId, server.NowUtc())
	connect.AssertEqual(t, err, nil)
	// both work before the removal, so what refuses one after is the removal
	connect.AssertEqual(t, teamGrant.Testing_Refresh(self.ctx), nil)
	connect.AssertEqual(t, ownGrant.Testing_Refresh(self.ctx), nil)
	return
}

func (self *memberRemoveFixture) removeMember(t testing.TB, member *model.NetworkMember) *RemoveNetworkMemberResult {
	t.Helper()
	result, err := self.removals.remove(signedRemoval(t, member.MemberId, self.sessions[model.NetworkMemberRoleOwner]), self.sessions[model.NetworkMemberRoleOwner])
	connect.AssertEqual(t, err, nil)
	if result.Error != nil {
		t.Fatalf("the removal: %+v", result.Error)
	}
	return result
}

// Whether an access token the application was issued before now, for the network, is refused.
func applicationTokenEnded(t testing.TB, ctx context.Context, networkId server.Id, userId server.Id, clientId string) bool {
	t.Helper()
	ended, err := model.OauthApplicationEnded(ctx, networkId, userId, clientId, server.NowUtc().Add(-time.Second))
	connect.AssertEqual(t, err, nil)
	return ended
}

// A removed member's application gets no further token for the team, by the refresh token it holds or by the code it has
// not exchanged yet, and the access tokens it has are refused. What the same person approved for its own network stays.
func TestMemberRemoveEndsTheMembersApplications(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newMemberRemoveFixture(t, "remove-apps")
		member, teamGrant, ownGrant := self.addApprovingAdmin(t, "remove-apps-admin")
		connect.AssertEqual(t, applicationTokenEnded(t, self.ctx, self.teamNetworkId, member.UserId, teamGrant.ClientId), false)

		result := self.removeMember(t, member)
		connect.AssertEqual(t, result.EndedApplicationCount, int64(1))

		if err := teamGrant.Testing_Refresh(self.ctx); err == nil {
			t.Error("a removed member's application renewed its access to the team")
		}
		if err := teamGrant.Testing_RedeemPendingCode(self.ctx); err == nil {
			t.Error("a removed member's application redeemed a code for the team")
		}
		connect.AssertEqual(t, applicationTokenEnded(t, self.ctx, self.teamNetworkId, member.UserId, teamGrant.ClientId), true)

		connect.AssertEqual(t, ownGrant.Testing_Refresh(self.ctx), nil)
		connect.AssertEqual(t, ownGrant.Testing_Remembered(self.ctx), true)

		// a member that approved nothing has nothing to count
		result = self.removeMember(t, self.members[model.NetworkMemberRoleMember])
		connect.AssertEqual(t, result.EndedApplicationCount, int64(0))
	})
}

// The mark is owed with the removal: where the process ends between the two, the task sets it.
func TestMemberRemoveOwesItsApplicationsMark(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newMemberRemoveFixture(t, "remove-mark")
		member, teamGrant, _ := self.addApprovingAdmin(t, "remove-mark-admin")
		model.Testing_OauthApplicationsEndSkipPostCommit = func() bool { return true }
		defer func() { model.Testing_OauthApplicationsEndSkipPostCommit = nil }()

		self.removeMember(t, member)
		connect.AssertEqual(t, applicationTokenEnded(t, self.ctx, self.teamNetworkId, member.UserId, teamGrant.ClientId), false)

		owed := 0
		for _, pending := range task.GetTasks(self.ctx, task.ListPendingTasks(self.ctx)...) {
			if !strings.HasSuffix(pending.FunctionName, "MarkOauthApplicationsEnd") {
				continue
			}
			args := &model.MarkOauthApplicationsEndArgs{}
			server.Raise(json.Unmarshal([]byte(pending.ArgsJson), args))
			if args.End.UserId != member.UserId {
				continue
			}
			owed += 1
			_, err := model.MarkOauthApplicationsEnd(args, session.NewLocalClientSession(self.ctx, "", nil))
			connect.AssertEqual(t, err, nil)
		}
		connect.AssertEqual(t, owed, 1)
		connect.AssertEqual(t, applicationTokenEnded(t, self.ctx, self.teamNetworkId, member.UserId, teamGrant.ClientId), true)
	})
}
