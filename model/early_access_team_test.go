//go:build sidecar_pending

// MG6 gives teams a synthetic owner and separately authenticated members.
package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A team can request and receive a place through a real Owner. A pending,
// expired or demoted member cannot qualify it for either admission path.
func TestEarlyAccessTeamDrawUsesLiveOwners(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		_, _, _, client := testTeamPersonalNetwork(t, ctx, "team-one-owner")
		team := createTestTeam(t, testNetworkTeams(server.NowUtc), client, testTeamName("team-one"))
		program, now, _ := earlyAccessDrawFixture(t, EarlyAccessModeOn, 1, 0, 2, 0)
		earlyAccessTestRequest(t, *team.NetworkId, program, now.Add(-time.Hour))
		check := func(role NetworkMemberRole, pending bool, deadline *time.Time, want int) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, "UPDATE network_member SET role=$2,pending=$3,reauth_deadline=$4 WHERE member_id=$1", *team.MemberId, role, pending, deadline))
			})
			run, err := ReviewEarlyAccessDay(ctx, program, now, "")
			if err != nil || run.Fifo != want {
				t.Fatalf("role %s pending %t deadline %v: draw %+v, %v", role, pending, deadline, run, err)
			}
		}
		check(NetworkMemberRoleOwner, true, nil, 0)
		check(NetworkMemberRoleMember, false, nil, 0)
		check(NetworkMemberRoleOwner, false, &now, 0)
		valid := now.Add(time.Hour)
		check(NetworkMemberRoleOwner, false, &valid, 1)
		run, err := AdmitEarlyAccessDay(ctx, program, now)
		if err != nil || run.Fifo != 1 || !GetNetworkEarlyAccess(ctx, *team.NetworkId, program).Admitted() {
			t.Fatalf("team draw %+v, %v", run, err)
		}
	})
}
