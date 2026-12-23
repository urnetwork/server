// What the concurrent drop of a day keeps from the drop before it (2026-12-14):
// no parent is ever locked ACCESS EXCLUSIVE, a failed try backs off on a fixed
// schedule carried by the task's cursor, no row is lost to a write that lands
// between the run's read and a leaf's detach, and a day that holds rows the
// reaper keeps is never detached at all.
package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// The drop's statements lock no parent ACCESS EXCLUSIVE: a leaf is detached
// CONCURRENTLY, or FINALIZE completes one an earlier try left pending, and the
// detached table's own drop waits at most LockTimeout for its lock with
// DropTimeout of work, under PgLockTimeout. A failed drop waits 30 minutes,
// then 1, 2 and 4 hours, then every 6 hours: at most 4 tries a day past the
// first hours, against 96 at the task's 15 minutes.
func TestContractDayDropStatementsAndBackoff(t *testing.T) {
	settings := DefaultContractDayRetirementSettings()
	connect.AssertEqual(t, contractDetachLeafSql("transfer_contract", "transfer_contract_p20261126", false), `ALTER TABLE public."transfer_contract" DETACH PARTITION public."transfer_contract_p20261126" CONCURRENTLY`)
	connect.AssertEqual(t, contractDetachLeafSql("transfer_contract", "transfer_contract_p20261126", true), `ALTER TABLE public."transfer_contract" DETACH PARTITION public."transfer_contract_p20261126" FINALIZE`)
	if PgLockTimeout <= settings.LockTimeout+settings.DropTimeout {
		t.Errorf("the detached table's drop waits %s and works %s, past the application's lock bound %s", settings.LockTimeout, settings.DropTimeout, PgLockTimeout)
	}
	// the detach outwaits the parents' longest readers (45 s on Main)
	if settings.DetachLockTimeout < time.Minute || settings.DetachTimeout < settings.DetachLockTimeout {
		t.Errorf("the detach waits at most %s for each holder, %s in all", settings.DetachLockTimeout, settings.DetachTimeout)
	}
	waits := []time.Duration{}
	for failures := 1; failures <= 7; failures += 1 {
		waits = append(waits, contractDayDropBackoff(failures, settings))
	}
	connect.AssertEqual(t, waits, []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 6 * time.Hour, 6 * time.Hour, 6 * time.Hour})
	connect.AssertEqual(t, contractDayDropBackoff(1000, settings), 6*time.Hour)
	// the legacy partition's bound and a day's, as the cutover attaches them
	day := contractPartitionFamily.RangeAt(time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC))
	connect.AssertEqual(t, contractDayBoundSql(day), "FOR VALUES FROM ("+contractIdLiteral(ContractIdFloor(day.Lower))+") TO ("+contractIdLiteral(ContractIdFloor(day.Upper))+")")
	connect.AssertEqual(t, contractDayBoundSql(PartitionRange{Legacy: true, Upper: day.Lower}), "FOR VALUES FROM (MINVALUE) TO ("+contractIdLiteral(ContractIdFloor(day.Lower))+")")

	// the cursor carries the back-off from run to run; a build from before
	// reads it as absent
	cursor := ContractRetentionCursor{AnalyzedDay: "2026-12-14", DropRetries: map[string]ContractDayDropRetry{
		"transfer_contract_p20261126": {Failures: 2, NotBefore: time.Date(2026, 12, 15, 7, 0, 0, 0, time.UTC), Reason: "detach: lock timeout"},
	}}
	encoded, err := json.Marshal(cursor)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ContractRetentionCursor
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, decoded, cursor)
	encoded, err = json.Marshal(ContractRetentionCursor{AnalyzedDay: "2026-12-14"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "drop_retries") {
		t.Errorf("a cursor without failed drops carries them: %s", encoded)
	}
}

// A row that lands in a leaf after the run read the day empty and before its
// detach is kept and stays readable: the detached table is read again under
// its own lock, and once it holds a row it is attached to its parent again
// with the day's bound instead of dropped. The next run finds the day holding
// rows; the reaper keeps them, and past MaxCompactRows the day is reported and
// left whole, no leaf detached, whatever its back-off. The drop before read
// the leaves under the parents' locks, and refused the day the same way.
func TestContractDayDropKeepsARowThatLandsBeforeItsDetach(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		day := testContractDays(t, ctx)
		r := day(1)
		horizonCtx, now := testContractDayExpiry(t, ctx, r)
		anchor := contractPartitionFamily.LeafName("transfer_contract", r)
		first := contractPartitionFamily.LeafName("contract_extender", r)
		landed := testContractIdAt(r.Lower.Add(time.Hour))

		detaches := []string{}
		contractDayDetachObserved = func(table string, leaf string, statement string) {
			detaches = append(detaches, statement)
			if leaf == first && len(detaches) == 1 {
				testInsertContractRows(t, ctx, landed, true)
			}
		}
		defer func() {
			contractDayDetachObserved = nil
		}()
		rows := func() []string {
			return testContractRows(t, ctx, landed)
		}

		report, cursor := maintainContractPartitions(horizonCtx, now, ContractRetentionCursor{}, time.Minute, testContractDaySettings())
		if !strings.Contains(report.Blocked[anchor], "a row landed in the day before its drop") {
			t.Fatalf("the landed row was not reported: %+v", report.Blocked)
		}
		connect.AssertEqual(t, len(detaches), 1)
		connect.AssertEqual(t, testContractDayExists(t, ctx, r), []bool{true, true, true, true, true, true})
		for _, leaf := range contractPartitionFamily.LeafNames(r) {
			connect.AssertEqual(t, slices.Contains(report.Dropped, leaf), false)
			connect.AssertEqual(t, testContractPartitionScalar[bool](t, ctx, `SELECT relispartition FROM pg_class WHERE oid = to_regclass('public.' || $1)`, leaf), true)
			connect.AssertEqual(t, testContractPartitionScalar[bool](t, ctx, `SELECT coalesce((SELECT inhdetachpending FROM pg_inherits WHERE inhrelid = to_regclass('public.' || $1)), false)`, leaf), false)
		}
		// every row of the contract reads through the parents
		for i, row := range rows() {
			if row == "" {
				t.Errorf("the landed contract's %s row does not read through its parent", ContractPartitionTables[i])
			}
		}
		connect.AssertEqual(t, len(cursor.DropRetries), 0)

		// the reaper keeps the contract: past MaxCompactRows the day is left
		// whole, and no leaf is detached
		detaches = nil
		settings := testContractDaySettings()
		settings.MaxCompactRows = 0
		report, cursor = maintainContractPartitions(horizonCtx, now.Add(time.Hour), cursor, time.Minute, settings)
		for _, leaf := range contractPartitionFamily.LeafNames(r) {
			if !strings.Contains(report.Blocked[leaf], "more than 0 live rows") {
				t.Errorf("%s was not kept whole: %q", leaf, report.Blocked[leaf])
			}
		}
		connect.AssertEqual(t, len(detaches), 0)
		connect.AssertEqual(t, len(cursor.DropRetries), 0)
		connect.AssertEqual(t, testContractDayExists(t, ctx, r), []bool{true, true, true, true, true, true})
		for i, row := range rows() {
			if row == "" {
				t.Errorf("the kept contract's %s row is gone", ContractPartitionTables[i])
			}
		}
	})
}
