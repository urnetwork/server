// The usage archive export's copies in parts (usagearchive/export_parts.go)
// and the ledger: only the whole set of a week's verified parts is ever
// registered, and the drop fence matches only the whole week; a copy that is
// one file, as exports wrote before 2026-12-21, still verifies, registers,
// drops and restores. These run against PostgreSQL.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/usagearchive"
)

// Exports leaf in parts of two rows under settings that change nothing else.
func testExportResumeParts(t testing.TB, leaf string, dir string, deadline time.Time) (*usagearchive.Manifest, error) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	bounds := testExportBatchSettings(2)
	bounds.PartRows = 2
	return testExportBatchedWeek(t.Context(), leaf, func(pid uint32) *usagearchive.ExportSettings {
		return &usagearchive.ExportSettings{
			Dir:      dir,
			Host:     "test",
			Clock:    func() time.Time { now = now.Add(time.Second); return now },
			Batch:    bounds,
			Deadline: deadline,
		}
	})
}

// Only the whole set of a week's verified parts reaches the ledger, and the
// drop fence drops the week only against the whole week. Unfinished parts
// register nothing; a finished copy with a part missing or changed does not
// verify and is never registered; a ledger row of the figures of some parts
// keeps the week. With every part back, the copy registers and the week
// drops.
func TestProviderUsageArchiveExportLedgersOnlyTheWholeWeek(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, leaf := testExportResumeWeek(t)
		dir := t.TempDir()
		ledgerRows := func() int64 {
			return testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM st_provider_usage_archive_export`)
		}
		registerStored := func() ([]string, error) {
			var written []string
			var err error
			MaintenanceDb(ctx, func(conn PgConn) {
				written, err = usagearchive.RegisterStoredCopies(ctx, conn.Conn(), dir, "test:"+dir)
			})
			return written, err
		}
		stays := func(reason string) {
			t.Helper()
			dropped, blocker := testExportResumeRetire(t, leaf)
			connect.AssertEqual(t, len(dropped), 0)
			if !strings.Contains(blocker, reason) {
				t.Fatalf("the week stays for %q, not %q", blocker, reason)
			}
		}

		// a run whose deadline passed before its first batch keeps nothing
		_, err := testExportResumeParts(t, leaf, dir, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		if !errors.Is(err, usagearchive.ErrExportDeadline) {
			t.Fatalf("the run ended with %v", err)
		}
		entries, err := os.ReadDir(dir)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(entries), 0)

		// the finished week, in three parts
		manifest, err := testExportResumeParts(t, leaf, dir, time.Time{})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(manifest.Parts), 3)
		manifestPath := filepath.Join(dir, usagearchive.ManifestPathOf(manifest.File))
		stays("no verified export of the week is in the ledger")

		// a part changed, or missing: the copy is never registered
		for _, change := range []struct {
			what   string
			change func(path string) error
		}{
			{"a byte of a part changed", func(path string) error {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				data[len(data)/2] ^= 0x01
				return os.WriteFile(path, data, 0o640)
			}},
			{"a part missing", os.Remove},
		} {
			partPath := filepath.Join(dir, manifest.Parts[1].File)
			original, err := os.ReadFile(partPath)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, change.change(partPath), nil)
			MaintenanceDb(ctx, func(conn PgConn) {
				_, _, err = usagearchive.Register(ctx, conn.Conn(), manifestPath, "test:"+dir)
			})
			if err == nil {
				t.Fatalf("a copy with %s was registered", change.what)
			}
			written, err := registerStored()
			if err == nil || len(written) != 0 {
				t.Fatalf("a copy with %s was registered with the stored copies: %v, %v", change.what, written, err)
			}
			connect.AssertEqual(t, ledgerRows(), int64(0))
			stays("no verified export of the week is in the ledger")
			connect.AssertEqual(t, os.WriteFile(partPath, original, 0o640), nil)
		}

		// a manifest of the first two parts alone, with their figures, does
		// not verify either
		partial := *manifest
		partial.Parts = manifest.Parts[:2]
		partial.Rows, partial.NullCloseRows, partial.CopyBytes, partial.FileBytes = 0, 0, 0, 0
		var partialDigest big.Int
		for _, part := range partial.Parts {
			partial.Rows += part.Rows
			partial.NullCloseRows += part.NullCloseRows
			partial.CopyBytes += part.CopyBytes
			partial.FileBytes += part.FileBytes
			value, ok := new(big.Int).SetString(part.RowDigest, 10)
			connect.AssertEqual(t, ok, true)
			partialDigest.Add(&partialDigest, value)
		}
		partial.RowDigest = partialDigest.String()
		partial.MaxContractId = partial.Parts[1].MaxContractId
		original, err := os.ReadFile(manifestPath)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, usagearchive.WriteManifest(manifestPath, &partial), nil)
		MaintenanceDb(ctx, func(conn PgConn) {
			_, _, err = usagearchive.Register(ctx, conn.Conn(), manifestPath, "test:"+dir)
		})
		if err == nil {
			t.Fatal("a copy of two of the week's three parts was registered")
		}
		connect.AssertEqual(t, ledgerRows(), int64(0))
		connect.AssertEqual(t, os.WriteFile(manifestPath, original, 0o640), nil)

		// the whole copy registers; a ledger row of the first two parts'
		// figures keeps the week, and the whole week's drops it
		written, err := registerStored()
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, written, []string{manifest.File})
		connect.AssertEqual(t, testArchiveExec(ctx, fmt.Sprintf(`UPDATE st_provider_usage_archive_export SET row_count = %d, row_digest = %s`, partial.Rows, partial.RowDigest)), nil)
		stays("no verified export holds the week's 6 rows")
		connect.AssertEqual(t, testArchiveExec(ctx, fmt.Sprintf(`UPDATE st_provider_usage_archive_export SET row_count = %d, row_digest = %s`, manifest.Rows, manifest.RowDigest)), nil)
		dropped, blocker := testExportResumeRetire(t, leaf)
		if len(dropped) != 1 || dropped[0] != leaf {
			t.Fatalf("the week did not drop: %q", blocker)
		}
	})
}

// A copy that is one file, as exports wrote before 2026-12-21, still
// verifies, registers, drops its week and restores it. The one-file copy here
// is a one-part copy under the one-file format: the same file and figures.
func TestProviderUsageArchiveExportOneFileCopyStillDrops(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, leaf := testExportResumeWeek(t)
		_, digest, err := testOneStatementDigest(ctx, leaf)
		connect.AssertEqual(t, err, nil)
		dir := t.TempDir()
		manifest, manifestPath := testExportWeek(t, ctx, leaf, dir, testExportClock())
		connect.AssertEqual(t, len(manifest.Parts), 1)
		connect.AssertEqual(t, os.Rename(filepath.Join(dir, manifest.Parts[0].File), filepath.Join(dir, manifest.File)), nil)
		// the keys an export wrote before 2026-12-21, and no others
		data, err := json.MarshalIndent(map[string]any{
			"format": usagearchive.ManifestFormat, "leaf": manifest.Leaf, "week_start": manifest.WeekStart,
			"lower_contract_id": manifest.LowerContractId, "upper_contract_id": manifest.UpperContractId,
			"rows": manifest.Rows, "null_close_rows": manifest.NullCloseRows,
			"min_contract_id": manifest.MinContractId, "max_contract_id": manifest.MaxContractId,
			"min_close_time": manifest.MinCloseTime, "max_close_time": manifest.MaxCloseTime,
			"row_digest": manifest.RowDigest, "copy_sha256": manifest.CopySha256, "copy_bytes": manifest.CopyBytes,
			"file": manifest.File, "file_sha256": manifest.FileSha256, "file_bytes": manifest.FileBytes,
			"snapshot_time": manifest.SnapshotTime, "export_host": manifest.ExportHost, "verified_time": manifest.VerifiedTime,
		}, "", "  ")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, os.WriteFile(manifestPath, append(data, '\n'), 0o640), nil)

		reread, err := usagearchive.VerifyManifest(manifestPath)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, reread.Format, usagearchive.ManifestFormat)
		connect.AssertEqual(t, reread.RowDigest, digest)
		testRegisterExport(t, ctx, manifestPath)
		connect.AssertEqual(t, testContractPartitionScalar[string](t, ctx, `SELECT file_name FROM st_provider_usage_archive_export`), manifest.File)
		dropped, blocker := testExportResumeRetire(t, leaf)
		if len(dropped) != 1 || dropped[0] != leaf {
			t.Fatalf("the week did not drop: %q", blocker)
		}
		var restored *usagearchive.RestoreReport
		MaintenanceDb(ctx, func(conn PgConn) {
			restored, err = usagearchive.Restore(ctx, conn.Conn(), manifestPath, "st_provider_usage_archive_restore_one_file_test")
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, restored.Rows, int64(6))
		connect.AssertEqual(t, restored.RowDigest, digest)
	})
}
