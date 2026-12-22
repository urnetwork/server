// The operator's two copies into the side tables of a HOT contract close
// against PostgreSQL (contract_hot_close_fill.go): a closer whose snapshot is
// older than the copy leaves a side row the run finds and repairs, a
// transaction that never ends stops the run before it writes the state row, and
// so does a missing trigger or a missing state row; a dry run writes nothing, a
// repeat does nothing, and the close set completes only once few closes from
// before the triggers are missing. Barriers order everything; no sleep does.
package server

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Small batches, so every page boundary is crossed, and short waits.
func contractHotCloseFillTestSettings() *ContractHotCloseFillSettings {
	settings := DefaultContractHotCloseFillSettings()
	settings.CopyBatch = 2
	settings.VerifyBatch = 2
	settings.MaxRowsPerSecond = 0
	settings.RetryInterval = 10 * time.Millisecond
	settings.SettleTimeout = time.Minute
	settings.SettlePollInterval = 10 * time.Millisecond
	return settings
}

func contractHotCloseFillTestExec(t testing.TB, ctx context.Context, sql string, args ...any) int64 {
	t.Helper()
	var affected int64
	Tx(ctx, func(tx PgTx) {
		affected = RaisePgResult(tx.Exec(ctx, sql, args...)).RowsAffected()
	}, TxReadCommitted, OptNoRetry())
	return affected
}

// The contracts from before the operator's step: count open ones, count closed
// ones and one canceled without a close time.
type contractHotCloseFillTestContracts struct {
	open, closed []Id
	unstamped    Id
}

func contractHotCloseFillTestDatabase(t testing.TB, ctx context.Context, count int) *contractHotCloseFillTestContracts {
	t.Helper()
	now := NowUtc()
	contracts := &contractHotCloseFillTestContracts{unstamped: testContractIdAt(now.Add(-50 * time.Minute))}
	for i := range count {
		open := testContractIdAt(now.Add(-time.Duration(i+1) * time.Minute))
		testInsertContractRows(t, ctx, open, false)
		contracts.open = append(contracts.open, open)
		closed := testContractIdAt(now.Add(-time.Duration(i+1) * time.Hour))
		testInsertContractRows(t, ctx, closed, true)
		contracts.closed = append(contracts.closed, closed)
	}
	testInsertContractRows(t, ctx, contracts.unstamped, false)
	contractHotCloseFillTestExec(t, ctx, `UPDATE transfer_contract SET outcome = 'canceled' WHERE contract_id = $1`, contracts.unstamped)
	contractHotCloseFillTestExec(t, ctx, ContractHotCloseOperatorSql)
	return contracts
}

// Requires each named side table to hold exactly its contracts, with every
// column the contract's.
func requireContractHotCloseFillExact(t testing.TB, ctx context.Context, tables ...string) {
	t.Helper()
	mirrors := map[string][2]string{
		"contract_open_set":        {contractOpenSetColumns, "outcome IS NULL"},
		"contract_close_unstamped": {"contract_id, outcome", "outcome IS NOT NULL AND close_time IS NULL"},
		"contract_close_set":       {contractCloseSetColumns, "close_time IS NOT NULL"},
	}
	for _, table := range tables {
		mirror, ok := mirrors[table]
		if !ok {
			t.Fatalf("%s is no side table", table)
		}
		differences := testContractPartitionScalar[int64](t, ctx, fmt.Sprintf(`
			SELECT count(*) FROM (
				(SELECT %[2]s FROM %[1]s EXCEPT ALL SELECT %[2]s FROM transfer_contract WHERE %[3]s)
				UNION ALL
				(SELECT %[2]s FROM transfer_contract WHERE %[3]s EXCEPT ALL SELECT %[2]s FROM %[1]s)
			) AS differences
		`, table, mirror[0], mirror[1]))
		if differences != 0 {
			t.Fatalf("%s differs from its contracts in %d row(s)", table, differences)
		}
	}
}

func contractHotCloseFillTestCompleteTime(t testing.TB, ctx context.Context, column string) *time.Time {
	t.Helper()
	return testContractPartitionScalar[*time.Time](t, ctx, fmt.Sprintf(`SELECT %s FROM contract_hot_close_state WHERE singleton`, column))
}

func contractHotCloseFillTestHolds(t testing.TB, ctx context.Context, table string, contractId Id) bool {
	t.Helper()
	return testContractPartitionScalar[bool](t, ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE contract_id = $1)`, table), contractId)
}

// A transaction whose snapshot is older than anything the run commits. run
// executes statements in it and commits; end only ends it.
type contractHotCloseFillTestOlderTransaction struct {
	run func(statement string, args ...any)
	end func()
}

func contractHotCloseFillTestOlder(t testing.TB, ctx context.Context) *contractHotCloseFillTestOlderTransaction {
	t.Helper()
	type step struct {
		statement string
		args      []any
	}
	steps := make(chan *step)
	begun := make(chan struct{})
	ended := make(chan any, 1)
	go func() {
		ended <- testContractPartitionRecover(func() {
			Tx(ctx, func(tx PgTx) {
				// the first statement takes the snapshot
				var one int
				Raise(tx.QueryRow(ctx, `SELECT count(*) FROM contract_open_set`).Scan(&one))
				close(begun)
				if step := <-steps; step != nil {
					RaisePgResult(tx.Exec(ctx, step.statement, step.args...))
				}
			}, TxRepeatableRead, OptNoRetry())
		})
	}()
	select {
	case <-begun:
	case err := <-ended:
		t.Fatalf("the older transaction did not start: %v", err)
	}
	finish := func(next *step) {
		t.Helper()
		steps <- next
		if err := <-ended; err != nil {
			t.Fatalf("the older transaction failed: %v", err)
		}
	}
	return &contractHotCloseFillTestOlderTransaction{
		run: func(statement string, args ...any) {
			t.Helper()
			finish(&step{statement: statement, args: args})
		},
		end: func() {
			t.Helper()
			finish(nil)
		},
	}
}

// The race a copy cannot see: a repeatable read transaction from before the
// copy closes a contract the copy has just written. Its capture deletes a side
// row its snapshot does not hold, so the row stays, of a closed contract, for
// good. The run finds it once that transaction has ended, removes it, and
// writes the state row only after a round that found nothing.
func TestContractOpenSetFillRepairsACloseFromAnOlderSnapshot(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		contracts := contractHotCloseFillTestDatabase(t, ctx, 5)
		older := contractHotCloseFillTestOlder(t, ctx)
		closed := contracts.open[2]
		settings := contractHotCloseFillTestSettings()
		settings.afterCopyForTest = func() {
			older.run(`UPDATE transfer_contract SET outcome = 'canceled', close_time = $2 WHERE contract_id = $1`, closed, NowUtc())
			if !contractHotCloseFillTestHolds(t, ctx, "contract_open_set", closed) {
				t.Fatal("the older closer's capture deleted the copied row, so the test proves nothing")
			}
		}
		rounds := []int{}
		settings.beforeVerifyForTest = func(round int) {
			rounds = append(rounds, round)
			if complete := contractHotCloseFillTestCompleteTime(t, ctx, "open_set_complete_time"); complete != nil {
				t.Fatalf("the state row says complete before round %d", round)
			}
		}
		report, err := FillContractOpenSet(ctx, false, settings, testContractPartitionLogf(t))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(rounds, []int{1, 2}) || report.Rounds != 2 {
			t.Fatalf("verified in rounds %v, reported %d, want two", rounds, report.Rounds)
		}
		openSet, unstamped := report.Sides[0], report.Sides[1]
		if openSet.Copied != 5 || unstamped.Copied != 1 {
			t.Fatalf("copied %d open and %d unstamped, want 5 and 1", openSet.Copied, unstamped.Copied)
		}
		if openSet.Repaired.Stale != 1 || openSet.Repaired.Missing != 0 || openSet.Repaired.Different != 0 || !openSet.Last.clean() || openSet.Last.SideRows != 4 {
			t.Fatalf("the open set's repair = %+v, its last round = %+v", openSet.Repaired, openSet.Last)
		}
		if complete := contractHotCloseFillTestCompleteTime(t, ctx, "open_set_complete_time"); complete == nil || report.CompleteTime == nil || !complete.Equal(*report.CompleteTime) {
			t.Fatalf("the state row says %v, the report %v", complete, report.CompleteTime)
		}
		requireContractHotCloseFillExact(t, ctx, "contract_open_set", "contract_close_unstamped")
	})
}

// Every way a side row can be wrong is found and repaired: a row of a closed
// contract, one with another column value, and an open contract without one.
// The mirror check, a dry run, counts them and changes nothing.
func TestContractOpenSetFillRepairsEveryKindOfDifference(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		contracts := contractHotCloseFillTestDatabase(t, ctx, 5)
		settings := contractHotCloseFillTestSettings()

		dry, err := FillContractOpenSet(ctx, true, settings, testContractPartitionLogf(t))
		if err != nil {
			t.Fatal(err)
		}
		if dry.Sides[0].Last.Missing != 5 || dry.Sides[1].Last.Missing != 1 || dry.Sides[0].Copied != 0 || dry.CompleteTime != nil {
			t.Fatalf("the dry run before the fill = %+v, %+v", dry.Sides[0], dry.Sides[1])
		}
		if rows := testContractPartitionScalar[int64](t, ctx, `SELECT (SELECT count(*) FROM contract_open_set) + (SELECT count(*) FROM contract_close_unstamped)`); rows != 0 {
			t.Fatalf("the dry run wrote %d row(s)", rows)
		}
		if complete := contractHotCloseFillTestCompleteTime(t, ctx, "open_set_complete_time"); complete != nil {
			t.Fatal("the dry run wrote the state row")
		}

		damaged := ""
		damage := func() {
			contractHotCloseFillTestExec(t, ctx, `INSERT INTO contract_open_set (`+contractOpenSetColumns+`) SELECT `+contractOpenSetColumns+` FROM transfer_contract WHERE contract_id = $1`, contracts.closed[1])
			contractHotCloseFillTestExec(t, ctx, `UPDATE contract_open_set SET dispute = NOT dispute WHERE contract_id = $1`, contracts.open[0])
			contractHotCloseFillTestExec(t, ctx, `DELETE FROM contract_open_set WHERE contract_id = $1`, contracts.open[4])
			contractHotCloseFillTestExec(t, ctx, `UPDATE contract_close_unstamped SET outcome = 'settled' WHERE contract_id = $1`, contracts.unstamped)
			mirror, err := FillContractOpenSet(ctx, true, contractHotCloseFillTestSettings(), testContractPartitionLogf(t))
			if err != nil {
				t.Fatal(err)
			}
			damaged = fmt.Sprintf("%+v %+v", mirror.Sides[0].Last, mirror.Sides[1].Last)
		}
		settings.afterCopyForTest = damage
		report, err := FillContractOpenSet(ctx, false, settings, testContractPartitionLogf(t))
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("%+v %+v", ContractHotCloseFindings{SideRows: 5, Contracts: 5, Missing: 1, Stale: 1, Different: 1}, ContractHotCloseFindings{SideRows: 1, Contracts: 1, Different: 1}); damaged != want {
			t.Fatalf("the mirror check of the damage\n %s\nwant\n %s", damaged, want)
		}
		if repaired := report.Sides[0].Repaired; repaired.Missing != 1 || repaired.Stale != 1 || repaired.Different != 1 || report.Sides[1].Repaired.Different != 1 || report.Rounds != 2 {
			t.Fatalf("repaired %+v and %+v in %d rounds", repaired, report.Sides[1].Repaired, report.Rounds)
		}
		requireContractHotCloseFillExact(t, ctx, "contract_open_set", "contract_close_unstamped")

		// a repeat does nothing, whatever it would find
		contractHotCloseFillTestExec(t, ctx, `DELETE FROM contract_open_set WHERE contract_id = $1`, contracts.open[1])
		settings.afterCopyForTest = func() { t.Fatal("a complete set was copied again") }
		repeat, err := FillContractOpenSet(ctx, false, settings, testContractPartitionLogf(t))
		if err != nil || !repeat.AlreadyComplete || repeat.CompleteTime == nil || !repeat.CompleteTime.Equal(*report.CompleteTime) {
			t.Fatalf("the repeat = %+v, %v", repeat, err)
		}
		mirror, err := FillContractOpenSet(ctx, true, settings, testContractPartitionLogf(t))
		if err != nil || mirror.Sides[0].Last.Missing != 1 {
			t.Fatalf("the mirror check of a complete set = %+v, %v", mirror.Sides[0], err)
		}

		// after the drop of the open contracts' index a page would walk every
		// contract, so the check refuses, and a repeat still does nothing
		contractHotCloseFillTestExec(t, ctx, `DROP INDEX transfer_contract_outcome_null`)
		if _, err := FillContractOpenSet(ctx, true, settings, testContractPartitionLogf(t)); err == nil || !strings.Contains(err.Error(), "transfer_contract_outcome_null is dropped") {
			t.Fatalf("the mirror check without the open contracts' index = %v", err)
		}
		if repeat, err := FillContractOpenSet(ctx, false, settings, testContractPartitionLogf(t)); err != nil || !repeat.AlreadyComplete {
			t.Fatalf("the repeat without the open contracts' index = %+v, %v", repeat, err)
		}
	})
}

// The run writes the state row only after every transaction from before the
// copy has ended: one that stays open past the settle's bound fails the run by
// name and changes no state, and the next run finishes.
func TestContractOpenSetFillWaitsForOlderTransactions(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		contractHotCloseFillTestDatabase(t, ctx, 3)
		older := contractHotCloseFillTestOlder(t, ctx)
		settings := contractHotCloseFillTestSettings()
		settings.SettleTimeout = 0
		settings.beforeVerifyForTest = func(int) { t.Fatal("a round started under an older transaction") }
		_, err := FillContractOpenSet(ctx, false, settings, testContractPartitionLogf(t))
		var unsettled *ContractHotCloseUnsettledError
		if !errors.As(err, &unsettled) || len(unsettled.Blockers) != 1 || !strings.HasPrefix(unsettled.Blockers[0], "pid ") {
			t.Fatalf("the run under an older transaction ended with %v", err)
		}
		if complete := contractHotCloseFillTestCompleteTime(t, ctx, "open_set_complete_time"); complete != nil {
			t.Fatal("an unsettled run wrote the state row")
		}
		older.end()

		settings = contractHotCloseFillTestSettings()
		report, err := FillContractOpenSet(ctx, false, settings, testContractPartitionLogf(t))
		if err != nil || report.CompleteTime == nil || report.Sides[0].Copied != 0 {
			t.Fatalf("the next run = %+v, %v", report, err)
		}
		requireContractHotCloseFillExact(t, ctx, "contract_open_set", "contract_close_unstamped")
	})
}

// Without the operator's step, or with a trigger disabled on a single
// partition, the copy would go stale unseen: both commands refuse, and nothing
// is written.
func TestContractHotCloseFillRefusesWithoutTheCapture(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_PartitionContracts(ctx)
		testInsertContractRows(t, ctx, testContractIdAt(NowUtc()), false)
		requireRefused := func(stage string, want string) {
			t.Helper()
			for name, run := range map[string]func(context.Context, bool, *ContractHotCloseFillSettings, func(string, ...any)) (*ContractHotCloseFillReport, error){
				"the fill": FillContractOpenSet, "the completion": CompleteContractCloseSet,
			} {
				if _, err := run(ctx, false, contractHotCloseFillTestSettings(), testContractPartitionLogf(t)); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("%s, %s ended with %v, want %q", stage, name, err, want)
				}
			}
			if rows := testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM contract_open_set`); rows != 0 {
				t.Fatalf("%s: %d row(s) were copied", stage, rows)
			}
		}
		requireRefused("before the operator's step", "the capture has not started")
		contractHotCloseFillTestExec(t, ctx, ContractHotCloseOperatorSql)
		leaf := contractPartitionFamily.LeafName(ContractPartitionTables[0], contractPartitionFamily.RangeAt(NowUtc()))
		contractHotCloseFillTestExec(t, ctx, fmt.Sprintf(`ALTER TABLE %s DISABLE TRIGGER %s`, leaf, ContractHotCloseUpdateTriggerName))
		requireRefused("with a trigger disabled on today's partition", "not all enabled on "+leaf)
		contractHotCloseFillTestExec(t, ctx, fmt.Sprintf(`ALTER TABLE %s ENABLE TRIGGER %s`, leaf, ContractHotCloseUpdateTriggerName))
		if report, err := FillContractOpenSet(ctx, false, contractHotCloseFillTestSettings(), testContractPartitionLogf(t)); err != nil || report.Sides[0].Copied != 1 {
			t.Fatalf("the fill with every trigger = %+v, %v", report, err)
		}
		requireContractHotCloseFillExact(t, ctx, "contract_open_set", "contract_close_unstamped")

		// a capture that started again since the run began is not completed
		contractHotCloseFillTestExec(t, ctx, `UPDATE contract_hot_close_state SET open_set_complete_time = NULL`)
		settings := contractHotCloseFillTestSettings()
		settings.beforeVerifyForTest = func(int) {
			contractHotCloseFillTestExec(t, ctx, `UPDATE contract_hot_close_state SET capture_time = capture_time + interval '1 second'`)
		}
		if _, err := FillContractOpenSet(ctx, false, settings, testContractPartitionLogf(t)); err == nil || !strings.Contains(err.Error(), "the state row changed") {
			t.Fatalf("a run over a restarted capture ended with %v", err)
		}
		if complete := contractHotCloseFillTestCompleteTime(t, ctx, "open_set_complete_time"); complete != nil {
			t.Fatal("a run over a restarted capture wrote the state row")
		}
	})
}

// The close set completes once few closes from before the triggers are missing.
// Over the limit the run names the oldest and writes nothing; within it, it
// copies them, repairs what differs before close_set_from, and writes the state
// row. A close after the triggers is the capture's, and is not copied.
func TestContractCloseSetCompletes(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		contracts := contractHotCloseFillTestDatabase(t, ctx, 5)
		contractHotCloseFillTestExec(t, ctx, `UPDATE transfer_contract SET outcome = 'canceled', close_time = $2 WHERE contract_id = $1`, contracts.open[0], NowUtc())
		captured := testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM contract_close_set`)
		if captured != 1 {
			t.Fatalf("the capture holds %d closes, want the one after it", captured)
		}

		settings := contractHotCloseFillTestSettings()
		settings.MaxCopy = 3
		_, err := CompleteContractCloseSet(ctx, false, settings, testContractPartitionLogf(t))
		var incomplete *ContractCloseSetIncompleteError
		oldest := contracts.closed[4]
		if !errors.As(err, &incomplete) || incomplete.Missing <= 3 || !incomplete.Oldest.Equal(ContractIdTime(oldest)) {
			t.Fatalf("the run over the limit ended with %v, want the oldest at %s", err, ContractIdTime(oldest))
		}
		dry, err := CompleteContractCloseSet(ctx, true, contractHotCloseFillTestSettings(), testContractPartitionLogf(t))
		if err != nil || dry.Sides[0].Last.Missing != 5 || dry.Sides[0].Last.SideRows != 1 {
			t.Fatalf("the dry run = %+v, %v", dry.Sides[0], err)
		}
		if rows := testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM contract_close_set`); rows != captured {
			t.Fatalf("a refused and a dry run left %d rows, want %d", rows, captured)
		}
		if complete := contractHotCloseFillTestCompleteTime(t, ctx, "close_set_complete_time"); complete != nil {
			t.Fatal("a refused or a dry run wrote the state row")
		}

		settings = contractHotCloseFillTestSettings()
		settings.MaxCopy = 5
		settings.afterCopyForTest = func() {
			// a row of a contract that has another close time, and one with
			// another outcome
			contractHotCloseFillTestExec(t, ctx, `INSERT INTO contract_close_set (`+contractCloseSetColumns+`) SELECT close_time - interval '1 minute', contract_id, destination_id, outcome FROM transfer_contract WHERE contract_id = $1`, contracts.closed[0])
			if changed := contractHotCloseFillTestExec(t, ctx, `UPDATE contract_close_set SET outcome = NULL WHERE contract_id = $1`, contracts.closed[3]); changed != 1 {
				t.Fatalf("changed %d row(s)", changed)
			}
		}
		report, err := CompleteContractCloseSet(ctx, false, settings, testContractPartitionLogf(t))
		if err != nil {
			t.Fatal(err)
		}
		side := report.Sides[0]
		if side.Copied != 5 || side.Repaired.Stale != 1 || side.Repaired.Different != 1 || side.Repaired.Missing != 0 || report.Rounds != 2 {
			t.Fatalf("copied %d, repaired %+v in %d rounds", side.Copied, side.Repaired, report.Rounds)
		}
		if complete := contractHotCloseFillTestCompleteTime(t, ctx, "close_set_complete_time"); complete == nil || report.CompleteTime == nil || !complete.Equal(*report.CompleteTime) {
			t.Fatalf("the state row says %v, the report %v", complete, report.CompleteTime)
		}
		if complete := contractHotCloseFillTestCompleteTime(t, ctx, "open_set_complete_time"); complete != nil {
			t.Fatal("the completion of the close set completed the open set")
		}
		requireContractHotCloseFillExact(t, ctx, "contract_close_set")
		repeat, err := CompleteContractCloseSet(ctx, false, contractHotCloseFillTestSettings(), testContractPartitionLogf(t))
		if err != nil || !repeat.AlreadyComplete {
			t.Fatalf("the repeat = %+v, %v", repeat, err)
		}
	})
}

// Settings a run cannot use are refused before it reads anything.
func TestContractHotCloseFillSettingsValidate(t *testing.T) {
	if err := DefaultContractHotCloseFillSettings().validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*ContractHotCloseFillSettings){
		"CopyBatch":          func(settings *ContractHotCloseFillSettings) { settings.CopyBatch = 0 },
		"VerifyBatch":        func(settings *ContractHotCloseFillSettings) { settings.VerifyBatch = 0 },
		"MaxRowsPerSecond":   func(settings *ContractHotCloseFillSettings) { settings.MaxRowsPerSecond = -1 },
		"Attempts":           func(settings *ContractHotCloseFillSettings) { settings.Attempts = 0 },
		"MaxRounds":          func(settings *ContractHotCloseFillSettings) { settings.MaxRounds = 0 },
		"MaxCopy":            func(settings *ContractHotCloseFillSettings) { settings.MaxCopy = -1 },
		"StatementTimeout":   func(settings *ContractHotCloseFillSettings) { settings.StatementTimeout = 0 },
		"LockTimeout":        func(settings *ContractHotCloseFillSettings) { settings.LockTimeout = 0 },
		"SettlePollInterval": func(settings *ContractHotCloseFillSettings) { settings.SettlePollInterval = 0 },
	} {
		settings := DefaultContractHotCloseFillSettings()
		change(settings)
		if reflect.DeepEqual(settings, DefaultContractHotCloseFillSettings()) {
			t.Fatalf("%s did not change", name)
		}
		if err := settings.validate(); err == nil {
			t.Errorf("an unusable %s was accepted", name)
		}
	}
	// a lock cycle with an application transaction ends the copy, never it
	if lockTimeout := DefaultContractHotCloseFillSettings().LockTimeout; time.Second <= lockTimeout {
		t.Fatalf("the lock timeout %s reaches deadlock_timeout", lockTimeout)
	}
}
