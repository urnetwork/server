// Settlement crash boundaries retain earned payouts without serializing payer
// grants or provider totals. Every barrier owns a real transaction or callback.
package model

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/task"
)

// Make one byte of eligible service worth one nano-cent, with synthetic owners.
func asyncPayoutRecoveryFixture(t testing.TB, ctx context.Context) netEscrowOrderingTestFixture {
	t.Helper()
	f := newNetEscrowOrderingTestFixture(t, ctx)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET net_revenue_nano_cents=2000 WHERE balance_id=$1`, f.balanceId))
	})
	return f
}

// Reports commit separately, exactly as the foreground close owner expects.
func asyncPayoutRecoveryReports(ctx context.Context, contractId server.Id, amount ByteCount) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET usage_origin_is_source=true WHERE contract_id=$1`, contractId))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_close(contract_id,party,used_transfer_byte_count,close_time,checkpoint)
			VALUES($1,'source',$2,clock_timestamp() AT TIME ZONE 'UTC',false),($1,'destination',$2,clock_timestamp() AT TIME ZONE 'UTC',false)`, contractId, amount))
	})
}

// Inspect durable financial ownership without running or reconstructing posts.
func asyncPayoutRecoveryState(t testing.TB, ctx context.Context, contractId server.Id) (terminal bool, journals, sweeps, owners int, earned ByteCount, revenue NanoCents) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT
			(SELECT outcome IS NOT NULL FROM transfer_contract WHERE contract_id=$1),
			(SELECT count(*) FROM transfer_debit_journal WHERE contract_id=$1),
			(SELECT count(*) FROM transfer_escrow_sweep WHERE contract_id=$1),
			(SELECT count(*) FROM pending_task WHERE function_name=$2 AND args_json::jsonb->>'contract_id'=$1::text),
			COALESCE((SELECT sum(payout_byte_count) FROM transfer_escrow_sweep WHERE contract_id=$1),0),
			COALESCE((SELECT sum(payout_net_revenue_nano_cents) FROM transfer_escrow_sweep WHERE contract_id=$1),0)`, contractId, task.NewTaskTarget(ApplyLegacyProviderTotals).TargetFunctionName()).
			Scan(&terminal, &journals, &sweeps, &owners, &earned, &revenue))
	})
	return
}

// The sweep is the provider's durable record: settlement queues no provider
// owner for restart to run and credits no provider totals (BILLING-SPLIT.md).
func asyncPayoutRecoveryRequireNoProjection(t testing.TB, ctx context.Context, contractId, providerNetworkId server.Id) {
	t.Helper()
	var owners int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM pending_task WHERE function_name=$2 AND args_json::jsonb->>'contract_id'=$1::text`, contractId, task.NewTaskTarget(ApplyLegacyProviderTotals).TargetFunctionName()).Scan(&owners))
	})
	if owners != 0 {
		t.Fatal("settlement queued a provider owner", owners)
	}
	if got := contractPayoutTestAccountAmount(t, ctx, providerNetworkId); got != (contractPayoutTestAmount{}) {
		t.Fatal("settlement credited provider totals", got)
	}
}

// Commit is the explicit crash barrier: no callback runs before durable restart.
func TestRedisSettlementCrashRetainsEarnedPayoutAndProjection(t *testing.T) {
	providerTotalsTestEnv(t, func(t testing.TB, ctx context.Context) {
		f := asyncPayoutRecoveryFixture(t, ctx)
		contract := createRedisAdmissionTest(ctx, f, 64)
		_ = createRedisAdmissionTest(ctx, f, 37)
		asyncPayoutRecoveryReports(ctx, contract.ContractId, 11)
		// The test releases the real owner's commit only after a second
		// connection witnesses invisibility. The fresh server transaction
		// retains its admission guard, commit observations and no-retry policy.
		commitCtx, cancelCommit := context.WithCancel(ctx)
		ready := make(chan []func() any, 1)
		commitRelease := make(chan struct{})
		done := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(commitRelease) }) }
		var recovered any
		var postCalls, reruns atomic.Int32
		timing := &server.DbTiming{}
		commitCtx = server.Testing_WithTxRerunHook(commitCtx, func() { reruns.Add(1) })
		go func() {
			defer close(done)
			recovered = server.HandleError(func() {
				server.Tx(commitCtx, func(tx server.PgTx) {
					posts, closed, err := settleEscrowForegroundInTx(commitCtx, tx, contract.ContractId, ContractOutcomeSettled)
					server.Raise(err)
					if !closed || len(posts) == 0 {
						server.Raise(errors.New("foreground owner did not reach the callback boundary"))
					}
					for index, post := range posts {
						posts[index] = func() any { postCalls.Add(1); return post() }
					}
					ready <- posts
					select {
					case <-commitRelease:
					case <-commitCtx.Done():
						server.Raise(commitCtx.Err())
					}
					server.Raise(commitCtx.Err())
				}, server.TxReadCommitted, server.OptNoRetry(), timing)
			})
		}()
		defer func() { cancelCommit(); release(); <-done }()
		var posts []func() any
		select {
		case posts = <-ready:
		case <-done:
			t.Fatal("foreground owner failed before the commit barrier", recovered)
		case <-ctx.Done():
			t.Fatal("foreground owner did not reach the commit barrier", ctx.Err())
		}
		terminal, journals, sweeps, owners, _, _ := asyncPayoutRecoveryState(t, ctx, contract.ContractId)
		if terminal || journals+sweeps+owners != 0 || postCalls.Load() != 0 {
			t.Fatal("uncommitted settlement escaped the transaction")
		}
		release()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("released settlement commit did not join", ctx.Err())
		}
		if recovered != nil || timing.Phases[server.DbTimingCommit].Count != 1 ||
			timing.Phases[server.DbTimingRollback].Count != 0 || reruns.Load() != 0 || postCalls.Load() != 0 {
			t.Fatal("commit barrier failed, retried, or dispatched withheld callbacks", recovered, timing, reruns.Load(), postCalls.Load())
		}
		// Simulate process loss after commit by handing no callback to recovery.
		terminal, journals, sweeps, owners, earned, revenue := asyncPayoutRecoveryState(t, ctx, contract.ContractId)
		if !terminal || journals != 1 || sweeps != 1 || owners != 0 || earned != 11 || revenue != 11 {
			t.Fatalf("committed settlement lost payout ownership before callbacks: terminal=%t journals=%d sweeps=%d owners=%d earned=%d revenue=%d", terminal, journals, sweeps, owners, earned, revenue)
		}
		credit, pending, applied := asyncDebitTestState(t, ctx, f.balanceId)
		if credit != 1000 || pending != 1 || applied != 0 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 101 {
			t.Fatal("foreground settlement consumed the grant or released its reservation")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			retryPosts, again, err := settleEscrowForegroundInTx(ctx, tx, contract.ContractId, ContractOutcomeSettled)
			server.Raise(err)
			if again || len(retryPosts) != 0 {
				t.Fatal("lost commit reply allocated a second settlement")
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		asyncPayoutRecoveryRequireNoProjection(t, ctx, contract.ContractId, f.destinationNetworkId)
		for range 2 {
			_, _, busy, err := flushTransferDebitBalance(ctx, f.balanceId)
			server.Raise(err)
			if busy {
				t.Fatal("uncontended durable debit owner refused")
			}
		}
		credit, pending, applied = asyncDebitTestState(t, ctx, f.balanceId)
		var settled bool
		var consumption ByteCount
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT settled,payout_byte_count FROM transfer_escrow WHERE contract_id=$1 AND balance_id=$2`, contract.ContractId, f.balanceId).Scan(&settled, &consumption))
		})
		if credit != 989 || pending+applied != 0 || !settled || consumption != 11 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 37 {
			t.Fatal("restart lost consumption, metadata, or the healthy reservation")
		}
		if postCalls.Load() != 0 {
			t.Fatal("recovery depended on a withheld settlement callback")
		}
		// A delayed callback from another admitted invocation is also harmless.
		server.RunPosts(ctx, posts...)
		server.RunPosts(ctx, posts...)
		if postCalls.Load() != int32(2*len(posts)) {
			t.Fatal("late callback replay did not execute both exact deliveries")
		}
		asyncPayoutRecoveryRequireNoProjection(t, ctx, contract.ContractId, f.destinationNetworkId)
		terminal, journals, sweeps, owners, earned, revenue = asyncPayoutRecoveryState(t, ctx, contract.ContractId)
		if !terminal || journals != 0 || sweeps != 1 || owners != 0 || earned != 11 || revenue != 11 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 37 {
			t.Fatal("late callback replay changed durable allocation or the neighbor")
		}
	})
}

// Rollback must discard every required financial owner, then admit one retry.
// Like every production caller, the attempt runs in a fresh read-committed
// no-retry server transaction, which a sentinel failure rolls back after the
// owner has written its whole outcome.
func TestRedisSettlementRollbackKeepsPayoutAndProjectionAtomic(t *testing.T) {
	providerTotalsTestEnv(t, func(t testing.TB, ctx context.Context) {
		f := asyncPayoutRecoveryFixture(t, ctx)
		contract := createRedisAdmissionTest(ctx, f, 64)
		asyncPayoutRecoveryReports(ctx, contract.ContractId, 11)
		rollback := errors.New("synthetic failure after the settlement owner wrote")
		timing := &server.DbTiming{}
		closed := false
		recovered := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				var err error
				_, closed, err = settleEscrowForegroundInTx(ctx, tx, contract.ContractId, ContractOutcomeSettled)
				server.Raise(err)
				panic(rollback)
			}, server.TxReadCommitted, server.OptNoRetry(), timing)
		})
		if recovered != rollback || !closed || timing.Phases[server.DbTimingRollback].Count != 1 {
			t.Fatal("rollback never reached the financial owner", recovered, closed)
		}
		terminal, journals, sweeps, owners, earned, revenue := asyncPayoutRecoveryState(t, ctx, contract.ContractId)
		credit, pending, applied := asyncDebitTestState(t, ctx, f.balanceId)
		if terminal || journals+sweeps+owners != 0 || earned != 0 || revenue != 0 || credit != 1000 || pending+applied != 0 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 64 {
			t.Fatal("rollback leaked financial state")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			_, closed, err = settleEscrowForegroundInTx(ctx, tx, contract.ContractId, ContractOutcomeSettled)
			server.Raise(err)
			if !closed {
				t.Fatal("rolled-back settlement lost retry authority")
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		terminal, journals, sweeps, owners, earned, revenue = asyncPayoutRecoveryState(t, ctx, contract.ContractId)
		if !terminal || journals != 1 || sweeps != 1 || owners != 0 || earned != 11 || revenue != 11 {
			t.Fatal("retry did not commit one exact allocation alone")
		}
	})
}

// A contract its reservation does not cover retains all liability while a
// neighbor settles.
// Both closes run in the fresh read-committed no-retry server transaction
// every production settlement caller uses, so the owner reaches the escrow
// sufficiency decision instead of refusing ownership first.
func TestRedisSettlementInsufficientEscrowRetainsLiabilityAndNeighbor(t *testing.T) {
	providerTotalsTestEnv(t, func(t testing.TB, ctx context.Context) {
		f := asyncPayoutRecoveryFixture(t, ctx)
		held := createRedisAdmissionTest(ctx, f, 64)
		neighbor := createRedisAdmissionTest(ctx, f, 37)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET transfer_byte_count=80 WHERE contract_id=$1`, held.ContractId))
		})
		asyncPayoutRecoveryReports(ctx, held.ContractId, 80)
		asyncPayoutRecoveryReports(ctx, neighbor.ContractId, 11)
		reports := contractCloseTestReports(ctx, held.ContractId)
		server.Tx(ctx, func(tx server.PgTx) {
			posts, closed, err := settleEscrowForegroundInTx(ctx, tx, held.ContractId, ContractOutcomeSettled)
			if err == nil || closed || len(posts) != 0 {
				t.Fatal("underfunded usage was converted into settlement", err, closed, len(posts))
			}
			if !errors.Is(err, errContractInsufficientEscrow) {
				t.Fatal("underfunded usage was refused before its escrow sufficiency decision", err)
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		terminal, journals, sweeps, owners, _, _ := asyncPayoutRecoveryState(t, ctx, held.ContractId)
		if terminal || journals+sweeps+owners != 0 || string(reports) != string(contractCloseTestReports(ctx, held.ContractId)) {
			t.Fatal("refusal lost original reports or financial liability")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			_, closed, err := settleEscrowForegroundInTx(ctx, tx, neighbor.ContractId, ContractOutcomeSettled)
			server.Raise(err)
			if !closed {
				t.Fatal("accounting hold blocked a healthy neighbor")
			}
		}, server.TxReadCommitted, server.OptNoRetry())
		asyncPayoutRecoveryRequireNoProjection(t, ctx, neighbor.ContractId, f.destinationNetworkId)
		_, _, _, err := flushTransferDebitBalance(ctx, f.balanceId)
		server.Raise(err)
		credit, pending, applied := asyncDebitTestState(t, ctx, f.balanceId)
		if credit != 989 || pending+applied != 0 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 64 {
			t.Fatal("healthy recovery consumed or released the accounting hold")
		}
	})
}

// Two close transactions reach their pre-commit barriers while another owner
// holds all shared payer and provider rows. No timing-based absence is evidence.
func TestRedisSettlementPayoutOwnersDoNotLockSharedFinancialRows(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		f := asyncPayoutRecoveryFixture(t, ctx)
		first := createRedisAdmissionTest(ctx, f, 64)
		second := createRedisAdmissionTest(ctx, f, 37)
		asyncPayoutRecoveryReports(ctx, first.ContractId, 11)
		asyncPayoutRecoveryReports(ctx, second.ContractId, 17)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_balance_net_escrow_revision(balance_id,revision) VALUES($1,1) ON CONFLICT DO NOTHING`, f.balanceId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_balance_net_escrow_snapshot(balance_id,revision,reserved_byte_count) VALUES($1,1,0) ON CONFLICT DO NOTHING`, f.balanceId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO account_balance(network_id) VALUES($1) ON CONFLICT DO NOTHING`, f.destinationNetworkId))
		})
		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()
		held, err := conn.Begin(ctx)
		server.Raise(err)
		defer held.Rollback(context.Background())
		for _, table := range []string{"transfer_balance", "transfer_balance_net_escrow_revision", "transfer_balance_net_escrow_snapshot"} {
			server.RaisePgResult(held.Exec(ctx, fmt.Sprintf("SELECT balance_id FROM %s WHERE balance_id=$1 FOR UPDATE", table), f.balanceId))
		}
		server.RaisePgResult(held.Exec(ctx, `SELECT network_id FROM account_balance WHERE network_id=$1 FOR UPDATE`, f.destinationNetworkId))
		ready := make(chan struct{}, 2)
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		done := make(chan any, 2)
		var workers sync.WaitGroup
		defer func() { cancel(); unblock(); workers.Wait() }()
		for _, id := range []server.Id{first.ContractId, second.ContractId} {
			workers.Add(1)
			go func() {
				defer workers.Done()
				done <- server.HandleError(func() {
					server.Tx(ctx, func(tx server.PgTx) {
						_, closed, err := settleEscrowForegroundInTx(ctx, tx, id, ContractOutcomeSettled)
						server.Raise(err)
						if !closed {
							server.Raise(errors.New("concurrent close did not own outcome"))
						}
						ready <- struct{}{}
						select {
						case <-release:
						case <-ctx.Done():
							server.Raise(ctx.Err())
						}
					}, server.TxReadCommitted, server.OptNoRetry())
				})
			}()
		}
		for range 2 {
			select {
			case <-ready:
			case err := <-done:
				t.Fatalf("close failed before the owned commit barrier: %v", err)
			case <-ctx.Done():
				t.Fatal("close could not reach the owned commit barrier", ctx.Err())
			}
		}
		unblock()
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal("concurrent financial commit failed", err)
			}
		}
		server.Raise(held.Rollback(ctx))
		for _, id := range []server.Id{first.ContractId, second.ContractId} {
			terminal, journals, sweeps, owners, _, _ := asyncPayoutRecoveryState(t, ctx, id)
			if !terminal || journals != 1 || sweeps != 1 || owners != 0 {
				t.Fatal("concurrent close lost its independent durable owners")
			}
			asyncPayoutRecoveryRequireNoProjection(t, ctx, id, f.destinationNetworkId)
		}
		_, _, _, err = flushTransferDebitBalance(ctx, f.balanceId)
		server.Raise(err)
		credit, pending, applied := asyncDebitTestState(t, ctx, f.balanceId)
		if credit != 972 || pending+applied != 0 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 0 {
			t.Fatal("concurrent close or replay changed payer conservation")
		}
	})
}
