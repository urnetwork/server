// The usage archive export of a week over several runs
// (usagearchive/export_parts.go): a week too big for one run's deadline
// finishes over two runs, verifies, registers, drops and restores. Runs
// against PostgreSQL.
package server

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/usagearchive"
)

// A week of six closed rows the retention pass can drop, and its leaf.
func testExportResumeWeek(t testing.TB) (PartitionRange, string) {
	ctx := t.Context()
	family := providerUsageArchivePartitionFamily
	week := family.RangeAt(NowUtc().Add(-20 * testArchiveWeek))
	_, err := family.EnsureRangeFor(ctx, week.Lower)
	connect.AssertEqual(t, err, nil)
	closeTime := week.Lower.Add(90 * time.Minute).Add(250 * time.Millisecond)
	for i := range 6 {
		testExportArchiveContract(t, ctx, week.Lower.Add(time.Duration(i+1)*time.Hour), &closeTime, testArchiveUsage(int64(i+1)))
	}
	return week, family.LeafName(testArchiveTable, week)
}

// One retention pass with the export control on: what dropped, and why the
// leaf stays.
func testExportResumeRetire(t testing.TB, leaf string) ([]string, string) {
	ctx := t.Context()
	settings := DefaultProviderUsageArchiveExportSettings()
	control := NarrowProviderUsageArchiveExportControl(map[string]string{"mode": "on", "closeTimeFloor": NowUtc().Add(-10 * testArchiveWeek).Format(time.RFC3339)}, settings)
	report, _ := providerUsageArchivePartitionFamily.Retire(WithProviderUsageArchiveExportControlValue(ctx, control), NowUtc(), PartitionFamilyState{}, time.Now().Add(time.Minute))
	return report.Dropped, report.Blocked[leaf]
}

// The root cause of the export stall from 2026-12-21: a run that reached its
// deadline inside a week kept nothing, so the next run read the week from its
// first batch again. A week bigger than one run's deadline could never finish
// (the week of 2026-11-16 holds 882M rows; a run of 210 minutes reads at most
// about 55k rows/s), and the week of 2026-11-09 lost the 394M rows a run had
// read when the night's backup copy slowed it. Here each run has the time of
// two batches and the week needs three: before the fix the second run read
// the first two batches again and stopped at its deadline as the first had;
// now it reads on from the first run's part, and the week verifies, registers,
// drops against its copy and restores from it.
func TestProviderUsageArchiveExportFinishesAWeekOverTwoRuns(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, leaf := testExportResumeWeek(t)
		rows, digest, err := testOneStatementDigest(ctx, leaf)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, rows, int64(6))
		dir := t.TempDir()
		now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
		batches := 0
		// a run from now: each batch of two rows takes an hour, and the run
		// starts no batch two hours after its start
		run := func() (*usagearchive.Manifest, error) {
			deadline := now.Add(2 * time.Hour)
			return testExportBatchedWeek(ctx, leaf, func(pid uint32) *usagearchive.ExportSettings {
				return &usagearchive.ExportSettings{
					Dir:      dir,
					Host:     "test",
					Clock:    func() time.Time { return now },
					Batch:    testExportBatchSettings(2),
					Deadline: deadline,
					AfterBatch: func(batch int, rows int64) error {
						batches++
						now = now.Add(time.Hour)
						return nil
					},
				}
			})
		}
		_, err = run()
		if !errors.Is(err, usagearchive.ErrExportDeadline) {
			t.Fatalf("the first run ended with %v, not at its deadline", err)
		}
		connect.AssertEqual(t, batches, 2)
		// the next night
		now = now.Add(22 * time.Hour)
		manifest, err := run()
		if err != nil {
			t.Fatalf("the second run did not finish the week: %v", err)
		}
		connect.AssertEqual(t, batches, 3)
		connect.AssertEqual(t, manifest.Rows, int64(6))
		connect.AssertEqual(t, manifest.RowDigest, digest)
		manifestPath := filepath.Join(dir, usagearchive.ManifestPathOf(manifest.File))
		reread, err := usagearchive.VerifyManifest(manifestPath)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, reread.RowDigest, digest)

		testRegisterExport(t, ctx, manifestPath)
		before := testArchiveProofs(testArchiveRows(t, ctx))
		connect.AssertEqual(t, len(before), 6)
		dropped, blocker := testExportResumeRetire(t, leaf)
		if len(dropped) != 1 || dropped[0] != leaf {
			t.Fatalf("the week did not drop: %q", blocker)
		}
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM st_provider_usage_archive_export WHERE dropped_time IS NOT NULL AND row_count = 6`), int64(1))

		var restored *usagearchive.RestoreReport
		MaintenanceDb(ctx, func(conn PgConn) {
			restored, err = usagearchive.Restore(ctx, conn.Conn(), manifestPath, "st_provider_usage_archive_restore_resume_test")
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, restored.Rows, int64(6))
		connect.AssertEqual(t, restored.RowDigest, digest)
		connect.AssertEqual(t, testArchiveExec(ctx, usagearchive.AttachSql(reread, "st_provider_usage_archive_restore_resume_test")...), nil)
		connect.AssertEqual(t, testArchiveProofs(testArchiveRows(t, ctx)), before)
	})
}
