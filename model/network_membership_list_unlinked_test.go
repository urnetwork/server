package model

// GET /account/networks in a binary that does not link MG6: each network the
// person owns, as its Owner, in network id order, read in one statement and
// stopped at the limit, with no team table named.

import (
	"slices"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

func TestGetAccountNetworksWithoutTeams(t *testing.T) {
	if server.SidecarMg6Linked() {
		t.Skip("this binary links MG6; network_membership_list_model_test.go reads its tables")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		userId := server.NewId()
		personalId := server.NewId()
		Testing_CreateNetwork(ctx, personalId, "unlinked-"+personalId.String(), userId)
		// a second network of the person's own, as an account from before teams may hold
		secondPersonalId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
				secondPersonalId, "unlinked-"+secondPersonalId.String(), userId,
			))
		})
		otherId := server.NewId()
		Testing_CreateNetwork(ctx, otherId, "unlinked-"+otherId.String(), server.NewId())
		wantIds := []server.Id{personalId, secondPersonalId}
		slices.SortFunc(wantIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })

		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId:   personalId,
			UserId:      userId,
			NetworkName: "unlinked-" + personalId.String(),
		})
		t.Cleanup(clientSession.Cancel)
		for _, c := range []struct {
			limit int
			more  bool
		}{
			{limit: 1000, more: false},
			{limit: 2, more: false},
			{limit: 1, more: true},
			{limit: 0, more: true},
		} {
			result, err := getAccountNetworks(clientSession, &AccountNetworksSettings{NetworkReadLimit: c.limit})
			if err != nil || result == nil {
				t.Fatalf("a limit of %d answered %v", c.limit, err)
			}
			// a non-positive limit lists one
			want := wantIds[:min(max(c.limit, 1), len(wantIds))]
			if len(result.Networks) != len(want) || result.More != c.more {
				t.Fatalf("a limit of %d listed %d networks, more %t", c.limit, len(result.Networks), result.More)
			}
			for i, membership := range result.Networks {
				if membership.NetworkId != want[i] || membership.NetworkName != "unlinked-"+want[i].String() ||
					membership.Role != NetworkMemberRoleOwner || membership.Tier != NetworkTierFree {
					t.Fatalf("a limit of %d listed %+v at %d", c.limit, membership, i)
				}
			}
		}
	})
}
