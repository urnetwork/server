// The contract horizon reaper's SN hold (ContractHorizonSnHold): a horizon
// shorter than 18 days waits for the SN epochs not yet recorded, so the
// reaper never archives a contract an epoch build can still read live.
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A synthetic SN deployment for the hold's tests: its chain sync anchor at
// anchorBlock, at anchorTime, and epochs whose windows open 12 s a block
// before it.
type snHoldTestChain struct {
	deploymentKey string
	anchorBlock   int64
	anchorTime    time.Time
}

func newSnHoldTestChain(t testing.TB, ctx context.Context, anchorTime time.Time) *snHoldTestChain {
	t.Helper()
	chain := &snHoldTestChain{
		deploymentKey: "964:0xsnholdtest",
		anchorBlock:   9_000_000,
		anchorTime:    anchorTime.UTC(),
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx,
			`INSERT INTO st_chain_sync (deployment_key, singleton_id, high_water_block, update_time, block_hash) VALUES ($1, 1, $2, $3, '')`,
			chain.deploymentKey, chain.anchorBlock, chain.anchorTime))
	}, server.TxReadCommitted, server.OptNoRetry())
	return chain
}

// An epoch whose window opened ago before the anchor. Finalized is recorded,
// open is not (the v1 rule, with no v2 activation).
func (self *snHoldTestChain) epoch(t testing.TB, ctx context.Context, epoch int64, ago time.Duration, status string) {
	t.Helper()
	start := self.anchorBlock - int64(ago/(12*time.Second))
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx,
			`INSERT INTO st_epoch (deployment_key, epoch, start_block, commit_deadline_block, trails_deadline_block, finalize_block, status) VALUES ($1, $2, $3::bigint, $3::bigint + 51600, $3::bigint + 51600, $3::bigint + 64800, $4)`,
			self.deploymentKey, epoch, start, status))
	}, server.TxReadCommitted, server.OptNoRetry())
}

// Records an epoch.
func (self *snHoldTestChain) record(t testing.TB, ctx context.Context, epoch int64) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx,
			`UPDATE st_epoch SET status = 'finalized', finalized_time = now() WHERE deployment_key = $1 AND epoch = $2`,
			self.deploymentKey, epoch))
	}, server.TxReadCommitted, server.OptNoRetry())
}

// The root cause of 2026-12-17's question: the horizon alone kept the SN
// epochs' contracts, so a 16-day control (owner: "16 days, after epoch 10")
// would have archived the live rows of a missed epoch still waiting for the
// next root, and its amended build would fail on them (stEpochAmendedUsage).
//
// Epoch 8 is recorded; epoch 9's window opened 17 days ago and is not
// recorded (its commit missed, the next root records it); epoch 10, the
// latest, opened 10 days ago. The floor is a week before epoch 9's window, 24
// days back, so the hold stops at 18 days: at horizonDays 16 the contracts
// that closed 16.5 days ago (in epoch 9's window) and 17.5 days ago (in its
// margin) stay live, one 15 days old stays, and one 19 days old goes, into the
// archive, as at 18 days before the hold. The contract days' retirement
// follows the same 18 days. Once epoch 9 is recorded the floor is a week
// before epoch 10's window, 17 days: the contract 17.5 days old goes, without
// a copy since no epoch reads it any more, the one 16.5 days old stays. Once
// epoch 10 is recorded and epoch 11 opens, the floor is 10 days back and 16
// days applies: the contract 16.5 days old goes, without a copy too, and only
// the one 15 days old stays.
func TestContractHorizonKeepsAnUnrecordedSnEpochAtSixteenDays(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer removeHorizonTestControl(t, ctx)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const day = 24 * time.Hour
		now := server.NowUtc().Truncate(time.Millisecond)

		chain := newSnHoldTestChain(t, ctx, now)
		chain.epoch(t, ctx, 8, 24*day, "finalized")
		chain.epoch(t, ctx, 9, 17*day, "open")
		chain.epoch(t, ctx, 10, 10*day, "open")

		// credit-bearing and unswept, so nothing but the horizon keeps them;
		// each closes an hour after its mint
		closedAgo := func(age time.Duration) *horizonTestContract {
			contract := newHorizonTestContract(now.Add(-age-time.Hour), "settled")
			contract.unswept = true
			return contract
		}
		pastHold := closedAgo(19 * day)
		inMargin := closedAgo(17*day + 12*time.Hour)
		inWindow := closedAgo(16*day + 12*time.Hour)
		recent := closedAgo(15 * day)
		insertHorizonTestContracts(t, ctx, f, pastHold, inMargin, inWindow, recent)

		live := func(contract *horizonTestContract) bool {
			rows, _ := countHorizonTestRows(t, ctx, contract.contractId)
			return rows[0] == 1
		}
		archivedGone := func(contract *horizonTestContract) bool {
			rows, archived := countHorizonTestRows(t, ctx, contract.contractId)
			return rows == [6]int{} && archived == 1
		}
		goneWithoutCopy := func(contract *horizonTestContract) bool {
			rows, archived := countHorizonTestRows(t, ctx, contract.contractId)
			return rows == [6]int{} && archived == 0
		}
		setHorizonTestControl(t, ctx, map[string]string{"mode": "on", horizonTestDaysField: "16"})
		run := func() *ContractHorizonReport {
			report, _, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, horizonTestSettings())
			if err != nil {
				t.Fatal(err)
			}
			checkHorizonTestExported(t, now, report)
			return report
		}
		// the contract days' retirement, as its task reads the horizon
		dayRetention := func() time.Duration {
			return server.ContractDayRetention(WithContractHorizonControl(ctx))
		}

		report := run()
		if !live(inWindow) || !live(inMargin) {
			t.Fatalf("a 16-day horizon archived a contract that epoch 9, not yet recorded, still reads live: in its window %t, in its margin %t; horizon %s",
				live(inWindow), live(inMargin), now.Sub(report.HorizonTime))
		}
		if !live(recent) || !archivedGone(pastHold) {
			t.Fatalf("past the 18-day hold the contract 19 days old stays (%t), or the one 15 days old went (%t)", live(pastHold), !live(recent))
		}
		if !report.HorizonTime.Equal(now.Add(-18*day)) || report.Deleted["transfer_contract"] != 1 || report.Archived != 1 || report.FinalUsage != 0 {
			t.Fatalf("the horizon held by epoch 9 is not 18 days: %s, %+v", now.Sub(report.HorizonTime), report)
		}
		if retention := dayRetention(); retention != 18*day {
			t.Fatalf("the contract days retire at %s while epoch 9 is not recorded", retention)
		}

		chain.record(t, ctx, 9)
		report = run()
		if !goneWithoutCopy(inMargin) || !live(inWindow) || !live(recent) || report.Archived != 0 || report.FinalUsage != 1 {
			t.Fatalf("with epoch 9 recorded the horizon is not epoch 10's floor, 17 days: 17.5 days old gone without a copy %t, 16.5 live %t, 15 live %t; horizon %s",
				goneWithoutCopy(inMargin), live(inWindow), live(recent), now.Sub(report.HorizonTime))
		}
		if !report.HorizonTime.Equal(now.Add(-17 * day)) {
			t.Fatalf("the horizon held by epoch 10 is not 17 days: %s", now.Sub(report.HorizonTime))
		}

		chain.record(t, ctx, 10)
		chain.epoch(t, ctx, 11, 3*day, "open")
		report = run()
		if !goneWithoutCopy(inWindow) || !live(recent) {
			t.Fatalf("with epochs 9 and 10 recorded the 16-day horizon does not apply: 16.5 days old gone without a copy %t, 15 live %t; horizon %s",
				goneWithoutCopy(inWindow), live(recent), now.Sub(report.HorizonTime))
		}
		if !report.HorizonTime.Equal(now.Add(-16 * day)) {
			t.Fatalf("the horizon is not the control's 16 days: %s", now.Sub(report.HorizonTime))
		}
		if retention := dayRetention(); retention != 16*day {
			t.Fatalf("the contract days retire at %s with every epoch recorded", retention)
		}
	})
}

// A window the floor cannot place (no chain sync anchor) holds the whole 18
// days, as the archive holds its weeks; with no epoch at all the control's
// horizon applies, as before the hold.
func TestContractHorizonSnHoldWithoutAPlacedWindow(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer removeHorizonTestControl(t, ctx)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const day = 24 * time.Hour
		now := server.NowUtc().Truncate(time.Millisecond)
		contract := newHorizonTestContract(now.Add(-17*day-time.Hour), "settled")
		contract.unswept = true
		insertHorizonTestContracts(t, ctx, f, contract)
		setHorizonTestControl(t, ctx, map[string]string{"mode": "on", horizonTestDaysField: "16"})
		run := func() *ContractHorizonReport {
			report, _, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, horizonTestSettings())
			if err != nil {
				t.Fatal(err)
			}
			return report
		}

		// an epoch of a deployment with no chain sync row: its window is not placed
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx,
				`INSERT INTO st_epoch (deployment_key, epoch, start_block, commit_deadline_block, trails_deadline_block, finalize_block, status) VALUES ('964:0xsnholdunplaced', 1, 100, 51700, 51700, 64900, 'open')`))
		}, server.TxReadCommitted, server.OptNoRetry())
		if report := run(); !report.HorizonTime.Equal(now.Add(-18*day)) || report.Deleted["transfer_contract"] != 0 {
			t.Fatalf("an unplaced window does not hold 18 days: %s, %+v", now.Sub(report.HorizonTime), report)
		}
		if rows, _ := countHorizonTestRows(t, ctx, contract.contractId); rows[0] != 1 {
			t.Fatal("an unplaced window let a contract 17 days old go")
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM st_epoch WHERE deployment_key = '964:0xsnholdunplaced'`))
		}, server.TxReadCommitted, server.OptNoRetry())
		if report := run(); !report.HorizonTime.Equal(now.Add(-16*day)) || report.Deleted["transfer_contract"] != 1 {
			t.Fatalf("with no epoch the horizon is not the control's 16 days: %s, %+v", now.Sub(report.HorizonTime), report)
		}
	})
}
