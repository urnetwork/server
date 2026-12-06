package model

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/urnetwork/server/v2026"
)

// Observe the real participant queries on the owning transaction's connection.
// A second PostgreSQL transaction must still acquire the shared grant at each
// read; the outcome/debit owner retains its contract lock throughout. The
// owner admits transaction ownership (ddad361c), so this is a statement hook
// rather than a wrapper around its transaction. A batch is observed before it
// is sent, once for each participant read in it; the outcome claim that
// follows the batch is observed too, so the batch's other statements are
// covered as well.
func settlementParticipantLockScopeHook(observe func(participantRead bool)) *legacyStatementHook {
	return &legacyStatementHook{
		before: func(_ context.Context, sql string, queued []string) {
			if queued == nil {
				if strings.Contains(sql, "FROM contract_extender") {
					observe(true)
				} else if strings.Contains(sql, "UPDATE transfer_contract") && strings.Contains(sql, "outcome = $2") {
					observe(false)
				}
				return
			}
			for _, query := range queued {
				if strings.Contains(query, "FROM contract_extender") {
					observe(true)
				}
			}
		},
	}
}

func TestSettlementParticipantReadsDoNotHoldSharedGrant(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		{
			f := newNetEscrowOrderingTestFixture(t, ctx)
			escrow := createRedisAdmissionTest(ctx, f, 64)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET usage_origin_is_source=true WHERE contract_id=$1`, escrow.ContractId))
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_close(contract_id,party,used_transfer_byte_count,close_time,checkpoint) VALUES($1,'source',11,$2,false),($1,'destination',11,$2,false)`, escrow.ContractId, server.NowUtc()))
			})
			probes, reads, blocked := 0, 0, 0
			probe := func(participantRead bool) {
				probes++
				if participantRead {
					reads++
				}
				conn := acquireContractLifecycleTestConnection(t, ctx)
				defer conn.Release()
				tx, err := conn.Begin(ctx)
				server.Raise(err)
				defer tx.Rollback(context.Background())
				_, err = tx.Exec(ctx, `SELECT balance_id FROM transfer_balance WHERE balance_id=$1 FOR UPDATE NOWAIT`, f.balanceId)
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
					blocked++
					return
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			stopHooks := startLegacyStatementHooks(t, ctx)
			defer stopHooks()
			var posts []func() any
			server.Tx(ctx, func(tx server.PgTx) {
				hooked, releaseHooks := withLegacyStatementHooks(ctx, tx, settlementParticipantLockScopeHook(probe))
				defer releaseHooks()
				var closed bool
				var err error
				posts, closed, err = settleEscrowInTx(hooked, tx, escrow.ContractId, ContractOutcomeSettled)
				server.Raise(err)
				if !closed {
					t.Fatal("outcome not claimed")
				}
			}, server.TxReadCommitted, server.OptNoRetry())
			server.RunPosts(ctx, posts...)
			_, _, _, flushErr := flushTransferDebitBalance(ctx, f.balanceId)
			server.Raise(flushErr)
			var remaining ByteCount
			var raw []byte
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT balance_byte_count FROM transfer_balance WHERE balance_id=$1`, f.balanceId).Scan(&remaining))
				server.Raise(conn.QueryRow(ctx, `SELECT provider_usage FROM transfer_contract WHERE contract_id=$1`, escrow.ContractId).Scan(&raw))
			})
			usage, err := decodeContractUsageSnapshot(raw)
			if err != nil || usage.ByteCount != 11 || remaining != 989 {
				t.Fatalf("financial owner changed: remaining=%d usageError=%v", remaining, err)
			}
			if reads < 2 || probes <= reads {
				t.Fatal("billing and usage participant reads or the outcome claim not exercised")
			}
			if blocked != 0 {
				t.Errorf("participant lookups held shared grant: blocked=%d/%d", blocked, probes)
			}
		}
	})
}
