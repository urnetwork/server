// The usage archive export under a stall: the snapshot an export holds has a
// bound PostgreSQL enforces. Runs against PostgreSQL.
package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/usagearchive"
)

// The root cause of 2026-11-30, through the export's own API: the export's
// transaction lifted statement_timeout, idle_in_transaction_session_timeout
// and transaction_timeout to 0, so nothing bounded how long its snapshot held
// Main's vacuum horizon (1h16m that day, until an operator canceled it). Here
// the export is stalled behind a lock on its leaf after its snapshot is taken:
// it must give up within its bound, holding nothing and leaving no file, and
// not wait as long as the lock is held. Before the fix the export waited for
// as long as the lock was held.
func TestProviderUsageArchiveExportGivesUpAStalledSnapshot(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		family := providerUsageArchivePartitionFamily
		week := family.RangeAt(NowUtc().Add(-20 * testArchiveWeek))
		_, err := family.EnsureRangeFor(ctx, week.Lower)
		connect.AssertEqual(t, err, nil)
		leaf := family.LeafName(testArchiveTable, week)
		closeTime := week.Lower.Add(time.Hour)
		testExportArchiveContract(t, ctx, week.Lower.Add(time.Hour), &closeTime, testArchiveUsage(1))

		locker, err := AcquireMaintenanceDbConn(ctx)
		connect.AssertEqual(t, err, nil)
		defer locker.Release()
		lockTx, err := locker.Begin(ctx)
		connect.AssertEqual(t, err, nil)
		defer lockTx.Rollback(ctx)

		dir := t.TempDir()
		listed := make(chan struct{})
		locked := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := testExportWeekErr(ctx, leaf, dir, testExportClock(), func() {
				close(listed)
				<-locked
			})
			done <- err
		}()
		// once the export has its leaf, another session holds the leaf, as a
		// long DDL or a VACUUM FULL would
		<-listed
		_, err = lockTx.Exec(ctx, `LOCK TABLE public.`+quoteIdentifier(leaf)+` IN ACCESS EXCLUSIVE MODE`)
		close(locked)
		connect.AssertEqual(t, err, nil)
		select {
		case err = <-done:
		case <-time.After(3 * time.Minute):
			// release the export before failing
			lockTx.Rollback(ctx)
			<-done
			t.Fatal("the export waited on its leaf for 3 minutes, holding its snapshot")
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("the stalled export ended with %v, not its lock timeout", err)
		}
		entries, err := os.ReadDir(dir)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(entries), 0)
	})
}

// Exports the leaf to dir with the export's own settings, from any goroutine,
// calling beforeExport between listing the leaves and the export.
func testExportWeekErr(ctx context.Context, leafName string, dir string, clock func() time.Time, beforeExport func()) (manifest *usagearchive.Manifest, returnErr error) {
	MaintenanceDb(ctx, func(conn PgConn) {
		leaves, err := usagearchive.ListWeekLeaves(ctx, conn.Conn())
		beforeExport()
		if err != nil {
			returnErr = err
			return
		}
		index := slices.IndexFunc(leaves, func(leaf usagearchive.WeekLeaf) bool { return leaf.Leaf == leafName })
		if index < 0 {
			returnErr = fmt.Errorf("no week leaf %s", leafName)
			return
		}
		manifest, returnErr = usagearchive.ExportWeek(ctx, conn.Conn(), leaves[index], &usagearchive.ExportSettings{Dir: dir, Host: "test", Clock: clock})
	})
	return
}
