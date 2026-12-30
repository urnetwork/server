//go:build sidecar_pending

package model

// The ends of a team's applications that no removal route makes (oauth_application_model.go): the config log's
// MemberRevoke and its change of a role, and the team's deletion. The route's own removal is controller's network_member_remove_applications_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const testOauthApplicationClientId = "https://application.example/client.json"

// The application's approval and refresh token of the user for the network, as an approval and its exchange write them.
func testHoldOauthApplication(ctx context.Context, networkId server.Id, userId server.Id) {
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO oauth_consent (user_id, client_id, network_id, scope)
			VALUES ($1, $2, $3, 'offline_access mcp:read')`,
			userId, testOauthApplicationClientId, networkId,
		))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO oauth_refresh_token (token_hash, family_id, client_id, user_id, network_id, resource, scope, auth_time, create_time, expire_time)
			VALUES ($1, $2, $3, $4, $5, 'https://mcp.example', 'offline_access mcp:read', $6, $6, $6::timestamp + interval '90 days')`,
			server.NewId().Bytes(), server.NewId(), testOauthApplicationClientId, userId, networkId, now,
		))
	})
}

func testOauthApproverStands(ctx context.Context, networkId server.Id, userId server.Id) (stands bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		stands = OauthApproverStandsInTx(ctx, tx, networkId, userId)
	})
	return
}

func TestAnEndedMembershipEndsItsApplications(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		held := func(networkId server.Id, userId server.Id) int {
			return len(ListOauthApplications(ctx, networkId, []server.Id{userId}, server.NowUtc()))
		}
		// whether the token that the application was issued at issueTime is refused
		ended := func(networkId server.Id, userId server.Id, issueTime time.Time) bool {
			ended, err := OauthApplicationEnded(ctx, networkId, userId, testOauthApplicationClientId, issueTime)
			connect.AssertEqual(t, err, nil)
			return ended
		}

		// a network's own person keeps what it approved when the network becomes a team, as its first Owner
		network := newTestConvertNetwork(t, ctx, "apps-revoke")
		testHoldOauthApplication(ctx, network.networkId, network.userId)
		issueTime := server.NowUtc()
		connect.AssertEqual(t, testOauthApproverStands(ctx, network.networkId, network.userId), true)
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		connect.AssertEqual(t, testOauthApproverStands(ctx, network.networkId, network.userId), true)
		connect.AssertEqual(t, held(network.networkId, network.userId), 1)

		// a plain member may approve none
		memberUserId, _, _ := testLeaveJoin(t, ctx, network.networkId, "apps-revoke-member", NetworkMemberRoleMember)
		connect.AssertEqual(t, testOauthApproverStands(ctx, network.networkId, memberUserId), false)

		testLeaveJoin(t, ctx, network.networkId, "apps-revoke-owner", NetworkMemberRoleOwner)
		server.Tx(ctx, func(tx server.PgTx) {
			memberId := network.userId
			server.Raise(removeConfigMemberInTx(ctx, tx, network.networkId, network.userId, server.NowUtc(), &AdminEvent{
				NetworkId:  network.networkId,
				ActorKind:  AdminEventActorSystem,
				Action:     AdminEventActionMemberRemove,
				TargetKind: AdminEventTargetMember,
				TargetId:   &memberId,
				Result:     AdminEventResultOk,
			}))
		})
		connect.AssertEqual(t, held(network.networkId, network.userId), 0)
		connect.AssertEqual(t, ended(network.networkId, network.userId, issueTime), true)
		connect.AssertEqual(t, testOauthApproverStands(ctx, network.networkId, network.userId), false)

		deleted := newTestConvertNetwork(t, ctx, "apps-deleted")
		deleted.convert(t, ctx, testNetworkTeams(server.NowUtc))
		testHoldOauthApplication(ctx, deleted.networkId, deleted.userId)
		issueTime = server.NowUtc()
		if removed, _ := RemoveNetwork(ctx, deleted.networkId, nil); !removed {
			t.Fatal("the team was not deleted")
		}
		connect.AssertEqual(t, held(deleted.networkId, deleted.userId), 0)
		connect.AssertEqual(t, ended(deleted.networkId, deleted.userId, issueTime), true)
	})
}

// A member's end is asked before its transaction commits, and until then the approver still stands to an approval and an
// exchange beside it. Their token is refused too, though its second is later than the one the end was asked in, and the
// token of a later approval is taken.
func TestATokenIssuedBesideAMembersEndIsEnded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		issueTime := time.Time{}
		server.Tx(ctx, func(tx server.PgTx) {
			// the transaction waited three seconds past its end
			endNetworkMemberApplicationsInTx(ctx, tx, networkId, userId, server.NowUtc().Add(-3*time.Second))
			issueTime = server.NowUtc()
		})
		ended, err := OauthApplicationEnded(ctx, networkId, userId, testOauthApplicationClientId, issueTime)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, true)
		ended, err = OauthApplicationEnded(ctx, networkId, userId, testOauthApplicationClientId, server.NowUtc().Add(2*time.Second))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ended, false)
	})
}

// A member whose role in the log no longer lets it approve an application keeps none: the access token it had is
// refused from there on, not only its renewal. A change to a role that may approve one ends nothing, nor does another
// member's change, and what the person approved for another network stands.
func TestALostRoleEndsTheMembersApplications(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		teamId, _ := newTestSignInTeam(t, ctx, false)
		otherTeamId, _ := newTestSignInTeam(t, ctx, false)
		userId, besideUserId := server.NewId(), server.NewId()
		member := addTestSignInMember(t, ctx, teamId, userId, NetworkMemberRoleAdmin, false)
		beside := addTestSignInMember(t, ctx, teamId, besideUserId, NetworkMemberRoleOwner, false)
		addTestSignInMember(t, ctx, otherTeamId, userId, NetworkMemberRoleAdmin, false)
		testHoldOauthApplication(ctx, teamId, userId)
		testHoldOauthApplication(ctx, teamId, besideUserId)
		// a person's approval is remembered for one network, so the other's is its refresh token alone
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO oauth_refresh_token (token_hash, family_id, client_id, user_id, network_id, resource, scope, auth_time, create_time, expire_time)
				VALUES ($1, $2, $3, $4, $5, 'https://mcp.example', 'offline_access mcp:read', $6, $6, $6::timestamp + interval '90 days')`,
				server.NewId().Bytes(), server.NewId(), testOauthApplicationClientId, userId, otherTeamId, server.NowUtc(),
			))
		})
		issueTime := server.NowUtc()

		type held struct {
			networkId server.Id
			userId    server.Id
			stands    bool
		}
		check := func(name string, all ...held) {
			t.Helper()
			for _, one := range all {
				count := len(ListOauthApplications(ctx, one.networkId, []server.Id{one.userId}, server.NowUtc()))
				ended, err := OauthApplicationEnded(ctx, one.networkId, one.userId, testOauthApplicationClientId, issueTime)
				if err != nil || (count == 1) != one.stands || ended == one.stands {
					t.Errorf("%s: holds %d, the token issued before is ended %t, %v, want it to stand %t", name, count, ended, err, one.stands)
				}
			}
		}
		become := func(role bridge.MemberRole) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(mirrorConfigMemberAccessesInTx(ctx, tx, teamId, map[server.Id]configMemberAccess{
					member.MemberId: {role: role, roleSet: true},
					beside.MemberId: {role: bridge.MemberRole_MEMBER_ROLE_OWNER, roleSet: true},
				}))
			})
		}
		others := []held{{teamId, besideUserId, true}, {otherTeamId, userId, true}}
		check("before", append(others, held{teamId, userId, true})...)
		for _, role := range []bridge.MemberRole{bridge.MemberRole_MEMBER_ROLE_ADMIN, bridge.MemberRole_MEMBER_ROLE_OWNER, bridge.MemberRole_MEMBER_ROLE_ADMIN} {
			become(role)
		}
		check("a role that may approve one", append(others, held{teamId, userId, true})...)
		become(bridge.MemberRole_MEMBER_ROLE_MEMBER)
		check("a lost role", append(others, held{teamId, userId, false})...)
	})
}
