//go:build sidecar_pending

package oauth

// Against the database and Redis: the applications of a team (application.go), whose tables need MG6. Its Owners and
// Admins see and end every member's, and an approver that lost its right keeps none.

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A team, its Owner, and a member of each role that approved an application for it. The two that may not approve one
// did so while they were Admins.
type applicationTeam struct {
	networkId server.Id
	users     map[model.NetworkMemberRole]*AuthorizingUser
	members   map[model.NetworkMemberRole]*model.NetworkMember
	clients   map[model.NetworkMemberRole]*Client
	held      map[model.NetworkMemberRole]*TokenResponse
}

func newApplicationTeam(t testing.TB, ctx context.Context) *applicationTeam {
	t.Helper()
	_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
	t.Cleanup(restore)
	owner := testAuthorizingUser(t, ctx)
	created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{
		NetworkName: "apps-team-" + strings.ReplaceAll(server.NewId().String(), "-", "")[24:32],
	}, testApplicationSession(ctx, owner, nil))
	if err != nil || created.Error != nil || created.NetworkId == nil {
		t.Fatalf("team-create: %v %+v", err, created)
	}
	self := &applicationTeam{
		networkId: *created.NetworkId,
		users:     map[model.NetworkMemberRole]*AuthorizingUser{model.NetworkMemberRoleOwner: owner},
		members:   map[model.NetworkMemberRole]*model.NetworkMember{},
		clients:   map[model.NetworkMemberRole]*Client{},
		held:      map[model.NetworkMemberRole]*TokenResponse{},
	}
	owner.NetworkId = self.networkId
	self.members[model.NetworkMemberRoleOwner] = model.GetNetworkMemberOfUser(ctx, self.networkId, owner.UserId)
	for _, role := range []model.NetworkMemberRole{model.NetworkMemberRoleAdmin, model.NetworkMemberRoleAuditor, model.NetworkMemberRoleMember} {
		user := testAuthorizingUser(t, ctx)
		user.NetworkId = self.networkId
		self.users[role] = user
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			self.members[role], err = model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: self.networkId, UserId: user.UserId, Role: model.NetworkMemberRoleAdmin})
			server.Raise(err)
		})
	}
	for role, user := range self.users {
		self.clients[role] = createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		self.held[role] = testConnectApplication(t, ctx, self.clients[role], user)
	}
	for _, role := range []model.NetworkMemberRole{model.NetworkMemberRoleAuditor, model.NetworkMemberRoleMember} {
		self.setRole(ctx, role, role)
	}
	return self
}

// Gives the member the fixture names by its role a role, as the config log's mirror does.
func (self *applicationTeam) setRole(ctx context.Context, of model.NetworkMemberRole, role model.NetworkMemberRole) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, self.members[of].MemberId, string(role)))
	})
}

func (self *applicationTeam) session(ctx context.Context, role model.NetworkMemberRole) *session.ClientSession {
	memberId := self.members[role].MemberId
	return testApplicationSession(ctx, self.users[role], &memberId)
}

// An Owner and an Admin see every member's applications and who approved each; everybody else sees its own.
func TestApplicationsOfATeamNameTheirApprover(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		self := newApplicationTeam(t, ctx)
		for _, role := range []model.NetworkMemberRole{model.NetworkMemberRoleOwner, model.NetworkMemberRoleAdmin} {
			listed, err := GetApplications(self.session(ctx, role))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, listed.AllMembers, true)
			connect.AssertEqual(t, len(listed.Applications), 4)
			for _, application := range listed.Applications {
				for approverRole, client := range self.clients {
					if client.ClientId == application.ClientId {
						connect.AssertEqual(t, application.UserId, self.users[approverRole].UserId)
						connect.AssertEqual(t, *application.MemberId, self.members[approverRole].MemberId)
						connect.AssertEqual(t, application.Own, approverRole == role)
						connect.AssertEqual(t, application.RenewTime != nil, true)
					}
				}
			}
		}
		for _, role := range []model.NetworkMemberRole{model.NetworkMemberRoleAuditor, model.NetworkMemberRoleMember} {
			listed, err := GetApplications(self.session(ctx, role))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, listed.AllMembers, false)
			connect.AssertEqual(t, len(listed.Applications), 1)
			connect.AssertEqual(t, listed.Applications[0].ClientId, self.clients[role].ClientId)
			connect.AssertEqual(t, listed.Applications[0].Own, true)
		}
	})
}

// An Admin ends another member's application, which the network's admin events record; a plain member ends only its
// own, and that though it may approve none by now.
func TestRevokeApplicationOfAnotherMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		self := newApplicationTeam(t, ctx)
		endEvents := func() (events []*model.NetworkAdminEvent) {
			for _, event := range model.GetNetworkAdminEvents(ctx, self.networkId, 0, 100) {
				if event.Action == model.AdminEventActionApplicationEnd {
					events = append(events, event)
				}
			}
			return
		}
		owner, member := self.users[model.NetworkMemberRoleOwner], self.users[model.NetworkMemberRoleMember]

		_, err := RevokeApplication(&RevokeApplicationArgs{ClientId: self.clients[model.NetworkMemberRoleOwner].ClientId, UserId: &owner.UserId}, self.session(ctx, model.NetworkMemberRoleMember))
		connect.AssertEqual(t, err != nil && strings.HasPrefix(err.Error(), "403 "), true)
		connect.AssertEqual(t, testStands(t, ctx, self.held[model.NetworkMemberRoleOwner].AccessToken), nil)

		result, err := RevokeApplication(&RevokeApplicationArgs{ClientId: self.clients[model.NetworkMemberRoleMember].ClientId}, self.session(ctx, model.NetworkMemberRoleMember))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, true)
		connect.AssertEqual(t, testStands(t, ctx, self.held[model.NetworkMemberRoleMember].AccessToken), ErrApplicationEnded)
		connect.AssertEqual(t, len(endEvents()), 0)

		result, err = RevokeApplication(&RevokeApplicationArgs{ClientId: self.clients[model.NetworkMemberRoleOwner].ClientId, UserId: &owner.UserId}, self.session(ctx, model.NetworkMemberRoleAdmin))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Ended, true)
		connect.AssertEqual(t, testStands(t, ctx, self.held[model.NetworkMemberRoleOwner].AccessToken), ErrApplicationEnded)
		events := endEvents()
		connect.AssertEqual(t, len(events), 1)
		connect.AssertEqual(t, *events[0].TargetId, self.members[model.NetworkMemberRoleOwner].MemberId)
		// one that ends nothing records nothing
		_, err = RevokeApplication(&RevokeApplicationArgs{ClientId: self.clients[model.NetworkMemberRoleMember].ClientId, UserId: &member.UserId}, self.session(ctx, model.NetworkMemberRoleAdmin))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(endEvents()), 1)
	})
}

// The second line, for what no end was told of: an approver that is no Owner or Admin any more, one that is no member
// any more, and one whose network is gone renew nothing, exchange no code and approve nothing.
func TestAnApproverThatLostItsRightKeepsNoApplication(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		installTestOauthSigner(t)
		self := newApplicationTeam(t, ctx)
		personal := testAuthorizingUser(t, ctx)
		personalClient := createTestClient(t, ctx, ApplicationTypeWeb, []string{testRedirectUri})
		personalHeld := testConnectApplication(t, ctx, personalClient, personal)

		check := func(name string, user *AuthorizingUser, client *Client, held *TokenResponse, lose func()) {
			request := testAuthorizationRequest(client, []string{ScopeOfflineAccess, ScopeMcpRead})
			pendingCode, err := Authorize(ctx, request, user)
			connect.AssertEqual(t, err, nil)
			renewed, err := testRenew(ctx, client, held.RefreshToken)
			connect.AssertEqual(t, err, nil)
			lose()
			if _, err := testRenew(ctx, client, renewed.RefreshToken); err == nil {
				t.Errorf("%s: the application renewed", name)
			}
			connect.AssertEqual(t, testOpenRefreshTokenCount(t, ctx, client.ClientId), 0)
			if _, err := ExchangeCode(ctx, testExchangeArgs(client, request, pendingCode)); err == nil {
				t.Errorf("%s: the application exchanged a code", name)
			}
			if _, err := Authorize(ctx, request, user); err == nil {
				t.Errorf("%s: approved an application", name)
			}
		}
		roleOf := func(role model.NetworkMemberRole) (*AuthorizingUser, *Client, *TokenResponse) {
			return self.users[role], self.clients[role], self.held[role]
		}
		user, client, held := roleOf(model.NetworkMemberRoleAdmin)
		check("a lost role", user, client, held, func() {
			self.setRole(ctx, model.NetworkMemberRoleAdmin, model.NetworkMemberRoleMember)
		})
		self.setRole(ctx, model.NetworkMemberRoleAuditor, model.NetworkMemberRoleAdmin)
		user, client, held = roleOf(model.NetworkMemberRoleAuditor)
		check("a membership gone by another way", user, client, held, func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_member WHERE member_id = $1`, self.members[model.NetworkMemberRoleAuditor].MemberId))
			})
		})
		check("a network that is gone", personal, personalClient, personalHeld, func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network WHERE network_id = $1`, personal.NetworkId))
			})
		})
	})
}
