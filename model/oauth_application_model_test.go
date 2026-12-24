//go:build sidecar_pending

package model

// The ends of a team's applications that no removal route makes (oauth_application_model.go): the config log's
// MemberRevoke, and the team's deletion. The route's own removal is controller's network_member_remove_applications_test.go.

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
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
		ended := func(networkId server.Id, userId server.Id) bool {
			ended, err := OauthApplicationEnded(ctx, networkId, userId, testOauthApplicationClientId, server.NowUtc())
			connect.AssertEqual(t, err, nil)
			return ended
		}

		// a network's own person keeps what it approved when the network becomes a team, as its first Owner
		network := newTestConvertNetwork(t, ctx, "apps-revoke")
		testHoldOauthApplication(ctx, network.networkId, network.userId)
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
		connect.AssertEqual(t, ended(network.networkId, network.userId), true)
		connect.AssertEqual(t, testOauthApproverStands(ctx, network.networkId, network.userId), false)

		deleted := newTestConvertNetwork(t, ctx, "apps-deleted")
		deleted.convert(t, ctx, testNetworkTeams(server.NowUtc))
		testHoldOauthApplication(ctx, deleted.networkId, deleted.userId)
		if removed, _ := RemoveNetwork(ctx, deleted.networkId, nil); !removed {
			t.Fatal("the team was not deleted")
		}
		connect.AssertEqual(t, held(deleted.networkId, deleted.userId), 0)
		connect.AssertEqual(t, ended(deleted.networkId, deleted.userId), true)
	})
}
