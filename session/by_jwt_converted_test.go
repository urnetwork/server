//go:build sidecar_pending

package session

// A credential minted before its network converted into a team in place (owner
// decision 854; team-create-in-place), on Postgres with MG6: it names the
// person and no member, and the state check takes it as the first Owner's
// membership, whose member_id is the person's user id, and as nothing else.

import (
	"errors"
	"testing"

	"github.com/urnetwork/server"
)

// The state check adopts a network credential and a client credential naming
// no member in a team whose membership of their user keeps the user's id as its
// member_id, each naming that member once it passes; it adopts none where the
// user's membership has a member_id of its own, as every join has, nor one of a
// pending membership, and refuses them as before, the credential still naming
// no member.
func TestConvertedOwnersCredentialIsItsMembershipsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		team := newTestMemberTeam(t, ctx)
		ownerUserId, _ := newTestMemberUser(t, ctx)
		clientId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			// the conversion's membership: the person's own id
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_member(member_id,network_id,user_id,role) VALUES($1,$2,$1,'owner')`, ownerUserId, team.networkId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client(client_id,network_id,device_id,description,create_time,auth_time,active) VALUES($1,$2,$3,'synthetic',$4,$4,true)`, clientId, team.networkId, team.deviceId, server.NowUtc()))
		})

		network := NewByJwt(team.networkId, ownerUserId, "team", false, false)
		client := NewByJwt(team.networkId, ownerUserId, "team", false, false).Client(team.deviceId, clientId)
		for _, credential := range []*ByJwt{network, client} {
			if err := ValidateByJwtState(ctx, credential, false); err != nil {
				t.Fatalf("the converted owner's credential: %v", err)
			}
			if credential.MemberId == nil || *credential.MemberId != ownerUserId {
				t.Fatalf("the adopted credential names member %v", credential.MemberId)
			}
			// and as that member it passes again
			if err := ValidateByJwtState(ctx, credential, false); err != nil {
				t.Fatalf("the adopted credential: %v", err)
			}
		}

		// a member that joined has a member_id of its own: its user's credential
		// naming no member is no one's
		memberUserId, _ := newTestMemberUser(t, ctx)
		team.join(t, ctx, memberUserId, false, nil)
		joined := NewByJwt(team.networkId, memberUserId, "team", false, false)
		if err := ValidateByJwtState(ctx, joined, false); !errors.Is(err, ErrByJwtInactive) || joined.MemberId != nil {
			t.Fatalf("a joined member's credential naming no member: %v, member %v", err, joined.MemberId)
		}

		// a pending conversion membership reaches nothing
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET pending = true WHERE member_id = $1`, ownerUserId))
		})
		pending := NewByJwt(team.networkId, ownerUserId, "team", false, false)
		if err := ValidateByJwtState(ctx, pending, false); !errors.Is(err, ErrByJwtInactive) || pending.MemberId != nil {
			t.Fatalf("a pending membership's credential: %v, member %v", err, pending.MemberId)
		}
	})
}
