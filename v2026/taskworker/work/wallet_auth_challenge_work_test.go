package work

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

func TestRemoveExpiredWalletAuthChallenges(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		result := model.CreateWalletAuthChallenge(model.WalletAuthChallengeArgs{}, ctx)
		connect.AssertEqual(t, result.Error, nil)

		// backdate the row so the cleanup task will remove it
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE wallet_auth_challenge
					SET expire_time = $1
					WHERE challenge_value = $2
				`,
				server.NowUtc().Add(-25*time.Hour).UTC(),
				result.Challenge,
			))
		})

		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()

		_, err := RemoveExpiredWalletAuthChallenges(&RemoveExpiredWalletAuthChallengesArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)

		var count int
		server.Tx(ctx, func(tx server.PgTx) {
			row := tx.QueryRow(
				ctx,
				`
					SELECT COUNT(*)
					FROM wallet_auth_challenge
					WHERE challenge_value = $1
				`,
				result.Challenge,
			)
			server.Raise(row.Scan(&count))
		})
		connect.AssertEqual(t, count, 0)
	})
}

// The sweep removes the wallet challenge attempts past the attempt lookback,
// which is all an attempt is counted in, and runs again within a lookback, so
// an attempt keeps its address hash at most two lookbacks (owner, 2026-12-10).
func TestRemoveExpiredWalletAuthChallengeAttempts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		clientAddressHash := server.NewId()
		insert := func(at time.Time) server.Id {
			attemptId := server.NewId()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO wallet_auth_challenge_attempt
						(wallet_auth_challenge_attempt_id, client_address_hash, client_address_port, attempt_time, success)
						VALUES ($1, $2, 0, $3, false)
					`,
					attemptId,
					clientAddressHash[:],
					at,
				))
			})
			return attemptId
		}
		old := insert(now.Add(-model.WalletAuthChallengeAttemptLookback - time.Minute))
		recent := insert(now.Add(-model.WalletAuthChallengeAttemptLookback + time.Minute))

		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		_, err := RemoveExpiredWalletAuthChallenges(&RemoveExpiredWalletAuthChallengesArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)

		count := func(attemptId server.Id) (count int) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(tx.QueryRow(
					ctx,
					`SELECT COUNT(*) FROM wallet_auth_challenge_attempt WHERE wallet_auth_challenge_attempt_id = $1`,
					attemptId,
				).Scan(&count))
			})
			return
		}
		connect.AssertEqual(t, count(old), 0)
		connect.AssertEqual(t, count(recent), 1)

		// the sweep is next due within a lookback
		var runAt time.Time
		runOnceKey := task.RunOnce("remove_expired_wallet_auth_challenges").String()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, runOnceKey))
			ScheduleRemoveExpiredWalletAuthChallenges(clientSession, tx)
			server.Raise(tx.QueryRow(
				ctx,
				`SELECT run_at FROM pending_task WHERE run_once_key = $1`,
				runOnceKey,
			).Scan(&runAt))
		})
		connect.AssertEqual(t, true, runAt.Sub(now) <= model.WalletAuthChallengeAttemptLookback+time.Minute)
	})
}
