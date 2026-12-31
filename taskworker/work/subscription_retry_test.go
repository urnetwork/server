// Drives the real force-close target and task evaluator against synthetic state.
package work

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// An origin is the valid sibling; its reverse companion records unequal,
// over-grant usage and therefore becomes a genuinely underfunded dispute.
type closeRetryFixture struct {
	originId    server.Id
	companionId server.Id
	balanceId   server.Id
	grant       model.ByteCount
}

// All identities and accounts are generated within DefaultTestEnv. No live
// address, credential, host, configuration or network endpoint is a fixture.
func newCloseRetryFixture(t testing.TB, ctx context.Context) closeRetryFixture {
	t.Helper()
	payerNetworkId, providerNetworkId := server.NewId(), server.NewId()
	sourceId, destinationId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, payerNetworkId, "synthetic-close-payer-"+payerNetworkId.String(), server.NewId())
	model.Testing_CreateNetwork(ctx, providerNetworkId, "synthetic-close-provider-"+providerNetworkId.String(), server.NewId())
	server.Tx(ctx, func(tx server.PgTx) {
		for clientId, networkId := range map[server.Id]server.Id{sourceId: payerNetworkId, destinationId: providerNetworkId} {
			server.RaisePgResult(tx.Exec(ctx, `
                INSERT INTO network_client (client_id, network_id, active, create_time, auth_time)
                VALUES ($1,$2,true,$3,$3)
            `, clientId, networkId, server.NowUtc()))
		}
	})
	const grant = model.ByteCount(32 * 1024 * 1024)
	model.AddBasicTransferBalance(ctx, payerNetworkId, 8*grant, server.NowUtc(), server.NowUtc().Add(24*time.Hour))
	balances := model.GetActiveTransferBalances(ctx, payerNetworkId)
	if len(balances) != 1 {
		t.Fatal("synthetic payer did not have exactly one balance")
	}
	originId, _, err := model.CreateContract(ctx, payerNetworkId, sourceId, providerNetworkId, destinationId, grant)
	if err != nil {
		t.Fatal("synthetic origin creation failed")
	}
	companionId, _, err := model.CreateCompanionContract(ctx, providerNetworkId, destinationId, payerNetworkId, sourceId, grant, time.Hour)
	if err != nil {
		t.Fatal("synthetic companion creation failed")
	}
	if model.CloseContract(ctx, companionId, destinationId, 0, false) != nil || model.CloseContract(ctx, companionId, sourceId, 4*grant, false) != nil {
		t.Fatal("synthetic over-grant closes did not enter dispute")
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET create_time=$3 WHERE contract_id IN ($1,$2)`,
			originId, companionId, time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)))
		// the over-grant reports belong to a contract its reservation does not cover
		server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET transfer_byte_count=$2 WHERE contract_id=$1`, companionId, 4*grant))
		// Both creation and authenticated reports must predate the quiet
		// cutoff; fresh reports deliberately withdraw an expiry candidate.
		server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_close SET close_time=$2 WHERE contract_id=$1`,
			companionId, time.Date(2020, time.January, 1, 0, 1, 0, 0, time.UTC)))
	})
	return closeRetryFixture{originId: originId, companionId: companionId, balanceId: balances[0].BalanceId, grant: grant}
}

// A real completed sibling must not release or clamp the disputed companion's
// reserved bytes; persisted reports remain untouched for accounting review.
func (self closeRetryFixture) requireAccounting(t testing.TB, ctx context.Context) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
            SELECT c.dispute, c.outcome IS NULL, c.open, e.settled,
                   e.balance_byte_count, coalesce(e.payout_byte_count,0),
                   (SELECT count(*) FROM contract_close WHERE contract_id=c.contract_id),
                   (SELECT sum(used_transfer_byte_count) FROM contract_close WHERE contract_id=c.contract_id),
                   (SELECT count(*) FROM contract_close WHERE contract_id=c.contract_id AND checkpoint)
            FROM transfer_contract c JOIN transfer_escrow e ON e.contract_id=c.contract_id
            WHERE c.contract_id=$1
        `, self.companionId)
		server.WithPgResult(rows, err, func() {
			if !rows.Next() {
				t.Fatal("reserved companion disappeared")
			}
			var dispute, nonfinal, open, settled bool
			var reserved, payout, usage int64
			var partyCount, checkpointCount int
			server.Raise(rows.Scan(&dispute, &nonfinal, &open, &settled, &reserved, &payout, &partyCount, &usage, &checkpointCount))
			if !dispute || !nonfinal || open || settled || reserved != self.grant || payout != 0 || partyCount != 2 || usage != 4*self.grant || checkpointCount != 0 || rows.Next() {
				t.Fatal("retry altered the protected disputed accounting state")
			}
		})
	})
	if close, closed := model.GetContractClose(ctx, self.originId); !closed || close.Outcome != model.ContractOutcomeSettled {
		t.Fatal("unrelated origin sibling failed to finalize")
	}
	if reserved := model.Testing_NetEscrowByteCount(ctx, self.balanceId); reserved != self.grant {
		t.Fatal("the completed sibling changed the disputed companion reservation", reserved, self.grant)
	}
}

// Observe the actual target's typed failure without replacing its evaluator,
// financial work, retry wrapper or transactional completion behavior.
type closeRetryObservedTarget struct {
	task.Target
	observed chan error
}

// Every evaluator call below consumes one result after the real target joins.
func (self *closeRetryObservedTarget) Run(ctx context.Context, queued *task.Task) (any, func(server.PgTx) ([]server.PostFunction, error), error) {
	result, post, err := self.Target.Run(ctx, queued)
	self.observed <- err
	return result, post, err
}

// At error count16 the old evaluator adds30–90min despite completed siblings.
// Assert persisted run_at minus release_time, not scheduler timing or a sleep.
func TestCloseExpiredAccountingRejectionKeepsTaskAndIdleCadence(t *testing.T) {
	testCloseExpiredAccountingRejectionKeepsTaskAndIdleCadence(t, false)
}

// The second rejected row is terminal and unpaid after the existing quarantine.
// Its retained diagnostic must not push the shared task back to hour-scale delay.
func TestCloseExpiredVerifiedQuarantineKeepsTaskAndIdleCadence(t *testing.T) {
	testCloseExpiredAccountingRejectionKeepsTaskAndIdleCadence(t, true)
}

// Both paths drive the real target/evaluator and persisted retry timestamps;
// no wall-clock waiting or injected retry wrapper supplies the expected result.
// The retry keeps every durable task field. Its arguments change only by the
// pass's observed earliest pending deadline, which an accounting end of pass
// retains (see TestCloseExpiredDeadlineAccountingEofRetainsHintAndFailure).
func testCloseExpiredAccountingRejectionKeepsTaskAndIdleCadence(t *testing.T, quarantineOrigin bool) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		oldBase, oldCap := task.RescheduleTimeout, task.RescheduleBackoffMaxTimeout
		task.RescheduleTimeout, task.RescheduleBackoffMaxTimeout = 2*time.Second, time.Hour
		t.Cleanup(func() { task.RescheduleTimeout, task.RescheduleBackoffMaxTimeout = oldBase, oldCap })
		ctx, cancel := context.WithTimeout(model.WithProviderWorkSessionSource(t.Context(), nil), time.Minute)
		defer cancel()
		fixture := newCloseRetryFixture(t, ctx)
		var quarantineId, quarantineBalanceId server.Id
		if quarantineOrigin {
			// Two failed contracts on one grant can correctly add an ownership-
			// busy operational error. Give this accounting-only quarantine its
			// own grant so the real target can attest the complete typed failure.
			payerNetworkId, providerNetworkId := server.NewId(), server.NewId()
			sourceId, destinationId := server.NewId(), server.NewId()
			for _, client := range []struct{ networkId, clientId server.Id }{
				{networkId: payerNetworkId, clientId: sourceId},
				{networkId: providerNetworkId, clientId: destinationId},
			} {
				model.Testing_CreateNetwork(ctx, client.networkId, "synthetic-close-quarantine-"+client.networkId.String(), server.NewId())
				model.Testing_CreateDevice(ctx, client.networkId, server.NewId(), client.clientId, "synthetic-quarantine-client", "synthetic")
			}
			model.AddBasicTransferBalance(ctx, payerNetworkId, 8*fixture.grant, server.NowUtc(), server.NowUtc().Add(24*time.Hour))
			balances := model.GetActiveTransferBalances(ctx, payerNetworkId)
			if len(balances) != 1 {
				t.Fatal("quarantine fixture lost its independent grant")
			}
			quarantineBalanceId = balances[0].BalanceId
			var err error
			quarantineId, _, err = model.CreateContract(ctx, payerNetworkId, sourceId, providerNetworkId, destinationId, fixture.grant)
			server.Raise(err)
			if model.CloseContract(ctx, quarantineId, sourceId, 2*fixture.grant, true) != nil ||
				model.CloseContract(ctx, quarantineId, destinationId, 2*fixture.grant, true) != nil {
				t.Fatal("synthetic over-grant checkpoint pair failed")
			}
			server.Tx(ctx, func(tx server.PgTx) {
				// a contract its reservation does not cover
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET create_time=$2, transfer_byte_count=$3 WHERE contract_id=$1`,
					quarantineId, time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC), 2*fixture.grant))
				server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_close SET close_time=$2 WHERE contract_id=$1`,
					quarantineId, time.Date(2020, time.January, 1, 0, 1, 0, 0, time.UTC)))
			})
		}
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		defer clientSession.Cancel()
		server.Tx(ctx, func(tx server.PgTx) { ScheduleCloseExpiredContracts(clientSession, tx, 0, false) })
		target := &closeRetryObservedTarget{Target: task.NewTaskTargetWithPost(CloseExpiredContracts, CloseExpiredContractsPost), observed: make(chan error, 1)}
		var taskId server.Id
		var scheduledMetadata string
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `
                SELECT task_id, jsonb_build_array(function_name, args_json::jsonb - 'next_expiration', run_once_key,
                    run_priority, run_max_time_seconds, client_address_hash,
                    client_address_port, client_by_jwt_json)::text
                FROM pending_task WHERE function_name=$1
            `, target.TargetFunctionName())
			server.WithPgResult(rows, err, func() {
				if !rows.Next() {
					t.Fatal("scheduled synthetic closer missing")
				}
				server.Raise(rows.Scan(&taskId, &scheduledMetadata))
				if rows.Next() {
					t.Fatal("synthetic closer had multiple scheduler blocks")
				}
			})
		})
		settings := task.DefaultTaskWorkerSettings()
		settings.ClaimRegisteredTargetsOnly = true
		worker := task.NewTaskWorker(ctx, settings)
		defer worker.Close()
		worker.AddTargets(target)
		for pass := 0; pass < 2; pass++ {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
                    UPDATE pending_task SET run_at=$2, release_time=$2, reschedule_error_count=$3 WHERE task_id=$1
                `, taskId, time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC), 16+pass))
			})
			// The page observes every unresolved row's future deadline, the
			// rows it closes in this pass included; derive it from stored state.
			var observedExpiration *time.Time
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `
                    SELECT min(COALESCE(expiration_time, create_time + interval '60 minutes'))
                    FROM transfer_contract WHERE outcome IS NULL
                    AND COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC'
                `).Scan(&observedExpiration))
			})
			finished, rescheduled, posts, err := worker.EvalTasks(1)
			if err != nil || len(finished) != 0 || len(posts) != 0 || len(rescheduled) != 1 || rescheduled[0] != taskId {
				t.Fatal("partial accounting failure was lost, finished, or replaced")
			}
			var accounting *model.ForceCloseAccountingError
			var targetErr error
			select {
			case targetErr = <-target.observed:
			default:
				t.Fatal("retry did not retain the actual target failure")
			}
			verified, quarantined := int64(0), int64(0)
			if pass == 0 {
				verified = 1
				if quarantineOrigin {
					verified++
					quarantined = 1
				}
			}
			if !errors.As(targetErr, &accounting) || accounting.VerifiedCloseCount() != verified ||
				accounting.AccountingRejectionCount() != 1 || accounting.QuarantinedAccountingRejectionCount() != quarantined {
				t.Fatal("idle retry lacks completed accounting-only authority", targetErr)
			}
			server.Db(ctx, func(conn server.PgConn) {
				rows, err := conn.Query(ctx, `
                    SELECT run_at, release_time, reschedule_error_count, reschedule_error, args_json,
                        jsonb_build_array(function_name, args_json::jsonb - 'next_expiration', run_once_key,
                            run_priority, run_max_time_seconds, client_address_hash,
                            client_address_port, client_by_jwt_json)::text
                    FROM pending_task WHERE task_id=$1
                `, taskId)
				server.WithPgResult(rows, err, func() {
					if !rows.Next() {
						t.Fatal("rejected task was removed")
					}
					var runAt, releaseAt time.Time
					var errorCount int
					var storedError string
					var rawArgs, currentMetadata string
					server.Raise(rows.Scan(&runAt, &releaseAt, &errorCount, &storedError, &rawArgs, &currentMetadata))
					if currentMetadata != scheduledMetadata {
						t.Error("retry changed durable task arguments, key, priority, deadline or session metadata")
					}
					var args CloseExpiredContractsArgs
					if json.Unmarshal([]byte(rawArgs), &args) != nil || (args.NextExpiration == nil) != (observedExpiration == nil) ||
						observedExpiration != nil && !args.NextExpiration.Equal(*observedExpiration) {
						t.Error("accounting retry did not retain exactly the pass's observed pending deadline", args.NextExpiration, observedExpiration)
					}
					if errorCount != 17+pass || !strings.Contains(storedError, "Escrow does not have enough value") || !strings.Contains(storedError, "contract remained non-final") {
						t.Error("accounting error/count visibility was weakened")
					}
					if quarantineOrigin && pass == 0 && strings.Count(storedError, "Escrow does not have enough value") != 2 {
						t.Error("terminal quarantine diagnostic was discarded")
					}
					if delay := runAt.Sub(releaseAt); delay < time.Minute || 5*time.Minute <= delay {
						t.Errorf("isolated accounting rejection retry=%s, want existing1–5min idle cadence", delay)
					}
				})
			})
			// A terminal Redis contract retains its reservation until the debit
			// owner acknowledges release. Observe that custody, then join it.
			server.Db(ctx, func(conn server.PgConn) {
				var pending int
				var bytes model.ByteCount
				server.Raise(conn.QueryRow(ctx, `SELECT count(*),COALESCE(sum(debit_byte_count),0)
					FROM transfer_debit_journal WHERE balance_id=$1 AND contract_id=$2`, fixture.balanceId, fixture.originId).Scan(&pending, &bytes))
				wantPending := 0
				if pass == 0 {
					wantPending = 1
				}
				if pending != wantPending || bytes != 0 {
					t.Fatal("reportless sibling lost its exact zero-byte debit owner", pending, bytes)
				}
			})
			if quarantineOrigin {
				server.Db(ctx, func(conn server.PgConn) {
					var journalCount int
					var journalBytes model.ByteCount
					server.Raise(conn.QueryRow(ctx, `SELECT count(*),COALESCE(sum(debit_byte_count),0)
						FROM transfer_debit_journal WHERE contract_id=$1`, quarantineId).Scan(&journalCount, &journalBytes))
					wantCount, wantBytes := 0, model.ByteCount(0)
					if pass == 0 {
						wantCount, wantBytes = 1, fixture.grant
					}
					if journalCount != wantCount || journalBytes != wantBytes {
						t.Error("the refused close did not owe exactly its reservation", journalCount, journalBytes)
					}
				})
			}
			for _, balanceId := range []server.Id{fixture.balanceId, quarantineBalanceId} {
				debits, err := model.FlushTransferDebits(ctx, int(balanceId[15])%model.TransferDebitShardCount, nil, 10)
				if err != nil || debits.Failed != 0 {
					t.Fatal("reportless sibling debit did not join", debits, err)
				}
			}
			fixture.requireAccounting(t, ctx)
			server.Db(ctx, func(conn server.PgConn) {
				var credit model.ByteCount
				server.Raise(conn.QueryRow(ctx, `SELECT balance_byte_count FROM transfer_balance WHERE balance_id=$1`, fixture.balanceId).Scan(&credit))
				if credit != 8*fixture.grant {
					t.Fatal("reportless sibling or rejected dispute debited the payer", credit)
				}
			})
			if quarantineOrigin {
				server.Db(ctx, func(conn server.PgConn) {
					var terminal bool
					var earned, credit, reports model.ByteCount
					var reservationCount, reportCount, journalCount int
					// the applied debit took the reservation's row away
					server.Raise(conn.QueryRow(ctx, `SELECT c.outcome=$2 AND NOT c.dispute,
						(SELECT count(*) FROM transfer_escrow WHERE contract_id=c.contract_id),
						(SELECT COALESCE(sum(payout_byte_count),0)::bigint FROM transfer_escrow_sweep WHERE contract_id=c.contract_id),
						b.balance_byte_count,
						(SELECT count(*) FROM contract_close WHERE contract_id=c.contract_id),
						(SELECT sum(used_transfer_byte_count) FROM contract_close WHERE contract_id=c.contract_id),
						(SELECT count(*) FROM transfer_debit_journal WHERE contract_id=c.contract_id)
						FROM transfer_contract c JOIN transfer_balance b ON b.balance_id=$3 WHERE c.contract_id=$1`,
						quarantineId, model.ContractOutcomeSettled, quarantineBalanceId).Scan(
						&terminal, &reservationCount, &earned, &credit, &reportCount, &reports, &journalCount))
					if !terminal || reservationCount != 0 || earned != fixture.grant || credit != 7*fixture.grant || reportCount != 2 || reports != 4*fixture.grant || journalCount != 0 {
						t.Error("the refused close did not charge its reservation once or changed original reports", terminal, reservationCount, earned, credit, reportCount, reports, journalCount)
					}
				})
				if reserved := model.Testing_NetEscrowByteCount(ctx, quarantineBalanceId); reserved != 0 {
					t.Fatal("the charged contract retained its reservation", reserved)
				}
			}
			if len(task.GetFinishedTasks(ctx, taskId)) != 0 {
				t.Fatal("failed batch was falsely recorded as a successful task")
			}
		}
	})
}

// Pure progress boundaries need no thousands-row fixture. The source retains
// two independent scan caps; selected or rejected counts never enter this input.
func TestCloseExpiredAccountingRetryCadenceUsesVerifiedProgress(t *testing.T) {
	for _, verified := range []int64{0, 1, 6249, 6250, 24999, 25000, 50000} {
		for _, unit := range []float64{0, 0.5, 1} {
			delay := closeExpiredContractsRetryDelay(verified, false, unit)
			low, high := time.Minute, 5*time.Minute
			if 6250 <= verified {
				low, high = 2*time.Second, 4*time.Second
			}
			if delay < low || high <= delay {
				t.Errorf("verified=%d unit=%g: delay=%s outside [%s,%s)", verified, unit, delay, low, high)
			}
		}
	}
	if closeExpiredContractsMaxCount != 25000 || closeExpiredContractsParallel != 92 || DefaultCloseExpiredContractsBlockSize != 1 {
		t.Fatal("accounting isolation changed the scan cap, worker pool, or task partitioning")
	}
}
