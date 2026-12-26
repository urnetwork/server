//go:build sidecar_pending

package model

import (
	"slices"
	"testing"

	"github.com/urnetwork/server"
)

// The signatures a change of the admins needs are the log's, read at its tip: an
// Owner and an Admin with their members' ids, nobody of another role, and an
// Admin the server ended for as long as no MemberRevoke landed. A team with no
// log yet answers none.
func TestNetworkAdminSignaturesAreTheLogs(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		team := newTagOwnerTeam(t)
		read := func() *NetworkAdminSignatures {
			signatures, err := GetNetworkAdminSignatures(team.ctx, team.networkId)
			if err != nil || signatures == nil {
				t.Fatalf("the signatures: %+v %v", signatures, err)
			}
			return signatures
		}

		// the creator is a Network admin, whose signature counts toward no change
		// of the admins
		if signatures := read(); signatures.Needed != 1 || !slices.Equal(signatures.MemberIds, []server.Id{team.owner.MemberId}) {
			t.Fatalf("with one Owner the log asks %+v", signatures)
		}

		team.setCreatorAdmin(t, true)
		both := read()
		if both.Needed != 1 || len(both.MemberIds) != 2 ||
			!slices.Contains(both.MemberIds, team.owner.MemberId) || !slices.Contains(both.MemberIds, team.creator.MemberId) {
			t.Fatalf("with an Owner and an Admin the log asks %+v", both)
		}

		// the server ends the Admin and the log hasn't heard of it
		denyTestMember(t, team.ctx, team.networkId, team.creator.MemberId, newTestMemberRemovalEvent(team.networkId, team.creator.MemberId))
		if signatures := read(); len(signatures.MemberIds) != 2 {
			t.Fatalf("an end nobody signed yet leaves %+v", signatures)
		}
		server.Tx(team.ctx, func(tx server.PgTx) {
			left := NetworkAdminsLeftInTx(team.ctx, tx, team.owner, read())
			if left.Role != NetworkMemberRoleOwner || left.OtherOwners != 0 || left.OtherSigners != 0 || len(left.UnsignedMemberIds) != 1 {
				t.Errorf("the Owner would leave %+v behind", left)
			}
		})

		// one signature is enough and the last Owner stays, so nothing is told
		if standing := GetNetworkAdminsStanding(team.ctx, team.networkId, read()); standing != NetworkAdminsStandingFine {
			t.Errorf("a team whose one Owner signs alone stands %q", standing)
		}

		if signatures, err := GetNetworkAdminSignatures(team.ctx, server.NewId()); err != nil || signatures != nil {
			t.Fatalf("a team with no log yet asks %+v (%v)", signatures, err)
		}
	})
}

// A role by its own right, network, IT or billing admin or auditor, signs for no
// change of the admins, as the log counts it.
func TestOnlyOwnersAndAdminsSignForAdmins(t *testing.T) {
	for role, signs := range map[NetworkMemberRole]bool{
		NetworkMemberRoleOwner:        true,
		NetworkMemberRoleAdmin:        true,
		NetworkMemberRoleNetworkAdmin: false,
		NetworkMemberRoleMember:       false,
		"":                            false,
	} {
		if role.SignsForAdmins() != signs {
			t.Errorf("%q signs for the admins: %t", role, !signs)
		}
	}
}
