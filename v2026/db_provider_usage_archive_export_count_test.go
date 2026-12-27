// The exporter's count of a week it holds a copy of (usagearchive
// ExportCandidate): in slices of the week, each a short statement. Runs
// against PostgreSQL.
package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/usagearchive"
)

// The exporter counts a week it holds a copy of, to learn whether the copy
// still holds all its rows. Until 2026-12-21 one statement counted the whole
// leaf: 90 s for the week of 2026-10-05 (203M rows) on Main, so about 6.5
// minutes for the week of 2026-11-16 (882M rows), past the 4-minute statement
// bound of the exporter's session. Once that week was copied, every run
// before its drop would have failed at it and exported no later week. The
// count now reads the week in slices of its ids, an hour each, every one a
// statement of its own, and their sum decides as the one count did.
func TestProviderUsageArchiveExportCandidateCountsTheWeekInSlices(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		family := providerUsageArchivePartitionFamily
		week := family.RangeAt(NowUtc().Add(-20 * testArchiveWeek))
		_, err := family.EnsureRangeFor(ctx, week.Lower)
		connect.AssertEqual(t, err, nil)
		leafName := family.LeafName(testArchiveTable, week)
		closeTime := week.Lower.Add(90 * time.Minute)
		for i := range 6 {
			testExportArchiveContract(t, ctx, week.Lower.Add(time.Duration(i+1)*time.Hour), &closeTime, testArchiveUsage(int64(i+1)))
		}
		dir := t.TempDir()
		testExportWeek(t, ctx, leafName, dir, testExportClock())
		manifests, err := usagearchive.ListManifests(dir)
		connect.AssertEqual(t, err, nil)
		quoted := `public."` + leafName + `"`

		// whether the exporter would export the week, and the statements that
		// counted its rows
		candidate := func() (bool, string, []string) {
			t.Helper()
			observer := &testArchiveStatementObserver{}
			scope, err := NewTestPgQueryScope(ctx, observer)
			if err != nil {
				t.Fatal(err)
			}
			var export bool
			var reason string
			func() {
				defer func() {
					if err := scope.Close(); err != nil {
						t.Error(err)
					}
				}()
				MaintenanceDb(ctx, func(conn PgConn) {
					var leaves []usagearchive.WeekLeaf
					leaves, err = usagearchive.ListWeekLeaves(ctx, conn.Conn())
					if err != nil {
						return
					}
					index := slices.IndexFunc(leaves, func(leaf usagearchive.WeekLeaf) bool { return leaf.Leaf == leafName })
					export, reason, err = usagearchive.ExportCandidate(ctx, conn.Conn(), leaves[index], NowUtc(), manifests[leafName])
				})
			}()
			connect.AssertEqual(t, err, nil)
			counts := []string{}
			for _, statement := range observer.taken() {
				if strings.HasPrefix(strings.TrimSpace(statement), "SELECT count(*) FROM "+quoted) {
					counts = append(counts, statement)
				}
			}
			return export, reason, counts
		}

		export, reason, counts := candidate()
		connect.AssertEqual(t, export, false)
		if !strings.Contains(reason, "already holds its 6 rows") {
			t.Fatalf("the week is decided for %q", reason)
		}
		for _, statement := range counts {
			if !strings.Contains(statement, "<= contract_id AND contract_id <") {
				t.Fatalf("the exporter counted the whole week in one statement: %q", statement)
			}
		}
		// one statement for each hour of the week
		connect.AssertEqual(t, len(counts), 168)

		// a row archived after the copy: the slices' sum finds it
		testExportArchiveContract(t, ctx, week.Lower.Add(30*time.Hour), &closeTime, testArchiveUsage(7))
		export, reason, _ = candidate()
		connect.AssertEqual(t, export, true)
		if !strings.HasPrefix(reason, "7 rows") {
			t.Fatalf("the grown week is decided for %q", reason)
		}
	})
}
