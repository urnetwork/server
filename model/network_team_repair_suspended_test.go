//go:build sidecar_pending

package model

import (
	"slices"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// The last Owner whom the provider ended is suspended, and gets no repair of the
// provider that did it: none is given, and one given before reads and changes
// nothing, spends nothing and tells nobody anything. Brought back, they have it
// again. An Owner suspended by a person has none either, and doesn't count as
// another Owner who can sign in.
func TestATeamsRepairIsNotForASuspendedOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newIdpChangeFixture(t)
		ctx, now := self.ctx, server.NowUtc()
		repairs := testNetworkTeamRepairs(&now)
		ownerUserId := self.owner.ByJwt.UserId
		ownerMemberId := GetNetworkMemberOfUser(ctx, self.networkId, ownerUserId).MemberId
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = true WHERE network_id = $1`, self.networkId))
		})
		give := func(userId server.Id) *NetworkTeamRepair {
			t.Helper()
			repair, err := repairs.give(ctx, self.networkId, userId)
			if err != nil {
				t.Fatal(err)
			}
			return repair
		}
		repair := give(ownerUserId)
		if repair == nil {
			t.Fatal("the Owner was given no repair")
		}
		run := func(action string) *NetworkTeamRepairResult {
			t.Helper()
			args := &NetworkTeamRepairArgs{Token: repair.Token, Action: action}
			switch action {
			case NetworkTeamRepairSecret:
				args.IdpId, args.ClientSecret = &self.first.IdpId, "renewed"
			case NetworkTeamRepairRemove:
				args.IdpId = &self.first.IdpId
			}
			result, err := repairs.repair(args, ctx)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		all := []string{NetworkTeamRepairSecret, NetworkTeamRepairRemove, NetworkTeamRepairNotRequire}

		for name, waits := range map[string]bool{"the provider": true, "a person": false} {
			suspendTestMember(t, ctx, self.networkId, ownerMemberId, waits)
			before := self.actions()
			if give(ownerUserId) != nil {
				t.Errorf("an Owner whom %s suspended was given a repair", name)
			}
			for _, action := range append([]string{NetworkTeamRepairRead}, all...) {
				if result := run(action); result.Error == nil || result.Error.Code != NetworkTeamRepairErrorExpired || result.Idp != nil || len(result.Open) != 0 {
					t.Errorf("suspended by %s, their earlier repair's %s: %+v", name, action, result)
				}
			}
			secret, err := GetNetworkIdp(ctx, self.first.IdpId).ClientSecret()
			if err != nil || secret != "first-secret" || !GetNetworkTeam(ctx, self.networkId).SsoRequired || !slices.Equal(self.actions(), before) || self.isIn(ownerUserId) {
				t.Fatalf("suspended by %s, their repair changed something: %v", name, err)
			}
			restoreTestMember(t, ctx, self.networkId, ownerMemberId, false)
			if read := run(NetworkTeamRepairRead); read.Error != nil || !slices.Equal(read.Open, all) || len(read.Done) != 0 {
				t.Fatalf("brought back after %s: %+v", name, read)
			}
		}

		otherUserId, otherMemberId, _ := self.person(t, NetworkMemberRoleOwner)
		self.signIn(self.first, otherUserId, now)
		connect.AssertEqual(t, run(NetworkTeamRepairRead).Open, []string{NetworkTeamRepairSecret})
		suspendTestMember(t, ctx, self.networkId, otherMemberId, true)
		connect.AssertEqual(t, run(NetworkTeamRepairRead).Open, all)
	})
}
