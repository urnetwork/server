// The close set's daily leaves and a contract day's storage settings against
// PostgreSQL (contract_hot_close_partition.go): a close lands in its day, a
// create waits for no close and holds none up, a day drops only when it has
// expired and holds no row, and never under a transaction that holds its locks;
// a contract day's leaf takes its fillfactor only once no index reads a column
// a close writes; and the close evidence precondition answers alike from the
// open set.
package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// The indexes the side tables replace (docs/HOT-CONTRACT-CLOSE.md), as
// model/contract_hot_close_db_test.go lists them.
var contractHotCloseTestReplacedIndexes = []string{
	"transfer_contract_audit_closed_null_day",
	"transfer_contract_closed_usage",
	"transfer_contract_destination_id_close_time",
	"transfer_contract_dispute_partial_create_time",
	"transfer_contract_open_partial_create_time",
	"transfer_contract_outcome_null",
	"transfer_contract_unresolved_destination_pair_create_time",
	"transfer_contract_unresolved_payer_transfer_byte_count",
	"transfer_contract_unresolved_source_pair_create_time",
	"transfer_contract_usage_missing_time",
}

func contractCloseSetTestLeaf(at time.Time) string {
	return contractCloseSetPartitionFamily.LeafName(contractCloseSetTable, contractCloseSetPartitionFamily.RangeAt(at))
}

func contractCloseSetTestLeafOf(t testing.TB, ctx context.Context, contractId Id) string {
	t.Helper()
	return testContractPartitionScalar[string](t, ctx, `SELECT coalesce((SELECT tableoid::regclass::text FROM contract_close_set WHERE contract_id = $1), '')`, contractId)
}

func contractCloseSetTestExists(t testing.TB, ctx context.Context, leaf string) bool {
	t.Helper()
	return testContractPartitionScalar[bool](t, ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+leaf)
}

// Pure: daily by close time, three days ahead, a DEFAULT partition, kept as
// long as the contract days, registered, and its lock waits the contract
// steps', since every close waits behind them.
func TestContractCloseSetFamilyDeclaration(t *testing.T) {
	family := contractCloseSetPartitionFamily
	if family.Name != "contract_close_set" || !slices.Equal(family.Tables, []string{"contract_close_set"}) || family.KeyColumn != "close_time" ||
		family.KeyKind != PartitionKeyTimestamp || family.Granularity != PartitionGranularityDaily || family.AheadRanges != 3 {
		t.Fatalf("unexpected family: %+v", family)
	}
	if family.Retention != ContractRetention || !family.DefaultPartition || !family.ReindexExempt || family.KeepLegacyPartition {
		t.Fatalf("unexpected family rules: %+v", family)
	}
	if family.DropFence == nil || family.DropPrecondition == nil || family.RangeExpired == nil {
		t.Fatal("a day would drop unfenced, unchecked or at a time of its own")
	}
	if !slices.Contains(PartitionFamilies(), family) {
		t.Fatal("the family is not registered, so nothing makes its days")
	}
	if settings := family.settings(); settings.DropLockTimeout != contractStepLockTimeout || settings.CreateLockTimeout != contractStepLockTimeout {
		t.Fatalf("the family's lock waits are %s and %s, want the contract steps' %s", settings.DropLockTimeout, settings.CreateLockTimeout, contractStepLockTimeout)
	}
	if name := contractCloseSetTestLeaf(time.Date(2026, 12, 21, 5, 0, 0, 0, time.UTC)); name != "contract_close_set_p20261221" {
		t.Fatal(name)
	}
	ctx := context.Background()
	for _, r := range []PartitionRange{{Default: true}, {Legacy: true}} {
		if blocker := family.DropPrecondition(ctx, nil, r); blocker == "" {
			t.Fatalf("the precondition lets %+v drop", r)
		}
	}
}

// Pure: only transfer_contract's leaf takes the fillfactor, only once a close
// can be HOT, and a template's own stays.
func TestContractDayLeafReloptions(t *testing.T) {
	template := []string{"autovacuum_vacuum_scale_factor=0", "autovacuum_vacuum_threshold=5000000"}
	fillfactor := fmt.Sprintf("fillfactor=%d", contractHotCloseLeafFillfactor)
	for _, test := range []struct {
		name     string
		table    string
		template []string
		canBeHot bool
		want     []string
	}{
		{name: "before the drop", table: "transfer_contract", template: template, want: template},
		{name: "before the drop, no settings", table: "transfer_contract"},
		{name: "after it", table: "transfer_contract", template: template, canBeHot: true, want: append(slices.Clone(template), fillfactor)},
		{name: "after it, no settings", table: "transfer_contract", canBeHot: true, want: []string{fillfactor}},
		{name: "a template's own", table: "transfer_contract", template: []string{"fillfactor=45"}, canBeHot: true, want: []string{"fillfactor=45"}},
		{name: "another table's", table: "transfer_escrow", template: template, canBeHot: true, want: template},
	} {
		if got := contractDayLeafReloptions(test.table, test.template, test.canBeHot); !slices.Equal(got, test.want) {
			t.Errorf("%s: %v, want %v", test.name, got, test.want)
		}
	}
	if len(template) != 2 {
		t.Fatal("the template was changed")
	}
}

// The runway makes today and three days; a close lands in today's leaf, and one
// from a day without a leaf, which an origin unlink captures, in DEFAULT. A day
// that has not expired stays, an expired one stays while it holds the close of
// a contract the reaper kept, and drops once that contract is deleted.
func TestContractCloseSetDaysFollowTheirContracts(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		family := contractCloseSetPartitionFamily
		now := NowUtc()
		report := family.EnsureRunway(ctx, now)
		if !report.Partitioned || len(report.Errors) != 0 || !report.CurrentCovered || report.FutureRanges != 3 ||
			!slices.Equal(report.Created, testRegistryDayNames(family, contractCloseSetTable, now, 3)) {
			t.Fatalf("the runway = %+v", report)
		}
		if again := family.EnsureRunway(ctx, now); len(again.Created) != 0 || len(again.Errors) != 0 {
			t.Fatalf("a repeat = %+v", again)
		}
		// as the days stand a year on: one kept, one empty, one just expired
		// and one an hour short of it
		horizon := 16 * 24 * time.Hour
		ctx = WithContractHorizon(ctx, horizon)
		retireAt := PartitionGranularityDaily.RangeStart(now).Add(horizon + DefaultContractDayRetirementSettings().RetireDelay)
		keptDay, emptyDay := now.AddDate(0, 0, -3), now.AddDate(0, 0, -2)
		expiredDay, youngDay := now.AddDate(0, 0, -1), now
		for _, day := range []time.Time{keptDay, emptyDay, expiredDay} {
			if created, err := family.EnsureRangeFor(ctx, day); err != nil || len(created) != 1 {
				t.Fatalf("created %v: %v", created, err)
			}
		}

		// a close from before the triggers, of a day without a leaf, as the
		// completion copies it
		closeAt := func(contractId Id, at time.Time) {
			testInsertContractRows(t, ctx, contractId, false)
			contractHotCloseFillTestExec(t, ctx, `UPDATE transfer_contract SET outcome = 'canceled', close_time = $2 WHERE contract_id = $1`, contractId, at)
		}
		unleafed := testContractIdAt(now.AddDate(0, 0, -30))
		closeAt(unleafed, now.AddDate(0, 0, -30))
		contractHotCloseFillTestExec(t, ctx, ContractHotCloseOperatorSql)
		contractHotCloseFillTestExec(t, ctx, `INSERT INTO contract_close_set (`+contractCloseSetColumns+`) SELECT `+contractCloseSetColumns+` FROM transfer_contract WHERE contract_id = $1`, unleafed)
		current := testContractIdAt(now)
		testInsertContractRows(t, ctx, current, true)
		kept := testContractIdAt(keptDay)
		closeAt(kept, keptDay)
		for contractId, want := range map[Id]string{
			unleafed: PartitionDefaultLeafName(contractCloseSetTable),
			current:  contractCloseSetTestLeaf(now),
			kept:     contractCloseSetTestLeaf(keptDay),
		} {
			if leaf := contractCloseSetTestLeafOf(t, ctx, contractId); leaf != want {
				t.Fatalf("a close is in %q, want %s", leaf, want)
			}
		}

		retired, _ := family.Retire(ctx, retireAt, PartitionFamilyState{}, time.Now().Add(time.Minute))
		if !slices.Equal(retired.Dropped, []string{contractCloseSetTestLeaf(emptyDay), contractCloseSetTestLeaf(expiredDay)}) {
			t.Fatalf("dropped %v, blocked %v", retired.Dropped, retired.Blocked)
		}
		if reason := retired.Blocked[contractCloseSetTestLeaf(keptDay)]; !strings.Contains(reason, "the reaper has not deleted") {
			t.Fatalf("the kept day's reason = %q of %v", reason, retired.Blocked)
		}
		for leaf, want := range map[string]bool{
			contractCloseSetTestLeaf(keptDay): true, contractCloseSetTestLeaf(emptyDay): false, contractCloseSetTestLeaf(expiredDay): false,
			contractCloseSetTestLeaf(youngDay): true, PartitionDefaultLeafName(contractCloseSetTable): true,
		} {
			if exists := contractCloseSetTestExists(t, ctx, leaf); exists != want {
				t.Fatalf("%s exists: %t, want %t", leaf, exists, want)
			}
		}

		// the reaper deletes the kept contract and the capture its row
		contractHotCloseFillTestExec(t, ctx, `DELETE FROM transfer_contract WHERE contract_id = $1`, kept)
		retired, _ = family.Retire(ctx, retireAt, PartitionFamilyState{}, time.Now().Add(time.Minute))
		if !slices.Equal(retired.Dropped, []string{contractCloseSetTestLeaf(keptDay)}) || len(retired.Blocked) != 0 {
			t.Fatalf("dropped %v, blocked %v", retired.Dropped, retired.Blocked)
		}
		for _, contractId := range []Id{unleafed, current} {
			if contractCloseSetTestLeafOf(t, ctx, contractId) == "" {
				t.Fatal("a drop took another day's close")
			}
		}
	})
}

// A close under way holds only its own day: a create of a later day does not
// wait for it, and it does not wait for the create. A drop does wait, no longer
// than its bound, and leaves the day in place.
func TestContractCloseSetLocksOfACreateAndADrop(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		family := contractCloseSetPartitionFamily
		now := NowUtc()
		if report := family.EnsureRunway(ctx, now); len(report.Errors) != 0 {
			t.Fatalf("the runway = %+v", report)
		}
		oldDay := family.RangeAt(now.AddDate(0, 0, -120))
		if _, err := family.EnsureRangeFor(ctx, oldDay.Lower); err != nil {
			t.Fatal(err)
		}
		contractHotCloseFillTestExec(t, ctx, ContractHotCloseOperatorSql)
		contractId, laterContractId := testContractIdAt(now), testContractIdAt(now)
		testInsertContractRows(t, ctx, contractId, false)
		testInsertContractRows(t, ctx, laterContractId, false)
		var dropErr error
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`))
			RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET outcome = 'canceled', close_time = $2 WHERE contract_id = $1`, contractId, now))
			later := family.RangeAt(now.AddDate(0, 0, 5))
			if err := family.CreateRange(ctx, contractCloseSetTable, later); err != nil {
				t.Fatalf("a create waits for a close under way: %v", err)
			}
			_, dropErr = family.DropRange(ctx, oldDay)
			// the transaction goes on closing after both
			RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET outcome = 'canceled', close_time = $2 WHERE contract_id = $1`, laterContractId, now))
		}, TxReadCommitted, OptNoRetry())
		if dropErr == nil || !contractPartitionLockBusy(dropErr) {
			t.Fatalf("a drop under a close ended with %v, want a lock timeout", dropErr)
		}
		leaf := family.LeafName(contractCloseSetTable, oldDay)
		if !contractCloseSetTestExists(t, ctx, leaf) {
			t.Fatal("the drop that gave up took its day")
		}
		if dropped, err := family.DropRange(ctx, oldDay); err != nil || !slices.Equal(dropped, []string{leaf}) {
			t.Fatalf("the next drop took %v: %v", dropped, err)
		}
		for _, closed := range []Id{contractId, laterContractId} {
			if got := contractCloseSetTestLeafOf(t, ctx, closed); got != contractCloseSetTestLeaf(now) {
				t.Fatalf("a close is in %q", got)
			}
		}
	})
}

// A new contract day keeps the newest one's settings while any index of
// transfer_contract reads a column a close writes, and takes the fillfactor
// after the last is dropped; so no index the plan keeps stands in a close's way.
func TestContractDayLeafTakesItsFillfactorOnceACloseCanBeHot(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_PartitionContracts(ctx)
		reloptions := func(day time.Time) []string {
			leaf := contractPartitionFamily.LeafName("transfer_contract", contractPartitionFamily.RangeAt(day))
			return testContractPartitionScalar[[]string](t, ctx, `SELECT coalesce(reloptions, ARRAY[]::text[]) FROM pg_class WHERE oid = to_regclass($1)`, "public."+leaf)
		}
		create := func(day time.Time) []string {
			t.Helper()
			if created, err := contractPartitionFamily.EnsureRangeFor(ctx, day); err != nil || len(created) != len(ContractPartitionTables) {
				t.Fatalf("created %v: %v", created, err)
			}
			return reloptions(day)
		}
		canBeHot := func() (hot bool) {
			MaintenanceDb(ctx, func(conn PgConn) {
				hot = contractCloseCanBeHotIn(ctx, conn)
			})
			return
		}
		now := NowUtc()
		newest := now.AddDate(0, 0, ContractPartitionAheadDays)
		if _, err := contractPartitionFamily.EnsureRangeFor(ctx, newest); err != nil {
			t.Fatal(err)
		}
		before := reloptions(newest)
		fillfactor := fmt.Sprintf("fillfactor=%d", contractHotCloseLeafFillfactor)
		if slices.Contains(before, fillfactor) {
			t.Fatalf("a day already has the settings %v", before)
		}
		// neither the operator's step nor a complete open set changes a leaf
		contractHotCloseFillTestExec(t, ctx, ContractHotCloseOperatorSql)
		contractHotCloseFillTestExec(t, ctx, `UPDATE contract_hot_close_state SET open_set_complete_time = capture_time`)
		if got := create(newest.AddDate(0, 0, 1)); !slices.Equal(got, before) {
			t.Fatalf("a day before the drop has the settings %v, want %v", got, before)
		}
		for i, index := range contractHotCloseTestReplacedIndexes {
			if canBeHot() {
				t.Fatalf("a close can be HOT with %v left", contractHotCloseTestReplacedIndexes[i:])
			}
			contractHotCloseFillTestExec(t, ctx, `DROP INDEX `+index)
		}
		contractHotCloseFillTestExec(t, ctx, `DROP INDEX IF EXISTS transfer_contract_open_source_id`)
		if !canBeHot() {
			t.Fatal("another index of transfer_contract reads a column a close writes")
		}
		if got, want := create(newest.AddDate(0, 0, 2)), append(slices.Clone(before), fillfactor); !slices.Equal(got, want) {
			t.Fatalf("a day after the drop has the settings %v, want %v", got, want)
		}
		// the next day copies them, once
		if got, want := create(newest.AddDate(0, 0, 3)), append(slices.Clone(before), fillfactor); !slices.Equal(got, want) {
			t.Fatalf("the day after it has the settings %v, want %v", got, want)
		}
	})
}

// A week of close evidence stays while it holds a report of an unresolved
// contract, whichever table names the unresolved contracts, and the state row
// alone moves the precondition from transfer_contract to the open set.
func TestCloseEvidenceWeekBlockerReadsTheOpenSet(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := NowUtc()
		expired := PartitionRange{Lower: now.Add(-102 * 24 * time.Hour), Upper: now.Add(-95 * 24 * time.Hour)}
		leaf := closeEvidencePartitionFamily.LeafName(closeEvidenceTable, expired)
		unresolved := testContractIdAt(expired.Lower)
		report := testCloseEvidenceReportAt(expired.Lower.Add(time.Hour), unresolved, expired.Lower.Add(2*time.Hour))
		testCloseEvidenceNoError(t, testCloseEvidenceExec(
			ctx,
			fmt.Sprintf(`CREATE TABLE public.%s (LIKE public.contract_close_report_evidence INCLUDING DEFAULTS INCLUDING INDEXES)`, quoteIdentifier(leaf)),
			closeEvidenceLateIndexSql(leaf, expired),
			fmt.Sprintf(`
				INSERT INTO public.%s (client_id, report_id, contract_id, party, acked_byte_count, unacked_byte_count, checkpoint, accepted_at)
				VALUES ('%s', '%s', '%s', 'source', 1, 0, false, '%s')
			`, quoteIdentifier(leaf), report.clientId, report.reportId, report.contractId, report.acceptedAt.Format(partitionTimestampMicrosecondLayout)),
		))
		requireBlocker := func(stage string, want string) {
			t.Helper()
			MaintenanceDb(ctx, func(conn PgConn) {
				if blocker := closeEvidenceWeekBlocker(ctx, conn, expired); blocker != want {
					t.Fatalf("%s: the precondition answers %q, want %q", stage, blocker, want)
				}
			})
		}
		requireBlocker("no contract", "")
		contractHotCloseFillTestExec(t, ctx, ContractHotCloseOperatorSql)
		testInsertContractRows(t, ctx, unresolved, false)
		requireBlocker("an unresolved contract, before the open set is complete", closeEvidenceBlockerUnresolved)
		state := func(completeTime string) {
			contractHotCloseFillTestExec(t, ctx, `UPDATE contract_hot_close_state SET open_set_complete_time = `+completeTime)
		}
		state(`capture_time`)
		requireBlocker("an unresolved contract, from the open set", closeEvidenceBlockerUnresolved)

		// without its side row only the table names it
		contractHotCloseFillTestExec(t, ctx, `DELETE FROM contract_open_set WHERE contract_id = $1`, unresolved)
		requireBlocker("the open set is read", "")
		state(`NULL`)
		requireBlocker("transfer_contract is read", closeEvidenceBlockerUnresolved)
		state(`now() AT TIME ZONE 'UTC' + interval '1 hour'`)
		requireBlocker("transfer_contract is read until the complete time", closeEvidenceBlockerUnresolved)
		state(`capture_time`)
		contractHotCloseFillTestExec(t, ctx, `INSERT INTO contract_open_set (`+contractOpenSetColumns+`) SELECT `+contractOpenSetColumns+` FROM transfer_contract WHERE contract_id = $1`, unresolved)
		requireBlocker("the side row is back", closeEvidenceBlockerUnresolved)
		contractHotCloseFillTestExec(t, ctx, `UPDATE transfer_contract SET outcome = 'canceled', close_time = $2 WHERE contract_id = $1`, unresolved, now)
		requireBlocker("the contract is resolved", "")
	})
}

// Waits until every transaction of the server that began before now has ended,
// so the versions an update replaced are ones the next update can prune.
func contractHotCloseTestAwaitPrunable(t testing.TB, ctx context.Context) {
	t.Helper()
	transaction := testContractPartitionScalar[string](t, ctx, `SELECT pg_current_xact_id()::text`)
	for deadline := time.Now().Add(3 * time.Minute); !testContractPartitionScalar[bool](t, ctx, `SELECT $1::text::xid8 < pg_snapshot_xmin(pg_current_snapshot())`, transaction); {
		if deadline.Before(time.Now()) {
			t.Fatal("an older transaction stayed open")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Why the leaf's fillfactor is what it is: contracts with the row widths of
// Main's, open about 182 bytes and closed about 422, inserted in creation order
// and closed in any order, all close on their own page, and so HOT once no index
// reads what a close writes. On a leaf without a fillfactor most of them move.
// Each round closes one contract of every page, once the versions the round
// before replaced can be pruned.
func TestContractDayLeafFillfactorKeepsClosesOnTheirPage(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Testing_PartitionContracts(ctx)
		for _, index := range contractHotCloseTestReplacedIndexes {
			contractHotCloseFillTestExec(t, ctx, `DROP INDEX `+index)
		}
		contractHotCloseFillTestExec(t, ctx, `DROP INDEX IF EXISTS transfer_contract_open_source_id`)
		contractHotCloseFillTestExec(t, ctx, ContractHotCloseOperatorSql)

		const contracts = 4000
		// closes that left their page, and the average widths before and after
		run := func(day time.Time, prepare func(leaf string)) (moved int64, openWidth float64, closedWidth float64) {
			t.Helper()
			if created, err := contractPartitionFamily.EnsureRangeFor(ctx, day); err != nil || len(created) == 0 {
				t.Fatalf("created %v: %v", created, err)
			}
			leaf := contractPartitionFamily.LeafName("transfer_contract", contractPartitionFamily.RangeAt(day))
			prepare(leaf)
			start := contractPartitionFamily.RangeAt(day).Lower
			contractHotCloseFillTestExec(t, ctx, `
				INSERT INTO transfer_contract (
					contract_id, source_network_id, source_id, destination_network_id, destination_id, payer_network_id,
					transfer_byte_count, create_time, expiration_time, usage_origin_is_source, companion_contract_id
				)
				SELECT
					(lpad(to_hex(floor(extract(epoch FROM $1::timestamp + n * interval '1 second') * 1000)::bigint), 12, '0') || substr(md5(n::text), 1, 20))::uuid,
					gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), gen_random_uuid(),
					134217728, $1::timestamp + n * interval '1 second', $1::timestamp + n * interval '1 second' + interval '1 hour', true,
					CASE WHEN n % 8 < 3 THEN gen_random_uuid() END
				FROM generate_series(1, $2::int) AS n
			`, start, contracts)
			width := fmt.Sprintf(`SELECT avg(pg_column_size(contract))::float8 FROM %s AS contract`, leaf)
			openWidth = testContractPartitionScalar[float64](t, ctx, width)
			pages := leaf + "_test_pages"
			contractHotCloseFillTestExec(t, ctx, fmt.Sprintf(`
				CREATE TABLE %s AS
				SELECT contract_id, page, row_number() OVER (PARTITION BY page ORDER BY md5(contract_id::text)) AS round
				FROM (SELECT contract_id, (ctid::text::point)[0] AS page FROM %s) AS contract
			`, pages, leaf))
			closed := int64(0)
			for round := range testContractPartitionScalar[int64](t, ctx, `SELECT max(round) FROM `+pages) {
				contractHotCloseTestAwaitPrunable(t, ctx)
				closed += contractHotCloseFillTestExec(t, ctx, `
					UPDATE transfer_contract SET outcome = 'settled', close_time = create_time + interval '1 hour', dispute = false,
						provider_usage = jsonb_build_object('version', 1, 'byte_count', 1048576, 'providers', jsonb_build_array(jsonb_build_object(
							'client_id', gen_random_uuid(), 'network_id', gen_random_uuid(), 'byte_count', 1048576)))
					WHERE contract_id IN (SELECT contract_id FROM `+pages+` WHERE round = $1)
				`, round+1)
			}
			if closed != contracts {
				t.Fatalf("closed %d contracts", closed)
			}
			closedWidth = testContractPartitionScalar[float64](t, ctx, width)
			moved = testContractPartitionScalar[int64](t, ctx, fmt.Sprintf(`
				SELECT count(*) FROM %s AS contract JOIN %s AS before ON before.contract_id = contract.contract_id
				WHERE (contract.ctid::text::point)[0] <> before.page
			`, leaf, pages))
			return
		}
		day := NowUtc().AddDate(0, 0, ContractPartitionAheadDays+1)
		moved, openWidth, closedWidth := run(day, func(string) {})
		if openWidth < 160 || 205 < openWidth || closedWidth < 370 || 470 < closedWidth {
			t.Fatalf("an open row has %.0f bytes and a closed one %.0f, want about 182 and 422, as Main's", openWidth, closedWidth)
		}
		t.Logf("fillfactor %d: %d of %d closes moved, rows of %.0f and %.0f bytes", contractHotCloseLeafFillfactor, moved, contracts, openWidth, closedWidth)
		if contracts/100 < moved {
			t.Errorf("at fillfactor %d, %d of %d closes left their page", contractHotCloseLeafFillfactor, moved, contracts)
		}
		moved, _, _ = run(day.AddDate(0, 0, 1), func(leaf string) {
			contractHotCloseFillTestExec(t, ctx, fmt.Sprintf(`ALTER TABLE %s SET (fillfactor = 100)`, leaf))
		})
		t.Logf("fillfactor 100: %d of %d closes moved", moved, contracts)
		if moved < contracts/2 {
			t.Errorf("without a fillfactor only %d of %d closes left their page, so the test proves nothing", moved, contracts)
		}
	})
}
