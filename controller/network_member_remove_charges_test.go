//go:build sidecar_pending

package controller

// A member's removal and what the member let the team pay for (network_member_deny_model.go's payments row): a site at
// the TLS edge where it signed in for the team charges the team's balance under a charge grant (§13.7), which ends with
// the membership.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A visitor's grant at one site, as the sign-in there writes it, with the sign-in remembered as consenting to pay.
func testAddChargeGrant(ctx context.Context, userId server.Id, networkId server.Id, host string) (grantId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		now := model.LockTlsSignInInTx(ctx, tx, userId, "https://"+host)
		issued := false
		grantId, issued = model.IssueTlsChargeGrantInTx(ctx, tx, &model.TlsChargeGrant{
			GrantId:           server.NewId(),
			VisitorUserId:     userId,
			VisitorNetworkId:  networkId,
			EndpointNetworkId: server.NewId(),
			Host:              host,
			Port:              443,
			VisitorPays:       sidecar.TlsChargeVisitorPaysAsk,
			RenewTime:         now,
			ExpireTime:        now.Add(30 * 24 * time.Hour),
		}, now)
		if !issued {
			panic("the grant was not issued")
		}
		model.UpsertTlsSignInInTx(ctx, tx, &model.TlsSignIn{UserId: userId, NetworkId: networkId, Origin: "https://" + host, LastTime: now, AcceptCharge: true})
	}, server.TxReadCommitted)
	return
}

// Whether the grant's row is revoked, and whether Redis holds the mark that stops tlsedge from taking its token.
func testChargeGrantEnded(ctx context.Context, grantId server.Id) (revoked bool, marked bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT revoke_time IS NOT NULL FROM network_tls_charge_grant WHERE grant_id = $1`, grantId).Scan(&revoked))
	})
	server.Redis(ctx, func(r server.RedisClient) {
		count, err := r.Exists(ctx, sidecar.TlsChargeRevokedKey(sidecar.Id(grantId))).Result()
		server.Raise(err)
		marked = count == 1
	})
	return
}

// A removed member spends nothing more of the team's: what it let the team pay for ends, and nothing it pays for itself
// or for another team, nor what another member let this team pay for.
func TestMemberRemoveEndsWhatTheTeamPaysForTheMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newMemberRemoveFixture(t, "remove-charges")
		member, other := self.members[model.NetworkMemberRoleMember], self.members[model.NetworkMemberRoleAuditor]
		first := testAddChargeGrant(self.ctx, member.UserId, self.teamNetworkId, "shop.example.user.example")
		second := testAddChargeGrant(self.ctx, member.UserId, self.teamNetworkId, "news.example.user.example")
		kept := map[string]server.Id{
			"its own network's":      testAddChargeGrant(self.ctx, member.UserId, server.NewId(), "own.example.user.example"),
			"another member's grant": testAddChargeGrant(self.ctx, other.UserId, self.teamNetworkId, "shop.example.user.example"),
		}

		result, err := self.removals.remove(signedRemoval(t, member.MemberId, self.sessions[model.NetworkMemberRoleOwner]), self.sessions[model.NetworkMemberRoleOwner])
		connect.AssertEqual(t, err, nil)
		if result.Error != nil {
			t.Fatalf("the removal: %+v", result.Error)
		}

		for _, grantId := range []server.Id{first, second} {
			revoked, marked := testChargeGrantEnded(self.ctx, grantId)
			if !revoked || !marked {
				t.Errorf("the team still pays for a removed member: revoked %t, marked %t", revoked, marked)
			}
		}
		for whose, grantId := range kept {
			if revoked, marked := testChargeGrantEnded(self.ctx, grantId); revoked || marked {
				t.Errorf("%s ended too: revoked %t, marked %t", whose, revoked, marked)
			}
		}
	})
}
