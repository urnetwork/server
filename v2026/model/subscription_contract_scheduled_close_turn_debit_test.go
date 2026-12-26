// An owner turn of deadline closes, once its closes commit, flushes the debit
// journal of the grants it journaled on before it releases their owner, so a
// grant whose turns hold its owner back to back drains even when the flush's
// own visits never get the owner (2026-12-16).
package model

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A far deadline: the members are due whatever the clock.
var deadlineTurnDebitTestDeadline = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)

// One owner turn of members on the fixture's grant, held right after its
// admission until hold returns, as a turn that outlasts the flush's wait holds
// the owner.
func deadlineTurnDebitTestTurn(t testing.TB, ctx context.Context, f netEscrowOrderingTestFixture, contractIds []server.Id, hold func()) map[server.Id]*ContractDeadlineReconciliation {
	t.Helper()
	members := []ContractDeadline{}
	for _, contractId := range contractIds {
		members = append(members, ContractDeadline{ContractId: contractId, Deadline: deadlineTurnDebitTestDeadline})
	}
	turnCtx := ctx
	if hold != nil {
		var once sync.Once
		turnCtx = Testing_WithContractDeadlineOwnerTurnObservation(ctx, func(_ []server.Id, event server.PgOwnershipEvent) {
			if event.Kind == server.PgOwnershipAdmitted {
				once.Do(hold)
			}
		})
	}
	results, busy, entered, err := reconcileContractOwnerMembersAtDeadline(turnCtx, []server.Id{f.balanceId}, members)
	if err != nil || busy || !entered || len(results) != len(members) {
		t.Fatal("the owner turn did not close its members", err, busy, entered, len(results))
	}
	return results
}

// The grant's journal rows, pending and applied, by contract id.
func deadlineTurnDebitTestJournal(t testing.TB, ctx context.Context, balanceId server.Id) (contractIds []server.Id, debits []ByteCount) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT contract_id,debit_byte_count FROM transfer_debit_journal WHERE balance_id=$1 ORDER BY contract_id`, balanceId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var contractId server.Id
				var debit ByteCount
				server.Raise(rows.Scan(&contractId, &debit))
				contractIds = append(contractIds, contractId)
				debits = append(debits, debit)
			}
		})
	})
	return
}

// Each escrow of the contracts: whether it is settled and its payout, -1 for
// none.
func deadlineTurnDebitTestEscrows(t testing.TB, ctx context.Context, contractIds []server.Id) (settled []bool, payouts []ByteCount) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		for _, contractId := range contractIds {
			var isSettled bool
			var payout ByteCount
			server.Raise(conn.QueryRow(ctx, `SELECT settled,COALESCE(payout_byte_count,-1) FROM transfer_escrow WHERE contract_id=$1`, contractId).Scan(&isSettled, &payout))
			settled = append(settled, isSettled)
			payouts = append(payouts, payout)
		}
	})
	return
}

// The root cause. Each round, ordinary settlements journal debits on a paid
// grant, and a deadline close turn on the grant holds its owner past the
// flush's bounded wait, so the flush's visit of the grant gives up busy, as
// its visits did behind a paid grant's back-to-back turns on 2026-12-16
// (twice admitted in seven minutes). Before the change no turn applied a
// debit: every round left its debits pending, the pending rows grew by each
// round's, and the oldest pending debit aged with the rounds. Now each turn,
// once its close commits and before it releases the owner, applies, releases
// and deletes every debit journaled before it ended, so none outlives the
// turn after it, and the grant, its escrows and its Redis reservations hold
// exactly the consumption.
func TestDeadlineOwnerTurnsDrainTheDebitsTheFlushCannotReach(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(WithProviderWorkSessionSource(t.Context(), nil), 60*time.Second)
		defer cancel()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		consumed := ByteCount(0)
		for round := range 3 {
			settledIds := []server.Id{}
			for range 2 {
				contractId := createRedisAdmissionTest(ctx, f, 10).ContractId
				_ = asyncDebitTestSettle(ctx, contractId, 3)
				settledIds = append(settledIds, contractId)
			}
			member := deadlinePendingTestContract(t, ctx, f, 10, 4)
			var flushApplied, flushReleased int
			var flushBusy bool
			var flushErr error
			results := deadlineTurnDebitTestTurn(t, ctx, f, []server.Id{member}, func() {
				flushApplied, flushReleased, flushBusy, flushErr = flushTransferDebitBalance(testingWithTransferDebitOwnerWait(ctx, time.Millisecond), f.balanceId)
			})
			if flushErr != nil || !flushBusy || flushApplied != 0 || flushReleased != 0 {
				t.Fatalf("round %d: the flush's visit was not refused by the turn holding the owner: applied=%d released=%d busy=%t err=%v",
					round, flushApplied, flushReleased, flushBusy, flushErr)
			}
			if results[member].Charged != 4 {
				t.Fatalf("round %d: the turn charged its member %d, want 4", round, results[member].Charged)
			}
			consumed += 3 + 3 + 4
			credit, pending, applied := asyncDebitTestState(t, ctx, f.balanceId)
			if pending != 0 || applied != 0 {
				t.Fatalf("round %d: after the turn its grant keeps %d pending and %d applied debits; the flush, refused by every turn, never applies them",
					round, pending, applied)
			}
			if credit != 1000-consumed || Testing_NetEscrowByteCount(ctx, f.balanceId) != 0 {
				t.Fatalf("round %d: the grant holds %d with %d reserved, want %d and none", round, credit, Testing_NetEscrowByteCount(ctx, f.balanceId), 1000-consumed)
			}
			settled, payouts := deadlineTurnDebitTestEscrows(t, ctx, append(settledIds, member))
			if !slices.Equal(settled, []bool{true, true, true}) || !slices.Equal(payouts, []ByteCount{3, 3, 4}) {
				t.Fatalf("round %d: the escrows are settled %v with payouts %v, want each settled at its consumption", round, settled, payouts)
			}
		}
		applied, released, busy, err := flushTransferDebitBalance(ctx, f.balanceId)
		credit, _, _ := asyncDebitTestState(t, ctx, f.balanceId)
		if err != nil || busy || applied != 0 || released != 0 || credit != 1000-consumed {
			t.Fatal("the flush after the turns found debits to apply again", applied, released, busy, err, credit)
		}
	})
}

// A turn flushes at most TurnBatches batches of BatchSize debits, lowest
// contract first as the flush does, and another batch only within TurnBudget;
// the rest stays pending for the next turn or the flush, and the grant is
// debited exactly by what was applied.
func TestDeadlineOwnerTurnFlushesABoundedPartOfTheJournal(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		bounded := testingWithTransferDebitFlushSettings(ctx, func(settings *transferDebitFlushSettings) {
			settings.BatchSize = 2
			settings.TurnBatches = 2
			settings.TurnBudget = time.Hour
		})
		f := newNetEscrowOrderingTestFixture(t, ctx)
		for amount := range ByteCount(5) {
			contractId := createRedisAdmissionTest(ctx, f, 10).ContractId
			_ = asyncDebitTestSettle(ctx, contractId, amount+1)
		}
		member := deadlinePendingTestContract(t, ctx, f, 10, 6)
		before, _ := deadlineTurnDebitTestJournal(t, ctx, f.balanceId)
		_ = deadlineTurnDebitTestTurn(t, bounded, f, []server.Id{member}, nil)
		// five settlements of 1 to 5 bytes and the member's 6 bytes
		all := append(slices.Clone(before), member)
		slices.SortFunc(all, server.Id.Cmp)
		remaining, debits := deadlineTurnDebitTestJournal(t, ctx, f.balanceId)
		credit, pending, applied := asyncDebitTestState(t, ctx, f.balanceId)
		left := ByteCount(0)
		for _, debit := range debits {
			left += debit
		}
		if !slices.Equal(remaining, all[4:]) || pending != 2 || applied != 0 || credit != 1000-(21-left) {
			t.Fatal("the turn did not apply exactly its two batches of the lowest contracts", remaining, all, pending, applied, credit, left)
		}

		// With no budget left after its first batch, a turn runs that batch
		// alone: the next member's debit joins the two left, and two of the
		// three are applied.
		unbudgeted := testingWithTransferDebitFlushSettings(bounded, func(settings *transferDebitFlushSettings) { settings.TurnBudget = 0 })
		next := deadlinePendingTestContract(t, ctx, f, 10, 7)
		_ = deadlineTurnDebitTestTurn(t, unbudgeted, f, []server.Id{next}, nil)
		left3 := append(slices.Clone(remaining), next)
		slices.SortFunc(left3, server.Id.Cmp)
		remaining, debits = deadlineTurnDebitTestJournal(t, ctx, f.balanceId)
		credit, pending, applied = asyncDebitTestState(t, ctx, f.balanceId)
		if !slices.Equal(remaining, left3[2:]) || len(debits) != 1 || pending != 1 || applied != 0 || credit != 1000-(28-debits[0]) {
			t.Fatal("a turn past its budget ran more than one batch", remaining, left3, debits, pending, applied, credit)
		}
		applied, released, busy, err := flushTransferDebitBalance(ctx, f.balanceId)
		credit, pending, journalApplied := asyncDebitTestState(t, ctx, f.balanceId)
		if err != nil || busy || applied != 1 || released != 1 || credit != 1000-28 || pending+journalApplied != 0 ||
			Testing_NetEscrowByteCount(ctx, f.balanceId) != 0 {
			t.Fatal("the flush did not apply the rest exactly once", applied, released, busy, err, credit, pending, journalApplied)
		}
	})
}

// No debit is applied twice. A flush queued behind the turn is admitted when
// the turn releases the owner, after the turn's own batches, and finds nothing
// to apply. A turn's batch whose Redis release fails leaves its rows applied:
// the turn still succeeds, and the next flush releases and deletes them
// without debiting the grant again.
func TestDeadlineOwnerTurnFlushNeverDebitsTwice(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(WithProviderWorkSessionSource(t.Context(), nil), 60*time.Second)
		defer cancel()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		settled := createRedisAdmissionTest(ctx, f, 20).ContractId
		_ = asyncDebitTestSettle(ctx, settled, 11)
		member := deadlinePendingTestContract(t, ctx, f, 10, 5)

		// The flush waits in the owner's queue while the turn holds the owner.
		type flushResult struct {
			applied, released int
			busy              bool
			err               error
		}
		queued := make(chan flushResult, 1)
		_ = deadlineTurnDebitTestTurn(t, ctx, f, []server.Id{member}, func() {
			key := server.NewPgOwnershipKey("transfer_balance", f.balanceId)
			waiting := make(chan uint32, 1)
			observed := server.Testing_WithPgOwnershipObservation(testingWithTransferDebitOwnerWait(ctx, 30*time.Second), func(event server.PgOwnershipEvent) {
				if event.Kind == server.PgOwnershipWaiting && slices.Contains(event.Keys, key) {
					waiting <- event.BackendPid
				}
			})
			go func() {
				applied, released, busy, err := flushTransferDebitBalance(observed, f.balanceId)
				queued <- flushResult{applied: applied, released: released, busy: busy, err: err}
			}()
			var pid uint32
			select {
			case pid = <-waiting:
			case <-ctx.Done():
				t.Fatal("the flush did not wait for the owner", ctx.Err())
			}
			for !transferDebitTestOwnerQueued(t, ctx, pid) {
				select {
				case result := <-queued:
					t.Fatal("the flush returned instead of waiting for the owner", result)
				case <-ctx.Done():
					t.Fatal("the flush did not queue for the owner", ctx.Err())
				case <-time.After(time.Millisecond):
				}
			}
		})
		var result flushResult
		select {
		case result = <-queued:
		case <-ctx.Done():
			t.Fatal("the queued flush did not finish", ctx.Err())
		}
		credit, pending, applied := asyncDebitTestState(t, ctx, f.balanceId)
		if result.err != nil || result.busy || result.applied != 0 || result.released != 0 ||
			credit != 1000-16 || pending+applied != 0 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 0 {
			t.Fatal("the flush queued behind the turn applied the turn's debits again", result, credit, pending, applied)
		}

		// The turn's release is lost after Redis ran it.
		next := deadlinePendingTestContract(t, ctx, f, 10, 7)
		hook := &asyncDebitReleaseHook{key: redisContractReservationKeys(f.balanceId)[0], after: true}
		hook.enabled.Store(true)
		asyncDebitInstallHook(ctx, hook)
		results := deadlineTurnDebitTestTurn(t, ctx, f, []server.Id{next}, nil)
		credit, pending, applied = asyncDebitTestState(t, ctx, f.balanceId)
		if hook.hits.Load() == 0 || results[next].Charged != 7 || credit != 1000-23 || pending != 0 || applied != 1 {
			t.Fatal("a turn whose release failed did not keep its applied debit for replay", hook.hits.Load(), results[next], credit, pending, applied)
		}
		hook.enabled.Store(false)
		replayed, released, busy, err := flushTransferDebitBalance(ctx, f.balanceId)
		credit, pending, applied = asyncDebitTestState(t, ctx, f.balanceId)
		if err != nil || busy || replayed != 0 || released != 1 || credit != 1000-23 || pending+applied != 0 ||
			Testing_NetEscrowByteCount(ctx, f.balanceId) != 0 {
			t.Fatal("the flush debited the turn's applied debit again", replayed, released, busy, err, credit, pending, applied)
		}
	})
}

// The closes of a turn are those of a turn without its flush: the same
// charges, escrow payouts and outcomes; the flush then brings the grant to the
// same balance, with no journal and no reservation left either way.
func TestDeadlineOwnerTurnFlushLeavesItsClosesUnchanged(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		type closed struct {
			charged []ByteCount
			settled []bool
			payouts []ByteCount
			credit  ByteCount
		}
		// Four members whose room runs out partway, after an earlier
		// settlement of 850 bytes, and one more pending settlement.
		run := func(turnCtx context.Context) (out closed) {
			f := newNetEscrowOrderingTestFixture(t, ctx)
			var contractIds []server.Id
			for range 4 {
				contractIds = append(contractIds, deadlinePendingTestContract(t, ctx, f, 100, 60))
			}
			slices.SortFunc(contractIds, server.Id.Cmp)
			earlier := createRedisAdmissionTest(ctx, f, 10).ContractId
			_ = asyncDebitTestSettle(ctx, earlier, 9)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_debit_journal(contract_id,balance_id,shard,debit_byte_count)
					VALUES($1,$2,$3,841)`, server.NewId(), f.balanceId, transferDebitShard(f.balanceId)))
			})
			results := deadlineTurnDebitTestTurn(t, turnCtx, f, contractIds, nil)
			for _, contractId := range contractIds {
				if results[contractId].Outcome != ContractOutcomeSettled {
					t.Fatal("a member did not settle", results[contractId])
				}
				out.charged = append(out.charged, results[contractId].Charged)
			}
			_, _, _, err := flushTransferDebitBalance(ctx, f.balanceId)
			server.Raise(err)
			out.settled, out.payouts = deadlineTurnDebitTestEscrows(t, ctx, append(contractIds, earlier))
			var pending, applied int
			out.credit, pending, applied = asyncDebitTestState(t, ctx, f.balanceId)
			if pending+applied != 0 || Testing_NetEscrowByteCount(ctx, f.balanceId) != 0 {
				t.Fatal("the grant kept journal rows or reservations", pending, applied, Testing_NetEscrowByteCount(ctx, f.balanceId))
			}
			return
		}
		without := run(testingWithTransferDebitFlushSettings(ctx, func(settings *transferDebitFlushSettings) { settings.TurnBatches = 0 }))
		with := run(ctx)
		if !slices.Equal(without.charged, []ByteCount{60, 60, 30, 0}) {
			t.Fatal("the turn without its flush did not charge as a read per member", without.charged)
		}
		if !slices.Equal(with.charged, without.charged) || !slices.Equal(with.settled, without.settled) ||
			!slices.Equal(with.payouts, without.payouts) || with.credit != without.credit || with.credit != 0 {
			t.Fatal("the turn's flush changed its closes", with, without)
		}
	})
}
