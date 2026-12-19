//go:build sidecar_pending

// A live member can delete their own account while signed in to the Team.
// Both billing targets carry synthetic renewals to catch a mistaken switch.
package controller

import (
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The original handler refused this caller because the Team's synthetic
// owner of record is a different user. Only the personal store may be used.
func TestNetworkRemoveTeamMemberDeletesOnlyTheirAccount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		owner := newLastOwnerRoutePerson(t, ctx, "keep-owner")
		member := newLastOwnerRoutePerson(t, ctx, "delete-person")
		teamId, teamName := owner.createTeam(t, "keep-team")
		member.join(t, ctx, teamId, teamName, model.NetworkMemberRoleMember)
		otherId, otherName := owner.createTeam(t, "also-keep")
		other := &lastOwnerRoutePerson{userId: member.userId}
		other.join(t, ctx, otherId, otherName, model.NetworkMemberRoleAuditor)

		stripe := newNetworkRemoveStripeFake(t)
		now := server.NowUtc()
		addNetworkRemoveStripeRenewal(t, ctx, teamId, "in_synthetic_keep", now.Add(-time.Hour), now.Add(time.Hour))
		addNetworkRemoveStripeRenewal(t, ctx, member.networkId, "in_synthetic_remove", now.Add(-time.Hour), now.Add(time.Hour))
		stripe.add("in_synthetic_keep", "sub_synthetic_keep", "active", http.StatusOK)
		stripe.add("in_synthetic_remove", "sub_synthetic_remove", "active", http.StatusOK)
		result, err := NetworkRemove(member.teamSession)
		if err != nil || result == nil || result.Error != nil {
			t.Fatalf("member self-deletion was refused: %+v %v", result, err)
		}
		if result.DeletedNetworkId == nil || *result.DeletedNetworkId != member.networkId ||
			*result.DeletedNetworkId == teamId || *result.DeletedNetworkId == otherId {
			t.Fatalf("personal deletion named the wrong network: %+v", result)
		}
		if get, deleted := stripe.counts("in_synthetic_remove", "sub_synthetic_remove"); get != 1 || deleted != 1 {
			t.Fatalf("personal billing calls %d/%d, want 1/1", get, deleted)
		}
		if get, deleted := stripe.counts("in_synthetic_keep", "sub_synthetic_keep"); get != 0 || deleted != 0 {
			t.Fatalf("Team billing calls %d/%d, want none", get, deleted)
		}
		if model.IsNetworkDeleted(ctx, teamId) || !model.IsNetworkDeleted(ctx, member.networkId) ||
			!networkRemoveStripeRenewalActive(ctx, teamId, "in_synthetic_keep") || model.GetNetworkTeam(ctx, otherId) == nil ||
			lastOwnerRouteCount(ctx, `SELECT count(*) FROM network_user WHERE user_id = $1`, member.userId) != 0 ||
			lastOwnerRouteCount(ctx, `SELECT count(*) FROM network_member WHERE user_id = $1`, member.userId) != 0 ||
			model.GetNetworkMemberOfUser(ctx, teamId, owner.userId) == nil {
			t.Fatal("the wrong account, memberships or store state survived")
		}
		for _, identity := range []*session.ClientSession{member.session, member.teamSession, other.teamSession} {
			if err := session.ValidateByJwtState(ctx, identity.ByJwt, false); err == nil {
				t.Fatal("a deleted member's credential survived")
			}
		}
	})
}
