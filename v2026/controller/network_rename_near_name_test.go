package controller

// Every rename route applies the near-duplicate name rule that network create
// and /auth/network-check apply: a name within one edit of another network's
// name is refused, with network create's refusal. The routes are POST
// /account/change-name (ChangeNetworkName), /account/claim-name
// (ClaimNetworkName) and /network/user/update (UpdateNetworkName). Renames
// checked only the exact name, so a verified account could take a name one
// character from another network's. The rule leaves the renamed network's own
// name out: a network keeps its name, and may correct it by a character. Each
// test uses an in-memory network name search that never loads or polls
// (model.Testing_InMemoryNetworkNameSearch), and indexes each network the way
// network create indexes it.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/search"
	"github.com/urnetwork/server/v2026/session"
)

// A network whose admin has a verified email, indexed in the search the way
// network create indexes it.
func createIndexedNetwork(ctx context.Context, networkNameSearch *search.SearchLocal, networkName string) (networkId server.Id, userId server.Id) {
	networkId = server.NewId()
	userId = server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
	networkNameSearch.Add(ctx, networkName, networkId, 0)
	return
}

// A rename to a name within one edit of another network's name, by a
// substitution, an insertion or a deletion, or sent as text that validates to
// such a name, is refused on every route with network create's refusal of the
// name, which /auth/network-check answers as not available. The refusal writes
// nothing: the network keeps its name, spends no attempt, and its name enters
// no cooldown.
func TestNetworkRenameRefusesANameWithinOneEditOfAnotherNetworkOnEveryRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		for _, route := range networkRenameRoutes {
			createIndexedNetwork(ctx, networkNameSearch, fmt.Sprintf("%s-near-other-6", route.name))

			for _, near := range []struct {
				name string
				// the rename's text
				networkName string
				// the name it validates to
				validatedName string
			}{
				{
					name:          "substitution",
					networkName:   fmt.Sprintf("%s-near-other-5", route.name),
					validatedName: fmt.Sprintf("%s-near-other-5", route.name),
				},
				{
					name:          "insertion",
					networkName:   fmt.Sprintf("%s-near-other-66", route.name),
					validatedName: fmt.Sprintf("%s-near-other-66", route.name),
				},
				{
					name:          "deletion",
					networkName:   fmt.Sprintf("%s-near-othr-6", route.name),
					validatedName: fmt.Sprintf("%s-near-othr-6", route.name),
				},
				{
					name:          "request text",
					networkName:   fmt.Sprintf(" %s Near Other 7 ", strings.ToUpper(route.name)),
					validatedName: fmt.Sprintf("%s-near-other-7", route.name),
				},
			} {
				name := fmt.Sprintf("%s %s", route.name, near.name)
				caseName := strings.ReplaceAll(near.name, " ", "-")

				userAuth := fmt.Sprintf("near-%s-%s@example.com", route.name, caseName)
				password := "synthetic-password-1"
				created, err := model.NetworkCreate(
					model.NetworkCreateArgs{
						UserName:    "near-name",
						UserAuth:    &userAuth,
						Password:    &password,
						NetworkName: near.networkName,
						Terms:       true,
					},
					session.Testing_CreateClientSession(ctx, nil),
				)
				if err != nil || created == nil || created.Error == nil || created.Error.Message == "" {
					t.Fatalf("%s: network create for %q answered %+v, %v, want the name refused", name, near.validatedName, created, err)
				}
				checked, err := model.NetworkCheck(
					&model.NetworkCheckArgs{NetworkName: near.validatedName},
					session.Testing_CreateClientSession(ctx, nil),
				)
				if err != nil || checked == nil || checked.Available {
					t.Fatalf("%s: the network check for %q answered %+v, %v, want it not available", name, near.validatedName, checked, err)
				}

				ownName := fmt.Sprintf("%s-%s-own", route.name, caseName)
				networkId, userId := createIndexedNetwork(ctx, networkNameSearch, ownName)
				result, err := route.rename(
					ChangeNetworkNameArgs{NetworkName: near.networkName},
					networkRenameSession(ctx, networkId, userId),
				)
				if err != nil || result == nil || result.Error == nil || result.Error.Message != created.Error.Message {
					t.Errorf("%s: the rename to %q answered %+v, %v, want network create's refusal %q", name, near.validatedName, result, err, created.Error.Message)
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
// to the name the network has already is answered as done and spends nothing,
// even when another network's name is within one edit of it, as names given
// before the rule can be. A rename to a name within one edit of the network's
// own name, or to a name clearly distinct from every other network's,
// renames.
func TestNetworkRenameNearNameRuleLeavesTheNetworksOwnNameOut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkNameSearch, restoreSearch := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()

		for _, route := range networkRenameRoutes {
			for _, c := range []struct {
				name    string
				ownName string
				// another network's name, or "" for none
				otherName string
				newName   string
				// whether the rename sets the name, spending an attempt
				renames bool
			}{
				{
					name:      "its own name",
					ownName:   fmt.Sprintf("%s-kept-name-1", route.name),
					otherName: fmt.Sprintf("%s-kept-name-2", route.name),
					newName:   fmt.Sprintf("%s-kept-name-1", route.name),
					renames:   false,
				},
				{
					name:    "near its own name",
					ownName: fmt.Sprintf("%s-typo-nam", route.name),
					newName: fmt.Sprintf("%s-typo-name", route.name),
					renames: true,
				},
				{
					name:      "a distinct name",
					ownName:   fmt.Sprintf("%s-distinct-before", route.name),
					otherName: fmt.Sprintf("%s-distinct-other", route.name),
					newName:   fmt.Sprintf("%s-distinct-after", route.name),
					renames:   true,
				},
			} {
				name := fmt.Sprintf("%s %s", route.name, c.name)
				networkId, userId := createIndexedNetwork(ctx, networkNameSearch, c.ownName)
				if c.otherName != "" {
					createIndexedNetwork(ctx, networkNameSearch, c.otherName)
				}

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
				if coolDownUntil := networkRenameCooldownUntil(ctx, c.ownName); (coolDownUntil != nil) != c.renames {
					t.Errorf("%s: the name %q has the cooldown end %v, want a cooldown %t", name, c.ownName, coolDownUntil, c.renames)
				}
			}
		}
	})
}
