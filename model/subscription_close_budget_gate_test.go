package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// Redis admission commits earned payouts with the outcome, in their sweep
// alone: no provider total is queued or credited (BILLING-SPLIT.md), and no
// Redis increment is added. The completed subpage retained one exact
// contribution.
func requireForceCloseBudgetProvider(t testing.TB, ctx context.Context, fixture *forceCloseDisputeFixture, bytes ByteCount) {
	t.Helper()
	terminal, journals, sweeps, owners, earned, _ := asyncPayoutRecoveryState(t, ctx, fixture.contractId)
	if !terminal || journals != 1 || sweeps != 1 || owners != 0 || earned != bytes {
		t.Fatal("completed budget subpage lost its exact payout or queued a provider owner")
	}
	asyncPayoutRecoveryRequireNoProjection(t, ctx, fixture.contractId, fixture.providerNetworkId)
	if fixture.state(t, ctx).providerPayoutByteCount != 0 {
		t.Fatal("completed budget subpage duplicated the durable provider contribution in Redis")
	}
}

// A loaded page yields at its budget with the contracts it closed behind the
// cursor, and the next call closes the rest. A parent that expires during a
// page stays an error, even though the page completed and the budget has passed
// too. The walk's clock is the test's, and moves by a loaded close's time for
// each contract closed, so how fast the database is doesn't matter.
func TestForceCloseBudgetLoadedSubpageReplay(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := server.NewId()
		source, destination := server.NewId(), server.NewId()
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{source: network, destination: network})
		aged := server.NowUtc().Add(-time.Hour)
		ids := make([]server.Id, 6)
		for i := range ids {
			id, err := CreateContractNoEscrow(ctx, network, source, network, destination, 100)
			if err != nil {
				t.Fatal(err)
			}
			ids[i] = id
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET create_time=$2 WHERE contract_id=$1`, id, aged.Add(time.Duration(i)*time.Millisecond)))
			})
		}
		requireClosed := func(want []server.Id) {
			t.Helper()
			closedIds := []server.Id{}
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT contract_id FROM transfer_contract WHERE contract_id=ANY($1::uuid[]) AND outcome IS NOT NULL ORDER BY create_time`, ids)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var id server.Id
						server.Raise(result.Scan(&id))
						closedIds = append(closedIds, id)
					}
				})
			})
			if !slices.Equal(closedIds, want) {
				t.Fatalf("closed contracts = %v, want %v of %v", closedIds, want, ids)
			}
		}

		// Two closes of the first subpage cross the budget. Each is within it.
		const budget = 200 * time.Millisecond
		const loadedCloseDuration = 150 * time.Millisecond
		clock := server.NowUtc()
		walk := func(parent context.Context, after *ContractExpiryCursor, afterPage func()) (int64, *ContractExpiryCursor, error) {
			return forceCloseContractPagesDispatched(parent, 4, after, budget, forceClosePageDispatchLimit, 2, func() time.Time { return clock },
				func(size int, cursor *ContractExpiryCursor, dispatch func() bool) (int64, *ContractExpiryCursor, error) {
					count, next, _, err := forceCloseOpenContractIdsPageDispatched(ctx, server.NowUtc(), size, 1, 0, 0, cursor, dispatch)
					clock = clock.Add(time.Duration(count) * loadedCloseDuration)
					afterPage()
					return count, next, err
				})
		}

		first, cursor, err := walk(ctx, nil, func() {})
		if err != nil || first != 2 || cursor == nil || cursor.Open == nil || cursor.Open.ContractId != ids[1] {
			t.Fatalf("budget failed to checkpoint complete prefix: count=%d cursor=%+v err=%v", first, cursor, err)
		}
		requireClosed(ids[:2])

		// The parent's deadline bounds only the walk, whose page runs under ctx
		// and then waits for that deadline to pass.
		parent, cancelParent := context.WithTimeout(ctx, time.Millisecond)
		defer cancelParent()
		expired, kept, err := walk(parent, cursor, func() { <-parent.Done() })
		if !errors.Is(err, context.DeadlineExceeded) || expired != 2 || kept != cursor {
			t.Fatalf("a parent's expiry was taken for a yield: count=%d cursor=%+v err=%v", expired, kept, err)
		}
		requireClosed(ids[:4])

		// The call after an error starts from the same cursor.
		last, next, err := forceCloseOpenContractIdsBudgetedPage(ctx, server.NowUtc(), 6, 1, 0, 0, kept, forceClosePageBudget, 2)
		if err != nil || last != 2 || next != nil {
			t.Fatalf("retry skipped or duplicated interrupted subpage: first=%d expired=%d last=%d next=%+v err=%v", first, expired, last, next, err)
		}
		requireClosed(ids)
	})
}

// A real Redis-backed reservation remains owned while the later contract's
// PostgreSQL finalization crosses the elapsed budget. Parent cancellation takes the same
// barrier but must stay an error rather than becoming a normal page yield.
// A Redis foreground close commits its outcome, consumption journal and
// earnings together; the separately owned debit page then applies the payer
// debit, settles the escrow metadata and releases the reservation. No close
// callback owns that later work, so the budget overrun is checked against the
// committed custody first and against the debit owner's result afterward.
func TestForceCloseBudgetRedisReservationAndParentCancel(t *testing.T) {
	for _, parentCancel := range []bool{false, true} {
		name := "owner budget"
		if parentCancel {
			name = "parent cancellation"
		}
		t.Run(name, func(t *testing.T) {
			env := server.DefaultTestEnv()
			env.RerunCount = 0
			env.Run(t, func(t testing.TB) {
				setupCtx, setupCancel := context.WithTimeout(t.Context(), 45*time.Second)
				defer setupCancel()
				firstFixture := newForceCloseDisputeFixture(t, setupCtx, true, true, 1024, 1024, 4096)
				secondFixture := newForceCloseDisputeFixture(t, setupCtx, true, true, 1024, 1024, 4096)
				server.Tx(setupCtx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(setupCtx, `UPDATE transfer_contract SET create_time=create_time + interval '1 millisecond' WHERE contract_id=$1`, secondFixture.contractId))
				})
				beforeSecond := secondFixture.state(t, setupCtx)
				server.Tx(setupCtx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(setupCtx, fmt.Sprintf(`
                    CREATE FUNCTION synthetic_close_budget_block() RETURNS trigger LANGUAGE plpgsql AS $$
                    BEGIN
                        IF NEW.contract_id = '%s'::uuid THEN
                            PERFORM pg_sleep(3);
                        END IF;
                        RETURN NEW;
                    END $$;
                    CREATE TRIGGER synthetic_close_budget_block
                    BEFORE UPDATE OF outcome ON transfer_contract
                    FOR EACH ROW WHEN (OLD.outcome IS NULL AND NEW.outcome IS NOT NULL)
                    EXECUTE FUNCTION synthetic_close_budget_block();`, firstFixture.contractId)))
				})
				callCtx, cancel := context.WithCancel(setupCtx)
				if parentCancel {
					time.AfterFunc(time.Second, cancel)
				}
				budget := 100 * time.Millisecond
				if parentCancel {
					budget = 10 * time.Second
				}
				count, cursor, err := forceCloseOpenContractIdsBudgetedPage(callCtx, firstFixture.cutoff, 2, 1, 0, 0, nil, budget, 1)
				cancel()
				server.Tx(setupCtx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(setupCtx, `DROP TRIGGER synthetic_close_budget_block ON transfer_contract;
                    DROP FUNCTION synthetic_close_budget_block();`))
				})
				if parentCancel {
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("parent cancellation lost: count=%d cursor=%+v err=%v", count, cursor, err)
					}
				} else if err != nil || count != 1 || cursor == nil || cursor.Open == nil || cursor.Open.ContractId != firstFixture.contractId {
					t.Fatalf("budget did not checkpoint first financial close: count=%d cursor=%+v err=%v", count, cursor, err)
				}
				if afterSecond := secondFixture.state(t, setupCtx); afterSecond != beforeSecond {
					t.Fatalf("interrupted contract's reserved financial state changed: before=%+v after=%+v", beforeSecond, afterSecond)
				}
				if !parentCancel {
					pending := firstFixture.state(t, setupCtx)
					if pending.outcome != ContractOutcomeSettled || pending.open || pending.dispute || pending.streamFound ||
						pending.escrowSettled || pending.escrowPayoutByteCount != 0 || !pending.redisReserved ||
						pending.sourceByteCount != 1024 || pending.destinationByteCount != 1024 ||
						pending.payerBalanceByteCount != forceCloseDisputeInitialBalance || pending.netEscrowByteCount != 4096 ||
						pending.legacyEscrowByteCount != 0 || pending.redisEscrowByteCount != 4096 || pending.requestTokenByteCount != 4096 ||
						pending.providerPayoutByteCount != 0 || pending.providerEarnedByteCount != 1024 {
						t.Fatalf("budget overrun lost the committed close's exact pre-debit custody: %+v", pending)
					}
					requireForceCloseDebitJournal(t, setupCtx, firstFixture, 1, 1024)
					requireForceCloseBudgetProvider(t, setupCtx, firstFixture, 1024)
					applied, released, busy, debitErr := flushTransferDebitBalance(setupCtx, firstFixture.balanceId)
					if debitErr != nil || applied != 1 || released != 1 || busy {
						t.Fatalf("owner debit failed conservation: applied=%d released=%d busy=%t err=%v", applied, released, busy, debitErr)
					}
					final := firstFixture.state(t, setupCtx)
					if final.payerBalanceByteCount != forceCloseDisputeInitialBalance-1024 || final.requestTokenByteCount != 0 || final.redisEscrowByteCount != 0 || final.providerPayoutByteCount != 0 ||
						!final.escrowSettled || final.escrowPayoutByteCount != 1024 || final.netEscrowByteCount != 0 {
						t.Fatalf("owner debit financial result: %+v", final)
					}
					if a, r, b, e := flushTransferDebitBalance(setupCtx, firstFixture.balanceId); a != 0 || r != 0 || b || e != nil || firstFixture.state(t, setupCtx) != final {
						t.Fatalf("repeat debit duplicated financial state: %d %d %t %v", a, r, b, e)
					}
					closed, next, retryErr := forceCloseOpenContractIdsBudgetedPage(setupCtx, firstFixture.cutoff, 2, 1, 0, 0, cursor, 5*time.Second, 1)
					if retryErr != nil || closed != 1 || next != nil {
						t.Fatalf("financial replay did not finish second contract: count=%d cursor=%+v err=%v", closed, next, retryErr)
					}
					if secondFixture.state(t, setupCtx).outcome == "" {
						t.Fatal("financial replay left second contract open")
					}
				}
			})
		})
	}
}

// Completed earlier subpages add verified progress without hiding later errors.
func TestForceCloseBudgetAccountingAndMixedErrors(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			env := server.DefaultTestEnv()
			env.RerunCount = 0
			env.Run(t, func(t testing.TB) {
				ctx := t.Context()
				const escrow = ByteCount(32 * 1024 * 1024)
				good := newForceCloseDisputeFixture(t, ctx, true, true, 1024, 1024, escrow)
				// Exact reports: an id-less checkpoint is a legacy lower bound that
				// expiry settles at the mean rather than disputes (ca4b5c3d). The
				// sender's counts a byte: one of none is its use report, which
				// disputes nothing (contract_use_report.go).
				bad := newExactForceCloseDisputeFixture(t, ctx, !mixed, !mixed, 1, 4*escrow, escrow)
				before := bad.state(t, ctx)
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET create_time=create_time+interval '1 millisecond' WHERE contract_id=$1`, bad.contractId))
				})
				if mixed {
					server.Tx(ctx, func(tx server.PgTx) {
						server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`
      CREATE FUNCTION synthetic_budget_mixed_error() RETURNS trigger LANGUAGE plpgsql AS $$
      BEGIN RAISE EXCEPTION 'synthetic budget operational failure'; RETURN NEW; END $$; -- %s
      CREATE TRIGGER synthetic_budget_mixed_error BEFORE UPDATE OF outcome ON transfer_contract FOR EACH STATEMENT EXECUTE FUNCTION synthetic_budget_mixed_error();`, bad.contractId)))
					})
				}
				count, cursor, err := forceCloseOpenContractIdsBudgetedPage(ctx, good.cutoff, 4, 1, 0, 0, nil, time.Second, 1)
				if err == nil || count != 2 || !errors.Is(err, errContractInsufficientEscrow) {
					t.Fatalf("lost page error or selected count: count=%d cursor=%+v err=%v", count, cursor, err)
				}
				var accounting *ForceCloseAccountingError
				if mixed {
					if errors.As(err, &accounting) || !strings.Contains(err.Error(), "synthetic budget operational failure") {
						t.Fatalf("mixed error gained accounting authority: %v", err)
					}
					visited, ok := err.(*ForceCloseVisitError)
					if cursor == nil || cursor.Open == nil || cursor.Open.ContractId != good.contractId ||
						cursor.Dispute == nil || cursor.Dispute.ContractId != bad.contractId ||
						!ok || !visited.CanCheckpoint() || visited.AttemptedCloseCount() != count {
						t.Fatalf("completed mixed-error visits lost bounded raw progress: %+v %v", cursor, err)
					}
				} else {
					if !errors.As(err, &accounting) || accounting.VerifiedCloseCount() != 1 || accounting.AccountingRejectionCount() != 1 {
						t.Fatalf("prior verified accounting progress lost: %v", err)
					}
				}
				after := bad.state(t, ctx)
				if after.escrowSettled || after.escrowPayoutByteCount != before.escrowPayoutByteCount || after.payerBalanceByteCount != before.payerBalanceByteCount || after.providerPayoutByteCount != before.providerPayoutByteCount || after.requestTokenByteCount != before.requestTokenByteCount {
					t.Fatalf("rejected money state changed: before=%+v after=%+v", before, after)
				}
				if !mixed {
					// Redis foreground close commits outcome, consumption and
					// earnings. Its debit owner still holds the original reservation.
					pending := good.state(t, ctx)
					if pending.outcome != ContractOutcomeSettled || pending.open || pending.dispute || pending.streamFound ||
						pending.escrowSettled || pending.escrowPayoutByteCount != 0 || !pending.redisReserved ||
						pending.sourceCheckpoint || pending.destinationCheckpoint || pending.sourceByteCount != 1024 || pending.destinationByteCount != 1024 ||
						pending.payerBalanceByteCount != forceCloseDisputeInitialBalance || pending.netEscrowByteCount != escrow ||
						pending.legacyEscrowByteCount != 0 || pending.redisEscrowByteCount != escrow || pending.requestTokenByteCount != escrow ||
						pending.providerPayoutByteCount != 0 || pending.providerEarnedByteCount != 1024 {
						t.Fatalf("completed prefix lost its exact pre-debit custody: %+v", pending)
					}
					requireForceCloseDebitJournal(t, ctx, good, 1, 1024)
					requireForceCloseBudgetProvider(t, ctx, good, 1024)
					// Run the actual public debit page and its empty replay. Waiting
					// for a post cannot perform this separately owned financial work.
					drainForceCloseDebitCustody(t, ctx, good, escrow, 1024)
					settled := good.state(t, ctx)
					if settled.outcome != ContractOutcomeSettled || settled.open || settled.dispute || settled.streamFound ||
						!settled.escrowSettled || settled.escrowPayoutByteCount != 1024 ||
						settled.payerBalanceByteCount != forceCloseDisputeInitialBalance-1024 || settled.netEscrowByteCount != 0 ||
						settled.legacyEscrowByteCount != 0 || settled.redisEscrowByteCount != 0 || settled.requestTokenByteCount != 0 ||
						settled.providerPayoutByteCount != 0 || settled.providerEarnedByteCount != 1024 {
						t.Fatalf("completed prefix debit lost conservation or final metadata: %+v", settled)
					}
					if bad.state(t, ctx) != after {
						t.Fatal("healthy prefix owners changed the rejected contract's retained state")
					}
				}
			})
		})
	}
}

// Equal creation timestamps need the contract-id tie-breaker. A pass also
// retains its upper time bound, so later arrivals cannot prevent completion.
