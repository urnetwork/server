//go:build sidecar_pending

package model

// The ways a member leaves a team, and the charges it let the team pay for at the TLS edge
// (tls_charge_grant_model.go's left): the config log's MemberRevoke, the team's deletion and the member's account
// deletion each end them, and a new role ends none. The route's own removal is controller's
// network_member_remove_charges_test.go, and a sign-in beside a removal is oauth's charge_grant_team_test.go.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// A grant of the user's on the network's balance, at a site of a network of its own, with the sign-in there remembered.
func testHoldChargeGrant(ctx context.Context, networkId server.Id, userId server.Id) (grantId server.Id, origin string) {
	return testHoldChargeGrantAt(ctx, networkId, userId, server.NewId())
}

// The same at a new site of the endpoint network's.
func testHoldChargeGrantAt(ctx context.Context, networkId server.Id, userId server.Id, endpointNetworkId server.Id) (grantId server.Id, origin string) {
	host := server.NewId().String() + ".example.user.example"
	origin = TlsChargeGrantOrigin(host, 443)
	server.Tx(ctx, func(tx server.PgTx) {
		now := LockTlsSignInInTx(ctx, tx, userId, origin)
		if HoldTlsChargePayerInTx(ctx, tx, networkId, userId, endpointNetworkId, now) != TlsChargePayerStands {
			panic("the network does not pay for the user")
		}
		issued := false
		grantId, issued = IssueTlsChargeGrantInTx(ctx, tx, &TlsChargeGrant{
			GrantId: server.NewId(), VisitorUserId: userId, VisitorNetworkId: networkId, EndpointNetworkId: endpointNetworkId, Host: host, Port: 443,
			VisitorPays: sidecar.TlsChargeVisitorPaysRequired, RenewTime: now, ExpireTime: now.Add(30 * 24 * time.Hour),
		}, now)
		if !issued {
			panic("the grant was not issued")
		}
		UpsertTlsSignInInTx(ctx, tx, &TlsSignIn{UserId: userId, NetworkId: networkId, Origin: origin, LastTime: now, AcceptCharge: true})
	}, server.TxReadCommitted)
	return
}

func TestEveryWayOutOfATeamEndsItsCharges(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		check := func(name string, networkId server.Id, userId server.Id, grantId server.Id, origin string, ended bool) {
			t.Helper()
			revoked, marked := false, false
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT revoke_time IS NOT NULL FROM network_tls_charge_grant WHERE grant_id = $1`, grantId).Scan(&revoked))
			})
			server.Redis(ctx, func(r server.RedisClient) {
				count, err := r.Exists(ctx, sidecar.TlsChargeRevokedKey(sidecar.Id(grantId))).Result()
				server.Raise(err)
				marked = count == 1
			})
			remembered := GetTlsSignIn(ctx, userId, origin)
			if revoked != ended || marked != ended || remembered == nil || remembered.AcceptCharge == ended {
				t.Errorf("%s: revoked %t, marked %t, remembered %+v", name, revoked, marked, remembered)
			}
			stands := false
			server.Tx(ctx, func(tx server.PgTx) {
				stands = HoldTlsChargePayerInTx(ctx, tx, networkId, userId, server.NewId(), server.NowUtc()) == TlsChargePayerStands
			})
			if stands == ended {
				t.Errorf("%s: the network pays for the user: %t", name, stands)
			}
		}

		// the network's own person, the team's first Owner once it converted; its membership has the user's id
		network := newTestConvertNetwork(t, ctx, "charges")
		grantId, origin := testHoldChargeGrant(ctx, network.networkId, network.userId)
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		check("converted", network.networkId, network.userId, grantId, origin, false)

		// any role lets the team pay for its own traffic, so a new role takes nothing away
		userId, personalNetworkId, memberId := testLeaveJoin(t, ctx, network.networkId, "charges-member", NetworkMemberRoleOwner)
		memberGrantId, memberOrigin := testHoldChargeGrant(ctx, network.networkId, userId)
		ownGrantId, ownOrigin := testHoldChargeGrant(ctx, personalNetworkId, userId)
		for _, role := range []NetworkMemberRole{NetworkMemberRoleAuditor, NetworkMemberRoleOwner} {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, memberId, string(role)))
			})
			check("as "+string(role), network.networkId, userId, memberGrantId, memberOrigin, false)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			targetId := network.userId
			server.Raise(removeConfigMemberInTx(ctx, tx, network.networkId, network.userId, server.NowUtc(), &AdminEvent{
				NetworkId: network.networkId, ActorKind: AdminEventActorSystem, Action: AdminEventActionMemberRemove,
				TargetKind: AdminEventTargetMember, TargetId: &targetId, Result: AdminEventResultOk,
			}))
		})
		check("a MemberRevoke", network.networkId, network.userId, grantId, origin, true)
		check("another member", network.networkId, userId, memberGrantId, memberOrigin, false)

		// the member's account, which goes with the network it owns; another Owner keeps the team
		testLeaveJoin(t, ctx, network.networkId, "charges-owner", NetworkMemberRoleOwner)
		if removed, _ := RemoveNetwork(ctx, personalNetworkId, &userId); !removed {
			t.Fatal("the member's account was not deleted")
		}
		check("the member's account deleted", network.networkId, userId, memberGrantId, memberOrigin, true)
		connect.AssertEqual(t, ownGrantId != memberGrantId && ownOrigin != memberOrigin, true)

		deleted := newTestConvertNetwork(t, ctx, "charges-deleted")
		deleted.convert(t, ctx, testNetworkTeams(server.NowUtc))
		deletedUserId, deletedPersonalNetworkId, _ := testLeaveJoin(t, ctx, deleted.networkId, "charges-deleted-member", NetworkMemberRoleMember)
		deletedGrantId, deletedOrigin := testHoldChargeGrant(ctx, deleted.networkId, deletedUserId)
		keptGrantId, keptOrigin := testHoldChargeGrant(ctx, deletedPersonalNetworkId, deletedUserId)
		if removed, _ := RemoveNetwork(ctx, deleted.networkId, nil); !removed {
			t.Fatal("the team was not deleted")
		}
		check("the team deleted", deleted.networkId, deletedUserId, deletedGrantId, deletedOrigin, true)
		check("its member's own network", deletedPersonalNetworkId, deletedUserId, keptGrantId, keptOrigin, false)
	})
}

// A mark that could not follow the commit is set by the chain's pass, so what is owed is never lost.
func TestAnEndedMembershipsMissingMarkComesWithThePass(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "charges-pass")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		userId, _, memberId := testLeaveJoin(t, ctx, network.networkId, "charges-pass-member", NetworkMemberRoleMember)
		grantId, _ := testHoldChargeGrant(ctx, network.networkId, userId)
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, endNetworkMemberChargeGrantsInTx(ctx, tx, network.networkId, userId, memberId), int64(1))
		})
		key := sidecar.TlsChargeRevokedKey(sidecar.Id(grantId))
		server.Redis(ctx, func(r server.RedisClient) {
			// as if Redis had not taken it
			count, err := r.Del(ctx, key).Result()
			server.Raise(err)
			connect.AssertEqual(t, count, int64(1))
		})
		remarkedCount, more := RemarkRevokedTlsChargeGrants(ctx, server.NowUtc())
		connect.AssertEqual(t, remarkedCount, int64(1))
		connect.AssertEqual(t, more, false)
		server.Redis(ctx, func(r server.RedisClient) {
			count, err := r.Exists(ctx, key).Result()
			server.Raise(err)
			connect.AssertEqual(t, count, int64(1))
		})
	})
}
