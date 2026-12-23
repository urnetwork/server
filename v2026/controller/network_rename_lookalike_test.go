package controller

// Every rename route refuses a name that could pass for another network's or
// for URnetwork's own, as network create and /auth/network-check refuse it.
// The routes are POST /account/change-name (ChangeNetworkName),
// /account/claim-name (ClaimNetworkName) and /network/user/update
// (UpdateNetworkName). The near-duplicate rule compared raw edits only, so a
// name drawn like another network's but two or more edits from it (vv for w,
// rn for m, digits for letters), or one that reads as URnetwork's own or its
// support, could be taken by a rename. The rule leaves the renamed network's
// own name out. Each test uses an in-memory network name search that never
// loads or polls (model.Testing_InMemoryNetworkNameSearch), and indexes each
// network the way network create indexes it (createIndexedNetwork).

import (
	"context"
	"fmt"
	"testing"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// A rename to a name drawn like another network's name, or to a name that
// reads as URnetwork's own or its support, is refused on every route with
// network create's refusal. The refusal writes nothing: the network keeps its
// name, spends no attempt, and its name enters no cooldown.
func TestNetworkRenameRefusesLookalikesAndReservedNamesOnEveryRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		// a spelling of official-support for each route, each two or more
		// edits from the others, so that no route meets a name another route
		// took, or one within an edit of it
		officialSupport := map[string]string{
			"change": "official-support",
			"claim":  "0fficial-5upport",
			"update": "offic1al-supp0rt",
		}
		for _, route := range networkRenameRoutes {
			createIndexedNetwork(ctx, networkNameSearch, fmt.Sprintf("%s-lantern-bay", route.name))
			createIndexedNetwork(ctx, networkNameSearch, fmt.Sprintf("%s-willow-cove", route.name))
			createIndexedNetwork(ctx, networkNameSearch, fmt.Sprintf("%s-silent-reef", route.name))

			for i, networkName := range []string{
				// rn for m: two edits from the route's lantern-bay
				fmt.Sprintf("%s-lantem-bay", route.name),
				// vv for w: two edits from the route's willow-cove
				fmt.Sprintf("%s-vvillow-cove", route.name),
				// digits for letters: two edits from the route's silent-reef
				fmt.Sprintf("%s-s1lent-r3ef", route.name),
				// URnetwork's own names and its support
				fmt.Sprintf("urnetvvork-%s", route.name),
				fmt.Sprintf("%s-urnetwork-support", route.name),
				fmt.Sprintf("ur-team-%s", route.name),
				officialSupport[route.name],
			} {
				name := fmt.Sprintf("%s %q", route.name, networkName)

				ownName := fmt.Sprintf("%s-lookalike-own-%d", route.name, i)
				networkId, userId := createIndexedNetwork(ctx, networkNameSearch, ownName)
				result, err := route.rename(
					ChangeNetworkNameArgs{NetworkName: networkName},
					networkRenameSession(ctx, networkId, userId),
				)
				if err != nil || result == nil || result.Error == nil || result.Error.Message != "Network name not available" {
					t.Errorf("%s: the rename answered %+v, %v, want network create's refusal", name, result, err)
				}
				if storedName := networkRenameStoredName(ctx, networkId); storedName != ownName {
					t.Errorf("%s: the network is named %q, want %q", name, storedName, ownName)
				}
				if count := networkRenameCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1`, userId); count != 0 {
					t.Errorf("%s: the refused rename spent %d attempts", name, count)
				}
				if coolDownUntil := networkRenameCooldownUntil(ctx, ownName); coolDownUntil != nil {
					t.Errorf("%s: the refused rename started a cooldown on %q", name, ownName)
				}
			}
		}
	})
}

// The rule leaves the renamed network's own name out, on every route. A rename
// to a name drawn like the network's own name renames. A network whose name
// the rule would refuse now, as names given before the rule can be, keeps it: a
// rename to it is answered as done and spends nothing.
func TestNetworkRenameLookalikeRuleLeavesTheNetworksOwnNameOut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		for _, route := range networkRenameRoutes {
			for _, c := range []struct {
				name    string
				ownName string
				newName string
				// whether the rename sets the name, spending an attempt
				renames bool
			}{
				{
					name:    "drawn like its own name",
					ownName: fmt.Sprintf("%s-lantern-cove", route.name),
					newName: fmt.Sprintf("%s-lantem-cove", route.name),
					renames: true,
				},
				{
					name:    "its own reserved name",
					ownName: fmt.Sprintf("%s-urnetwork-help", route.name),
					newName: fmt.Sprintf("%s-urnetwork-help", route.name),
					renames: false,
				},
			} {
				name := fmt.Sprintf("%s %s", route.name, c.name)
				networkId, userId := createIndexedNetwork(ctx, networkNameSearch, c.ownName)

				result, err := route.rename(
					ChangeNetworkNameArgs{NetworkName: c.newName},
					networkRenameSession(ctx, networkId, userId),
				)
				if err != nil || result == nil || result.Error != nil || result.NetworkName != c.newName {
					t.Errorf("%s: the rename to %q answered %+v, %v, want it set", name, c.newName, result, err)
				}
				if storedName := networkRenameStoredName(ctx, networkId); storedName != c.newName {
					t.Errorf("%s: the network is named %q, want %q", name, storedName, c.newName)
				}
				wantAttempts := 0
				if c.renames {
					wantAttempts = 1
				}
				if count := networkRenameCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1`, userId); count != wantAttempts {
					t.Errorf("%s: the rename spent %d attempts, want %d", name, count, wantAttempts)
				}
			}
		}
	})
}
