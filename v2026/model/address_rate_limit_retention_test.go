package model

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A rate limit keeps an address hash no longer than its window needs (owner,
// 2026-12-10). These pin what the rate limit records of the model keep.

// The attempts of the account action budgets keyed by an address hash are
// removed once past their window: an hour for the extender activation's, a day
// for the card purchase starts'. Every other action's attempts are kept
// AccountActionAttemptRetention, as before.
func TestAddressActionAttemptsAreRemovedPastTheirWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		budgetId := server.NewId()
		insert := func(action string, at time.Time) server.Id {
			attemptId := retentionTestIdAt(at)
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_user_action_attempt (network_user_action_attempt_id, user_id, action, create_time)
					VALUES ($1, $2, $3, $4)
				`, attemptId, budgetId, action, at))
			})
			return attemptId
		}
		exists := func(attemptId server.Id) bool {
			return 0 < retentionTestCount(t, `SELECT count(*) FROM network_user_action_attempt WHERE network_user_action_attempt_id = $1`, attemptId)
		}

		type attempt struct {
			id   server.Id
			kept bool
			what string
		}
		attempts := []attempt{}
		for _, retention := range accountActionAddressRetentions {
			for _, action := range retention.actions {
				attempts = append(attempts,
					attempt{insert(action, now.Add(-retention.window-time.Minute)), false, action + " past its window"},
					attempt{insert(action, now.Add(-retention.window+time.Minute)), true, action + " inside its window"},
				)
			}
		}
		// an action not keyed by an address keeps its attempts for
		// AccountActionAttemptRetention
		attempts = append(attempts,
			attempt{insert(AccountActionChangeNetworkName, now.Add(-25*time.Hour)), true, "a name change a day old"},
			attempt{insert(AccountActionStripePurchaseStart, now.Add(-25*time.Hour)), true, "a network's purchase start a day old"},
		)

		RemoveExpiredAddressActionAttempts(ctx, now)

		for _, attempt := range attempts {
			if exists(attempt.id) != attempt.kept {
				t.Errorf("%s: kept = %t, want %t", attempt.what, !attempt.kept, attempt.kept)
			}
		}

		window, ok := AccountActionAddressWindow(AccountActionExtenderActivateAddressV4)
		if !ok || window != time.Hour {
			t.Fatalf("the extender address window = %s %t, want an hour", window, ok)
		}
		window, ok = AccountActionAddressWindow(AccountActionStripePurchaseStartAddress)
		if !ok || window != 24*time.Hour {
			t.Fatalf("the card purchase address window = %s %t, want a day", window, ok)
		}
		if _, ok := AccountActionAddressWindow(AccountActionStripePurchaseStart); ok {
			t.Fatal("a network's purchase start is not keyed by an address")
		}
	})
}

// The partial index the sweep reads covers every address-keyed action, and the
// planner proves it covers each sweep's read.
func TestAddressActionIndexCoversEveryAddressAction(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		var definition string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT indexdef FROM pg_indexes
				WHERE tablename = 'network_user_action_attempt' AND indexname = 'network_user_action_attempt_address_time'
			`).Scan(&definition))
		})
		for _, retention := range accountActionAddressRetentions {
			for _, action := range retention.actions {
				if !strings.Contains(definition, "'"+action+"'") {
					t.Errorf("the index does not cover %s: %s", action, definition)
				}
			}

			// the sweep's read, as it runs, with sequential scans priced out
			// and the other index on the action out of the way, in a
			// transaction rolled back: on an empty table the planner may
			// take either index, and the plan is to show this one can serve
			// the read, which it can only when its predicate is proven
			plan := []string{}
			server.Db(ctx, func(conn server.PgConn) {
				tx, err := conn.Begin(ctx)
				server.Raise(err)
				defer tx.Rollback(ctx)
				server.RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = off`))
				server.RaisePgResult(tx.Exec(ctx, `DROP INDEX network_user_action_attempt_user_action_time`))
				read := strings.Replace(retention.sql, "DELETE FROM network_user_action_attempt", "EXPLAIN DELETE FROM network_user_action_attempt", 1)
				result, err := tx.Query(ctx, read, server.NowUtc(), 10)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var line string
						server.Raise(result.Scan(&line))
						plan = append(plan, line)
					}
				})
			})
			if !strings.Contains(strings.Join(plan, "\n"), "network_user_action_attempt_address_time") {
				t.Errorf("the sweep of %v does not read the index:\n%s", retention.actions, strings.Join(plan, "\n"))
			}
		}
	})
}

// A sign-up attempt is kept as long as the 24-hour window that counts it, no
// longer: the hourly sweep removes one older.
func TestNetworkCreateAttemptsAreKeptOnlyTheirWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		clientAddressHash := server.NewId()
		insert := func(at time.Time) server.Id {
			attemptId := retentionTestIdAt(at)
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_create_attempt (network_create_attempt_id, client_address_hash, create_time)
					VALUES ($1, $2, $3)
				`, attemptId, clientAddressHash[:], at))
			})
			return attemptId
		}
		old := insert(now.Add(-NetworkCreateDailyWindow - time.Minute))
		recent := insert(now.Add(-NetworkCreateDailyWindow + time.Minute))

		if NetworkCreateAttemptRetention != NetworkCreateDailyWindow {
			t.Fatalf("sign-up attempts are kept %s, want the window, %s", NetworkCreateAttemptRetention, NetworkCreateDailyWindow)
		}
		RemoveExpiredNetworkCreateAttempts(ctx, now.Add(-NetworkCreateAttemptRetention))

		count := func(attemptId server.Id) int {
			return retentionTestCount(t, `SELECT count(*) FROM network_create_attempt WHERE network_create_attempt_id = $1`, attemptId)
		}
		if count(old) != 0 {
			t.Fatal("a sign-up attempt past its window was kept")
		}
		if count(recent) != 1 {
			t.Fatal("a sign-up attempt inside its window was removed")
		}
	})
}

// A wallet challenge attempt is removed once past the lookback it is counted in.
func TestWalletChallengeAttemptsAreRemovedPastTheLookback(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		clientAddressHash := server.NewId()
		insert := func(at time.Time) server.Id {
			attemptId := server.NewId()
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO wallet_auth_challenge_attempt
					(wallet_auth_challenge_attempt_id, client_address_hash, client_address_port, attempt_time, success)
					VALUES ($1, $2, 0, $3, false)
				`, attemptId, clientAddressHash[:], at))
			})
			return attemptId
		}
		old := insert(now.Add(-WalletAuthChallengeAttemptLookback - time.Minute))
		recent := insert(now.Add(-WalletAuthChallengeAttemptLookback + time.Minute))

		RemoveExpiredWalletAuthChallengeAttempts(ctx, now.Add(-WalletAuthChallengeAttemptLookback))

		count := func(attemptId server.Id) int {
			return retentionTestCount(t, `SELECT count(*) FROM wallet_auth_challenge_attempt WHERE wallet_auth_challenge_attempt_id = $1`, attemptId)
		}
		if count(old) != 0 {
			t.Fatal("a wallet challenge attempt past its lookback was kept")
		}
		if count(recent) != 1 {
			t.Fatal("a wallet challenge attempt inside its lookback was removed")
		}
	})
}

// A source network's sign-up counters expire at the end of the windows they
// count, never a whole window past the last sign-up.
func TestSourceNetworkCountersExpireAtTheirWindowEnds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		settings := DefaultNetworkCreateSourceLimitSettings()
		// 10:15 UTC: 45 minutes left in the hour, 13 hours 45 minutes in the day
		now := time.Date(2026, 11, 13, 10, 15, 0, 0, time.UTC)
		addr := netip.MustParseAddr("203.0.113.201")
		decision, err := checkNetworkCreateSourceLimit(ctx, addr, now, settings)
		if err != nil || decision.limited != "" {
			t.Fatalf("decision = %+v, error = %v", decision, err)
		}
		shortKey, _, longKey, _ := networkCreateSourceNetworkKeys(addr, now, settings)
		server.Redis(ctx, func(r server.RedisClient) {
			defer r.Del(ctx, shortKey, longKey)
			if ttl := r.PTTL(ctx, shortKey).Val(); ttl <= 0 || 45*time.Minute < ttl {
				t.Errorf("the hourly counter expires in %s, want at the hour's end, 45 minutes away", ttl)
			}
			if ttl := r.PTTL(ctx, longKey).Val(); ttl <= 0 || 13*time.Hour+45*time.Minute < ttl {
				t.Errorf("the daily counter expires in %s, want at the day's end, 13h45m away", ttl)
			}
		})
	})
}
