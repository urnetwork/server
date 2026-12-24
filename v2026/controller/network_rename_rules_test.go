package controller

// Every rename route obeys the same rules: POST /account/change-name
// (ChangeNetworkName), /account/claim-name (ClaimNetworkName) and
// /network/user/update (UpdateNetworkName). A released name is held from every
// network for its reclaim cooldown, the renaming user needs a verified identity
// bound, and a change spends the day's change budget, whichever of the change
// routes it comes by. UpdateNetworkName used to rename through its own path:
// it took a name in its reclaim cooldown, released the old name with no
// cooldown, renamed accounts with no verified identity, and spent no attempt.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// UpdateNetworkName as a change: its answer carries the refusal only, so a
// rename it answers as done is answered with the name asked for.
func updateNetworkNameAsChange(args ChangeNetworkNameArgs, clientSession *session.ClientSession) (*ChangeNetworkNameResult, error) {
	result, err := UpdateNetworkName(&UpdateNetworkNameArgs{NetworkName: args.NetworkName}, clientSession)
	if err != nil {
		return nil, err
	}
	if result.Error != nil {
		return &ChangeNetworkNameResult{
			Error: &ChangeNetworkNameError{
				Message: result.Error.Message,
			},
		}, nil
	}
	return &ChangeNetworkNameResult{
		NetworkName: args.NetworkName,
	}, nil
}

// A rename route, called the way its handler calls it, answered as a change.
type networkRenameRoute struct {
	name   string
	rename func(args ChangeNetworkNameArgs, clientSession *session.ClientSession) (*ChangeNetworkNameResult, error)
}

var networkRenameRoutes = []networkRenameRoute{
	{
		name:   "change",
		rename: ChangeNetworkName,
	},
	{
		name:   "claim",
		rename: ClaimNetworkName,
	},
	{
		name:   "update",
		rename: updateNetworkNameAsChange,
	},
}

// The session of the network's admin.
func networkRenameSession(ctx context.Context, networkId server.Id, userId server.Id) *session.ClientSession {
	return session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: networkId,
		UserId:    userId,
	})
}

// The stored name of the network.
func networkRenameStoredName(ctx context.Context, networkId server.Id) string {
	var networkName string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT network_name FROM network WHERE network_id = $1`,
			networkId,
		).Scan(&networkName))
	})
	return networkName
}

// The count of the query's rows.
func networkRenameCount(ctx context.Context, sql string, args ...any) int {
	var count int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return count
}

// The end of the name's reclaim cooldown, or nil when it has none.
func networkRenameCooldownUntil(ctx context.Context, networkName string) *time.Time {
	var coolDownUntil *time.Time
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT cool_down_until FROM network_name_reclaim WHERE old_name = $1`,
			networkName,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var until time.Time
				server.Raise(result.Scan(&until))
				coolDownUntil = &until
			}
		})
	})
	return coolDownUntil
}

// Ends the name's reclaim cooldown, as the day passing does.
func endNetworkRenameCooldown(ctx context.Context, networkName string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_name_reclaim SET cool_down_until = $2 WHERE old_name = $1`,
			networkName,
			server.NowUtc().Add(-time.Minute),
		))
	})
}

// A network whose admin signs in with a seedphrase only: no verified identity.
func createSeedphraseOnlyNetwork(ctx context.Context, networkName string) (networkId server.Id, userId server.Id) {
	networkId = server.NewId()
	userId = server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user (user_id, user_name, auth_type) VALUES ($1, $2, $3)`,
			userId,
			networkName,
			model.AuthTypeSeedphrase,
		))
		server.Raise(model.CreateSeedphraseAuthInTx(tx, ctx, userId, "synthetic seed "+networkId.String()))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
			networkId,
			networkName,
			userId,
		))
	})
	return
}

// A network whose admin's only login is an email it has not verified.
func createUnverifiedEmailNetwork(ctx context.Context, networkName string) (networkId server.Id, userId server.Id) {
	networkId = server.NewId()
	userId = server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET verified = false WHERE user_id = $1`, userId))
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user_auth_password SET verified = false WHERE user_id = $1`, userId))
	})
	return
}

// A name one network released, through any rename route, is refused to another
// network on every rename route while it is in its reclaim cooldown, and is
// free once the cooldown ends. UpdateNetworkName neither started the cooldown
// nor honored it, and a claim started none.
func TestNetworkRenameHoldsTheReleasedNameOnEveryRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		for _, release := range networkRenameRoutes {
			for _, take := range networkRenameRoutes {
				name := fmt.Sprintf("%s then %s", release.name, take.name)
				releasedName := fmt.Sprintf("%s-%s-released", release.name, take.name)

				ownerNetworkId := server.NewId()
				ownerUserId := server.NewId()
				model.Testing_CreateNetwork(ctx, ownerNetworkId, releasedName, ownerUserId)
				otherNetworkId := server.NewId()
				otherUserId := server.NewId()
				otherName := fmt.Sprintf("%s-%s-other", release.name, take.name)
				model.Testing_CreateNetwork(ctx, otherNetworkId, otherName, otherUserId)

				renamed, err := release.rename(
					ChangeNetworkNameArgs{NetworkName: fmt.Sprintf("%s-%s-renamed", release.name, take.name)},
					networkRenameSession(ctx, ownerNetworkId, ownerUserId),
				)
				if err != nil || renamed == nil || renamed.Error != nil {
					t.Errorf("%s: the owner's rename answered %+v, %v", name, renamed, err)
					continue
				}
				if coolDownUntil := networkRenameCooldownUntil(ctx, releasedName); coolDownUntil == nil || !server.NowUtc().Before(*coolDownUntil) {
					t.Errorf("%s: the released name's cooldown ends at %v, want it in its cooldown", name, coolDownUntil)
				}

				// another network, at once
				taken, err := take.rename(
					ChangeNetworkNameArgs{NetworkName: releasedName},
					networkRenameSession(ctx, otherNetworkId, otherUserId),
				)
				if err != nil || taken == nil || taken.Error == nil || taken.Error.Message != "Network name not available" {
					t.Errorf("%s: another network's rename to the released name answered %+v, %v, want it refused", name, taken, err)
				}
				if storedName := networkRenameStoredName(ctx, otherNetworkId); storedName != otherName {
					t.Errorf("%s: the other network is named %q in the released name's cooldown, want %q", name, storedName, otherName)
				}

				// and once the cooldown ends
				endNetworkRenameCooldown(ctx, releasedName)
				taken, err = take.rename(
					ChangeNetworkNameArgs{NetworkName: releasedName},
					networkRenameSession(ctx, otherNetworkId, otherUserId),
				)
				if err != nil || taken == nil || taken.Error != nil {
					t.Errorf("%s: another network's rename to the released name after its cooldown answered %+v, %v", name, taken, err)
				}
				if storedName := networkRenameStoredName(ctx, otherNetworkId); storedName != releasedName {
					t.Errorf("%s: the other network is named %q after the cooldown, want %q", name, storedName, releasedName)
				}
			}
		}
	})
}

// Renames through /account/change-name and /network/user/update spend one
// daily budget: two renames by either use the day's two attempts, and a third
// by the other is refused. UpdateNetworkName spent no attempt, so it renamed
// without limit, and its renames left change-name's budget whole.
func TestNetworkRenameBudgetIsSharedByChangeAndUpdate(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		for _, c := range []struct {
			name  string
			first func(args ChangeNetworkNameArgs, clientSession *session.ClientSession) (*ChangeNetworkNameResult, error)
			then  func(args ChangeNetworkNameArgs, clientSession *session.ClientSession) (*ChangeNetworkNameResult, error)
		}{
			{
				name:  "change then update",
				first: ChangeNetworkName,
				then:  updateNetworkNameAsChange,
			},
			{
				name:  "update then change",
				first: updateNetworkNameAsChange,
				then:  ChangeNetworkName,
			},
		} {
			prefix := strings.ReplaceAll(c.name, " ", "-")
			networkId := server.NewId()
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, prefix+"-start", userId)
			clientSession := networkRenameSession(ctx, networkId, userId)

			for i := range model.AccountActionChangeNetworkNameDailyLimit {
				result, err := c.first(ChangeNetworkNameArgs{NetworkName: fmt.Sprintf("%s-%d", prefix, i)}, clientSession)
				if err != nil || result == nil || result.Error != nil {
					t.Fatalf("%s: rename %d of the day answered %+v, %v", c.name, i+1, result, err)
				}
			}
			lastName := fmt.Sprintf("%s-%d", prefix, model.AccountActionChangeNetworkNameDailyLimit-1)

			result, err := c.then(ChangeNetworkNameArgs{NetworkName: prefix + "-over"}, clientSession)
			if err != nil || result == nil || result.Error == nil || !strings.Contains(result.Error.Message, "changing your network name") {
				t.Errorf("%s: a rename past the day's budget answered %+v, %v, want the budget's refusal", c.name, result, err)
			}
			if storedName := networkRenameStoredName(ctx, networkId); storedName != lastName {
				t.Errorf("%s: the network is named %q, want %q", c.name, storedName, lastName)
			}
			if count := networkRenameCount(
				ctx,
				`SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2`,
				userId,
				model.AccountActionChangeNetworkName,
			); count != model.AccountActionChangeNetworkNameDailyLimit {
				t.Errorf("%s: the renames spent %d change attempts, want %d", c.name, count, model.AccountActionChangeNetworkNameDailyLimit)
			}
		}
	})
}

// An account with no verified identity bound, a seedphrase-only account or one
// whose email is unverified, is refused a rename on every route, and the
// refusal writes nothing. UpdateNetworkName renamed such accounts, so they
// could take released names one throwaway account after another.
func TestNetworkRenameNeedsAVerifiedIdentityOnEveryRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		for _, account := range []struct {
			name   string
			create func(ctx context.Context, networkName string) (server.Id, server.Id)
		}{
			{
				name:   "seedphrase",
				create: createSeedphraseOnlyNetwork,
			},
			{
				name:   "unverified",
				create: createUnverifiedEmailNetwork,
			},
		} {
			for _, route := range networkRenameRoutes {
				name := fmt.Sprintf("%s %s", account.name, route.name)
				networkName := fmt.Sprintf("%s-%s-unbound", account.name, route.name)
				networkId, userId := account.create(ctx, networkName)

				result, err := route.rename(
					ChangeNetworkNameArgs{NetworkName: fmt.Sprintf("%s-%s-wanted", account.name, route.name)},
					networkRenameSession(ctx, networkId, userId),
				)
				if err != nil || result == nil || result.Error == nil || !strings.HasPrefix(result.Error.Message, "You must verify an email") {
					t.Errorf("%s: the rename answered %+v, %v, want the verified identity refusal", name, result, err)
				}
				if storedName := networkRenameStoredName(ctx, networkId); storedName != networkName {
					t.Errorf("%s: the network is named %q, want %q", name, storedName, networkName)
				}
				if count := networkRenameCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1`, userId); count != 0 {
					t.Errorf("%s: the refused rename spent %d attempts", name, count)
				}
				if coolDownUntil := networkRenameCooldownUntil(ctx, networkName); coolDownUntil != nil {
					t.Errorf("%s: the refused rename started a cooldown on %q", name, networkName)
				}
			}
		}
	})
}

// A rename through /network/user/update still renames, with the route's own
// answer: the name stored validated, its answer `{}`, the old name in its
// reclaim cooldown, and one change attempt spent. A resend is answered the same
// and spends nothing more.
func TestUpdateNetworkNameRenamesTheNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		userId := server.NewId()
		oldName := "update-renames-before"
		model.Testing_CreateNetwork(ctx, networkId, oldName, userId)
		clientSession := networkRenameSession(ctx, networkId, userId)

		for _, send := range []string{"rename", "resend"} {
			result, err := UpdateNetworkName(&UpdateNetworkNameArgs{NetworkName: " Update Renames After "}, clientSession)
			if err != nil || result == nil || result.Error != nil {
				t.Fatalf("%s: the rename answered %+v, %v", send, result, err)
			}
			if answer, err := json.Marshal(result); err != nil || string(answer) != `{}` {
				t.Fatalf("%s: the rename's answer is %s, %v, want {}", send, answer, err)
			}
			if storedName := networkRenameStoredName(ctx, networkId); storedName != "update-renames-after" {
				t.Fatalf("%s: the network is named %q, want the validated name", send, storedName)
			}
			coolDownUntil := networkRenameCooldownUntil(ctx, oldName)
			if coolDownUntil == nil || coolDownUntil.Before(server.NowUtc().Add(23*time.Hour)) {
				t.Fatalf("%s: the old name's cooldown ends at %v, want a day from now", send, coolDownUntil)
			}
			if count := networkRenameCount(
				ctx,
				`SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2`,
				userId,
				model.AccountActionChangeNetworkName,
			); count != 1 {
				t.Fatalf("%s: the rename spent %d change attempts, want 1", send, count)
			}
		}
	})
}
