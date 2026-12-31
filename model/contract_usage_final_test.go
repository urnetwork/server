// The delete passes leave no copy of a contract's usage once every SN epoch
// that could read it is recorded (contract_usage_final.go).
package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// Pure: the code drops final usage; the control says drop or keep, and a value
// that is neither keeps. Without an epoch, or with one whose window cannot be
// placed, no time is final.
func TestContractUsageFinalTimeFollowsTheControlAndTheFloor(t *testing.T) {
	settings := DefaultContractHorizonSettings()
	floor := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	unplaced := time.Time{}
	field := ContractHorizonControlFieldFinalUsage
	for _, c := range []struct {
		name   string
		fields map[string]string
		floor  *time.Time
		want   *time.Time
	}{
		{name: "no control", fields: map[string]string{}, floor: &floor, want: &floor},
		{name: "another field only", fields: map[string]string{ContractHorizonControlFieldMode: "on"}, floor: &floor, want: &floor},
		{name: "drop", fields: map[string]string{field: " drop "}, floor: &floor, want: &floor},
		{name: "keep", fields: map[string]string{field: "keep"}, floor: &floor},
		{name: "a value that does not parse", fields: map[string]string{field: "Drop"}, floor: &floor},
		{name: "an empty value", fields: map[string]string{field: ""}, floor: &floor},
		{name: "no epoch", fields: map[string]string{}},
		{name: "a window that cannot be placed", fields: map[string]string{}, floor: &unplaced},
	} {
		got := contractUsageFinalTime(NarrowContractHorizonControl(c.fields, settings), c.floor)
		if (got == nil) != (c.want == nil) || got != nil && !got.Equal(*c.want) {
			t.Errorf("%s: final time %v, want %v", c.name, got, c.want)
		}
	}
	settings.KeepFinalUsage = true
	if got := contractUsageFinalTime(NarrowContractHorizonControl(map[string]string{}, settings), &floor); got != nil {
		t.Errorf("settings that keep copies name %v as final", got)
	}
}

// A chain whose epoch 1 is recorded and whose epoch 2, open, began ago before
// now, so usage that closed before a week earlier is final.
func newUsageFinalTestChain(t testing.TB, ctx context.Context, now time.Time, ago time.Duration) {
	t.Helper()
	chain := newSnHoldTestChain(t, ctx, now)
	chain.epoch(t, ctx, 1, ago+7*24*time.Hour, "finalized")
	chain.epoch(t, ctx, 2, ago, "open")
}

// The switch, on the pass that deletes at the horizon: with `keep` a contract
// whose epochs are all recorded still leaves its copy, and with the control
// gone, which is how the code runs by itself, the next one leaves none.
func TestContractHorizonFinalUsageControl(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer removeHorizonTestControl(t, ctx)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const day = 24 * time.Hour
		now := server.NowUtc().Truncate(time.Millisecond)
		newUsageFinalTestChain(t, ctx, now, 3*day)
		contractOf := func() *horizonTestContract {
			contract := newHorizonTestContract(now.Add(-20*day), "settled")
			contract.unswept = true
			insertHorizonTestContracts(t, ctx, f, contract)
			return contract
		}
		settings := horizonTestSettings()
		settings.Horizon = 16 * day
		run := func() *ContractHorizonReport {
			report, _, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, settings)
			if err != nil {
				t.Fatal(err)
			}
			return report
		}

		kept := contractOf()
		setHorizonTestControl(t, ctx, map[string]string{ContractHorizonControlFieldFinalUsage: ContractHorizonFinalUsageKeep})
		report := run()
		if rows, archived := countHorizonTestRows(t, ctx, kept.contractId); rows != [6]int{} || archived != 1 || report.Archived != 1 || report.FinalUsage != 0 {
			t.Fatalf("with keep: rows %v, copies %d, report %+v", rows, archived, report)
		}

		removeHorizonTestControl(t, ctx)
		dropped := contractOf()
		report = run()
		if rows, archived := countHorizonTestRows(t, ctx, dropped.contractId); rows != [6]int{} || archived != 0 || report.Archived != 0 || report.FinalUsage != 1 {
			t.Fatalf("without the control: rows %v, copies %d, report %+v", rows, archived, report)
		}
		if _, archived := countHorizonTestRows(t, ctx, kept.contractId); archived != 1 {
			t.Fatal("a copy made before went with the switch")
		}
	})
}

// What an epoch reads does not change when its contracts are deleted while it
// is not recorded: past the 18-day hold their copies stand in for them, to the
// same provider totals. The recorded epoch before it leaves none. This is the
// rule that a copy ends only when nothing can read it.
func TestContractUsageFinalKeepsWhatAnUnrecordedEpochReads(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer removeHorizonTestControl(t, ctx)
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const day = 24 * time.Hour
		now := server.NowUtc().Truncate(time.Millisecond)
		chain := newSnHoldTestChain(t, ctx, now)
		// epoch 5's window opened 26 days ago and is still not recorded; the
		// floor is 33 days back
		chain.epoch(t, ctx, 4, 33*day, "finalized")
		chain.epoch(t, ctx, 5, 26*day, "open")
		chain.epoch(t, ctx, 6, 19*day, "open")
		contractOf := func(age time.Duration) *horizonTestContract {
			contract := newHorizonTestContract(now.Add(-age), "settled")
			contract.unswept = true
			return contract
		}
		final := contractOf(34 * day)
		read := []*horizonTestContract{contractOf(25 * day), contractOf(23 * day), contractOf(20 * day)}
		insertHorizonTestContracts(t, ctx, f, append([]*horizonTestContract{final}, read...)...)

		usage := func() int64 {
			usages, err := GetStEpochProviderUsageAtEpoch(ctx, 5, now.Add(-26*day), now.Add(-19*day))
			if err != nil {
				t.Fatal(err)
			}
			var total int64
			for _, provider := range usages {
				total += provider.PayoutByteCount
			}
			return total
		}
		before := usage()
		if before != 3*1024 {
			t.Fatalf("the epoch reads %d bytes before the pass, want %d", before, 3*1024)
		}
		settings := horizonTestSettings()
		settings.Horizon = 16 * day
		report, _, err := RemoveContractsPastHorizon(ctx, now, ContractHorizonCursor{}, settings)
		if err != nil {
			t.Fatal(err)
		}
		if report.Deleted["transfer_contract"] != 4 || report.Archived != 3 || report.FinalUsage != 1 {
			t.Fatalf("the pass deleted %v, copied %d and left %d without a copy", report.Deleted, report.Archived, report.FinalUsage)
		}
		if after := usage(); after != before {
			t.Fatalf("the epoch reads %d bytes after the pass, %d before", after, before)
		}
		if _, archived := countHorizonTestRows(t, ctx, final.contractId); archived != 0 {
			t.Fatal("the recorded epoch's contract left a copy")
		}
	})
}

// The due reaper deletes contracts older than every week the archive keeps:
// a copy would land in the default partition, which is never dropped.
func TestDueContractReaperLeavesNoFinalCopy(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const day = 24 * time.Hour
		now := server.NowUtc().Truncate(time.Millisecond)
		newUsageFinalTestChain(t, ctx, now, 3*day)
		final := newHorizonTestContract(now.Add(-120*day), "settled")
		recent := newHorizonTestContract(now.Add(-5*day), "settled")
		final.unswept, recent.unswept = true, true
		insertHorizonTestContracts(t, ctx, f, final, recent)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET reap_time=$1 WHERE contract_id=ANY($2)`,
				now.Add(-time.Hour), []server.Id{final.contractId, recent.contractId}))
		})
		reaper := newDueContractReaper(now, now.Add(-StragglerContractExpiration), 10, now.Add(time.Hour))
		reaper.horizonSettings = horizonTestSettings()
		if stop := reaper.removeDue(ctx); stop != dueContractReapStopDrained {
			t.Fatalf("the due pass stopped for %q", stop)
		}
		if rows, archived := countHorizonTestRows(t, ctx, final.contractId); rows != [6]int{} || archived != 0 {
			t.Errorf("the final contract: rows %v, copies %d", rows, archived)
		}
		if rows, archived := countHorizonTestRows(t, ctx, recent.contractId); rows != [6]int{} || archived != 1 {
			t.Errorf("the contract its epoch still reads: rows %v, copies %d", rows, archived)
		}
	})
}
