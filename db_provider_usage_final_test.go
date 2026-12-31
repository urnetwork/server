// A deleted contract leaves no copy of its usage once every SN epoch that
// could read it is recorded (db_provider_usage_final.go), and a week of the
// archive then drops without a copy off the primary.
package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server/usagearchive"
)

// Pure: the migration replaces only the capture's body, under its name, locks
// and rewrites no table, and follows the migration that published the body
// before it.
func TestProviderUsageFinalSkipMigrationShape(t *testing.T) {
	version := ProviderUsageFinalSkipMigrationVersion()
	if !(ProviderUsageArchiveZeroByteSkipMigrationVersion() < version && version <= MigrationCount()) {
		t.Fatalf("the final-usage migration is at version %d of %d, the body before it at %d", version, MigrationCount(), ProviderUsageArchiveZeroByteSkipMigrationVersion())
	}
	sql := strings.TrimSpace(providerUsageFinalSkipSql)
	if !strings.HasPrefix(sql, "CREATE OR REPLACE FUNCTION transfer_contract_usage_archive_capture()") {
		t.Fatal("the migration does not replace the capture under its name")
	}
	if strings.Count(sql, ProviderUsageArchiveCaptureFunctionBodySql) != 1 {
		t.Fatal("the migration does not install the published body")
	}
	for _, statement := range []string{"DROP ", "ALTER TABLE", "CREATE TRIGGER", "LOCK ", "UPDATE ", "TRUNCATE"} {
		if strings.Contains(sql, statement) {
			t.Fatalf("the migration runs %q", statement)
		}
	}
	if strings.Contains(ProviderUsageArchiveCaptureZeroByteFunctionBodySql, providerUsageFinalSetting) {
		t.Fatal("the zero-byte migration's published body changed")
	}
}

// Deletes contractIds in one transaction on conn, naming finalTime as final
// when it is set.
func testFinalUsageDelete(t testing.TB, ctx context.Context, conn PgConn, finalTime *time.Time, contractIds ...Id) {
	t.Helper()
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{})
	Raise(err)
	defer tx.Rollback(ctx)
	if finalTime != nil {
		SetProviderUsageFinalInTx(ctx, tx, *finalTime)
	}
	if deleted := RaisePgResult(tx.Exec(ctx, `DELETE FROM transfer_contract WHERE contract_id = ANY($1)`, contractIds)).RowsAffected(); deleted != int64(len(contractIds)) {
		t.Fatalf("deleted %d of %d contracts", deleted, len(contractIds))
	}
	Raise(tx.Commit(ctx))
}

// The capture copies a contract only while its usage is not final. In one
// session: a contract that closed before the transaction's final time leaves no
// copy, one that closed at it or after it leaves its exact proof, and the next
// transaction, which names no time as every release before this one, copies a
// contract as old as the first. The setting never outlives its transaction.
func TestProviderUsageFinalLeavesNoCopy(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		finalTime := NowUtc().Add(-17 * 24 * time.Hour).Truncate(time.Second)
		contractOf := func(closeTime time.Time) Id {
			contractId := testContractIdAt(closeTime.Add(-time.Hour))
			testArchiveInsertContract(t, ctx, contractId, "settled", &closeTime, testArchiveUsage(1024))
			return contractId
		}
		before := contractOf(finalTime.Add(-time.Second))
		longBefore := contractOf(finalTime.Add(-30 * 24 * time.Hour))
		atFinal := contractOf(finalTime)
		after := contractOf(finalTime.Add(time.Hour))
		unnamed := contractOf(finalTime.Add(-time.Second))
		wantAfter := testArchiveSourceUsage(t, ctx, after)

		MaintenanceDb(ctx, func(conn PgConn) {
			testFinalUsageDelete(t, ctx, conn, &finalTime, before, longBefore, atFinal, after)
			testFinalUsageDelete(t, ctx, conn, nil, unnamed)
		})

		rows := testArchiveRows(t, ctx)
		for name, contractId := range map[string]Id{"closed before": before, "closed long before": longBefore} {
			if _, ok := rows[contractId]; ok {
				t.Errorf("the contract %s the final time left a copy", name)
			}
		}
		for name, contractId := range map[string]Id{"closed at": atFinal, "closed after": after, "deleted by a transaction without": unnamed} {
			if _, ok := rows[contractId]; !ok {
				t.Errorf("the contract %s the final time left no copy", name)
			}
		}
		if row := rows[after]; row.providerUsage == nil || *row.providerUsage != wantAfter {
			t.Errorf("the copy differs from its contract: %v, want %s", row.providerUsage, wantAfter)
		}
		connect.AssertEqual(t, len(rows), 3)
	})
}

// A terminal contract without a close time is copied whatever is final: it
// stops every epoch read until someone repairs it, and must keep doing so.
func TestProviderUsageFinalKeepsAnUndatedContract(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		contractId := testContractIdAt(NowUtc().Add(-40 * 24 * time.Hour))
		err := contractPartitionTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `ALTER TABLE transfer_contract DISABLE TRIGGER transfer_contract_usage_guard`))
			RaisePgResult(tx.Exec(ctx, `
				INSERT INTO transfer_contract (
					contract_id, source_network_id, source_id, destination_network_id, destination_id,
					transfer_byte_count, close_time, outcome, provider_usage, usage_origin_is_source
				) VALUES ($1, $2, $3, $4, $5, 1024, NULL, 'settled', NULL, true)
			`, contractId, NewId(), NewId(), NewId(), NewId()))
			RaisePgResult(tx.Exec(ctx, `ALTER TABLE transfer_contract ENABLE TRIGGER transfer_contract_usage_guard`))
		})
		connect.AssertEqual(t, err, nil)
		finalTime := NowUtc()
		MaintenanceDb(ctx, func(conn PgConn) {
			testFinalUsageDelete(t, ctx, conn, &finalTime, contractId)
		})
		row, ok := testArchiveRows(t, ctx)[contractId]
		if !ok || row.closeTime != nil {
			t.Fatalf("the undated contract's copy: found %t, close time %v", ok, row.closeTime)
		}
	})
}

// The migration applies on filled tables: contracts and copies made before it
// stay exactly as they were, the release before it (which names no final time)
// copies on both sides of it, and a transaction that names one is ignored by
// the body before it and obeyed after it.
func TestProviderUsageFinalSkipMigrationOnFilledTables(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		version := ProviderUsageFinalSkipMigrationVersion()
		ApplyDbMigrationsUpTo(ctx, version-1)
		finalTime := NowUtc().Add(-17 * 24 * time.Hour).Truncate(time.Second)
		closeTime := finalTime.Add(-time.Hour)
		contractOf := func() Id {
			contractId := testContractIdAt(closeTime.Add(-time.Hour))
			testArchiveInsertContract(t, ctx, contractId, "settled", &closeTime, testArchiveUsage(1024))
			return contractId
		}
		copiedBefore, copiedNamed, live := contractOf(), contractOf(), contractOf()
		MaintenanceDb(ctx, func(conn PgConn) {
			testFinalUsageDelete(t, ctx, conn, nil, copiedBefore)
			testFinalUsageDelete(t, ctx, conn, &finalTime, copiedNamed)
		})
		archivedBefore := testArchiveProofs(testArchiveRows(t, ctx))
		connect.AssertEqual(t, len(archivedBefore), 2)
		liveBefore := testArchiveSourceUsage(t, ctx, live)

		ApplyDbMigrationsUpTo(ctx, version)
		connect.AssertEqual(t, testArchiveProofs(testArchiveRows(t, ctx)), archivedBefore)
		connect.AssertEqual(t, testArchiveSourceUsage(t, ctx, live), liveBefore)

		unnamedAfter := contractOf()
		MaintenanceDb(ctx, func(conn PgConn) {
			testFinalUsageDelete(t, ctx, conn, &finalTime, live)
			testFinalUsageDelete(t, ctx, conn, nil, unnamedAfter)
		})
		rows := testArchiveRows(t, ctx)
		_, liveCopied := rows[live]
		_, unnamedCopied := rows[unnamedAfter]
		if liveCopied || !unnamedCopied || len(rows) != 3 {
			t.Fatalf("after the migration: the final contract copied %t, the running release's %t, %d copies", liveCopied, unnamedCopied, len(rows))
		}
	})
}

// Pure: the final mode takes no date and no copy, and a week is due once it
// ended 18 days ago; the other modes keep their 25 days.
func TestProviderUsageArchiveFinalModeRangeExpiry(t *testing.T) {
	family := providerUsageArchivePartitionFamily
	settings := DefaultProviderUsageArchiveExportSettings()
	control := NarrowProviderUsageArchiveExportControl(map[string]string{"mode": "final", "closeTimeFloor": "2026-09-01"}, settings)
	connect.AssertEqual(t, control.Mode, ProviderUsageArchiveExportModeFinal)
	connect.AssertEqual(t, control.Mode.String(), "final")
	final := WithProviderUsageArchiveExportControlValue(context.Background(), control)
	on := WithProviderUsageArchiveExportControlValue(context.Background(), NarrowProviderUsageArchiveExportControl(map[string]string{"mode": "on", "closeTimeFloor": "rolling"}, settings))
	week := family.RangeAt(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC))
	const day = 24 * time.Hour
	for _, c := range []struct {
		name string
		ctx  context.Context
		age  time.Duration
		want bool
	}{
		{name: "final, a second short of 18 days", ctx: final, age: 18*day - time.Second, want: false},
		{name: "final, 18 days", ctx: final, age: 18 * day, want: true},
		{name: "on, 18 days", ctx: on, age: 18 * day, want: false},
		{name: "on, a second short of 25 days", ctx: on, age: 25*day - time.Second, want: false},
		{name: "on, 25 days", ctx: on, age: 25 * day, want: true},
	} {
		if got := family.IsExpired(c.ctx, week.Upper.Add(c.age), week); got != c.want {
			t.Errorf("%s: due %t, want %t", c.name, got, c.want)
		}
	}
	connect.AssertEqual(t, family.IsExpired(final, week.Upper.Add(100*day), PartitionRange{Default: true}), false)
	// a field that does not parse turns this mode off too
	invalid := NarrowProviderUsageArchiveExportControl(map[string]string{"mode": "final", "maxWeeksPerPass": "0"}, settings)
	connect.AssertEqual(t, invalid.Mode, ProviderUsageArchiveExportModeOff)
	connect.AssertEqual(t, usagearchive.MinCloseAge, 25*day)
}

// In the final mode a week drops without an export once every epoch that
// could read it is recorded, one a pass, an empty week too. A week an
// unrecorded epoch can still read stays, and so does one with an undated row
// or a row closed after the floor. With the mode on, the same week waits for
// its export as before.
func TestProviderUsageArchiveFinalWeekDropsWithoutAnExport(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		family := providerUsageArchivePartitionFamily
		now := NowUtc()
		weeks := []PartitionRange{}
		for _, ago := range []int{12, 11, 10, 9, 6} {
			r := family.RangeAt(now.Add(-time.Duration(ago) * testArchiveWeek))
			_, err := family.EnsureRangeFor(ctx, r.Lower)
			connect.AssertEqual(t, err, nil)
			weeks = append(weeks, r)
		}
		undated, lateClosed, filled, empty, unrecorded := weeks[0], weeks[1], weeks[2], weeks[3], weeks[4]
		for _, r := range []PartitionRange{undated, lateClosed, filled, unrecorded} {
			closeTime := r.Lower.Add(2 * time.Hour)
			testExportArchiveContract(t, ctx, r.Lower.Add(time.Hour), &closeTime, testArchiveUsage(1))
		}
		testExportArchiveUndatedContract(t, ctx, undated.Lower.Add(2*time.Hour))
		lateClose := now.Add(-24 * time.Hour)
		testExportArchiveContract(t, ctx, lateClosed.Lower.Add(2*time.Hour), &lateClose, testArchiveUsage(2))

		// the epoch of the last week is not recorded: the floor is a week
		// before its window
		windowOpen := unrecorded.Lower
		blocks := int64(now.Sub(windowOpen) / (providerUsageArchiveSnBlockSeconds * time.Second))
		connect.AssertEqual(t, testArchiveExec(ctx,
			`INSERT INTO st_chain_sync (deployment_key, singleton_id, high_water_block, update_time, block_hash) VALUES ('964:0xfinalweektest', 1, 9000000, now() AT TIME ZONE 'UTC', '')`,
		), nil)
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `
				INSERT INTO st_epoch (deployment_key, epoch, start_block, commit_deadline_block, trails_deadline_block, finalize_block, status)
				VALUES ('964:0xfinalweektest', 1, 9000000 - $1::bigint, 9000000, 9000000, 9000000, 'open')
			`, blocks))
		})

		settings := DefaultProviderUsageArchiveExportSettings()
		pass := func(mode string) *PartitionRetireReport {
			control := NarrowProviderUsageArchiveExportControl(map[string]string{"mode": mode, "closeTimeFloor": "rolling"}, settings)
			report, _ := family.Retire(WithProviderUsageArchiveExportControlValue(ctx, control), NowUtc(), PartitionFamilyState{}, time.Now().Add(time.Minute))
			return report
		}
		leafOf := func(r PartitionRange) string { return family.LeafName(testArchiveTable, r) }

		report := pass("on")
		connect.AssertEqual(t, len(report.Dropped), 0)
		if blocker := report.Blocked[leafOf(filled)]; !strings.Contains(blocker, "no verified export") {
			t.Fatalf("with the mode on the week stays for %q", blocker)
		}

		report = pass("final")
		connect.AssertEqual(t, report.Dropped, []string{leafOf(filled)})
		if blocker := report.Blocked[leafOf(undated)]; blocker != "a row has no close time" {
			t.Errorf("the undated week stays for %q", blocker)
		}
		if blocker := report.Blocked[leafOf(lateClosed)]; !strings.Contains(blocker, "not before the close time floor") {
			t.Errorf("the late-closed week stays for %q", blocker)
		}
		if blocker := report.Blocked[leafOf(empty)]; !strings.Contains(blocker, "brake") {
			t.Errorf("the empty week stays for %q", blocker)
		}
		report = pass("final")
		connect.AssertEqual(t, report.Dropped, []string{leafOf(empty)})
		report = pass("final")
		connect.AssertEqual(t, len(report.Dropped), 0)
		if blocker := report.Blocked[leafOf(unrecorded)]; !strings.Contains(blocker, "SN epoch not yet recorded") {
			t.Errorf("the week of the unrecorded epoch stays for %q", blocker)
		}

		// recorded, the epoch's own week goes; the two weeks that wait for a
		// repair or an epoch stay
		connect.AssertEqual(t, testArchiveExec(ctx,
			`UPDATE st_epoch SET status = 'finalized', finalized_time = now() WHERE deployment_key = '964:0xfinalweektest' AND epoch = 1`,
			`INSERT INTO st_epoch (deployment_key, epoch, start_block, commit_deadline_block, trails_deadline_block, finalize_block, status)
			 VALUES ('964:0xfinalweektest', 2, 9000000, 9000000, 9000000, 9000000, 'open')`,
		), nil)
		report = pass("final")
		connect.AssertEqual(t, report.Dropped, []string{leafOf(unrecorded)})
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM st_provider_usage_archive`), int64(4))
	})
}
