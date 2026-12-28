//go:build sidecar_pending

package session

import (
	"testing"

	"github.com/urnetwork/server"
)

// Signing out of a team, whose network has an admin account of its own that no member is: a member's own session ends, for the
// Owner as for anybody, and takes nothing of the team's quota. Another's session stays.
func TestTeamMemberEndsTheirOwnSession(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := newTestMemberTeam(t, ctx).networkId
		join := func(role string) *ClientSession {
			userId, memberId, sessionId := server.NewId(), server.NewId(), server.NewId()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_user(user_id,user_name,auth_type,verified) VALUES($1,'session-member','password',true)`, userId))
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_member(member_id,network_id,user_id,role,pending) VALUES($1,$2,$3,$4,false)`, memberId, networkId, userId, role))
			})
			claims := NewByJwt(networkId, userId, "session-member", false, false)
			claims.MemberId, claims.SessionId = &memberId, &sessionId
			if _, err := RegisterNetworkSession(ctx, claims, "password", nil, false, server.NowUtc()); err != nil {
				t.Fatal(err)
			}
			actor := NewLocalClientSession(ctx, "192.0.2.1:1", claims)
			t.Cleanup(actor.Cancel)
			return actor
		}
		member, owner, colleague := join("member"), join("owner"), join("member")
		if result, err := RevokeNetworkSession(&RevokeSessionArgs{SessionId: *colleague.ByJwt.SessionId, OperationId: server.NewId()}, member); err != nil || result.State != "cancelled" {
			t.Fatalf("a colleague's session: %+v, %v", result, err)
		}
		for role, actor := range map[string]*ClientSession{"member": member, "owner": owner} {
			result, err := RevokeNetworkSession(&RevokeSessionArgs{SessionId: *actor.ByJwt.SessionId, OperationId: server.NewId()}, actor)
			if err != nil || result.State != "enforced" {
				t.Fatalf("the %s's sign-out: %+v, %v", role, result, err)
			}
			if err := CheckSession(ctx, networkId, *actor.ByJwt.SessionId); err == nil {
				t.Fatalf("the %s's session stands after their sign-out", role)
			}
		}
		if err := CheckSession(ctx, networkId, *colleague.ByJwt.SessionId); err != nil {
			t.Fatalf("a colleague's session ended: %v", err)
		}
		count := -1
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_session_operation WHERE network_id=$1 AND quota_reserved`, networkId).Scan(&count))
		})
		if count != 0 {
			t.Fatalf("%d sign-outs count for the team's quota", count)
		}
	})
}
