// The usage archive export's batches (usagearchive/export_batch.go): each
// batch of a week is read in a transaction of its own, the export holds no
// transaction between batches, pauses after a slow batch, and stops at its
// deadline, keeping what it read as a part for the next run; and each batch's
// statements read the batch from the key's index, not the rest of the week.
// These run against PostgreSQL.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/usagearchive"
)

// Batches small enough that six rows take three, that never pause unless a
// test makes one slow, under bounds PostgreSQL enforces.
func testExportBatchSettings(maxRows int) *usagearchive.ExportBatchSettings {
	return &usagearchive.ExportBatchSettings{
		MaxRows:            maxRows,
		MinRows:            1,
		Target:             time.Hour,
		Slow:               2 * time.Hour,
		SlowPause:          10 * time.Minute,
		StatementTimeout:   time.Minute,
		LockTimeout:        10 * time.Second,
		IdleTimeout:        time.Minute,
		TransactionTimeout: 2 * time.Minute,
	}
}

// A week of six archived rows, one without a close time, in contract id
// order; returns the week's leaf.
func testExportBatchWeek(t testing.TB, ctx context.Context) string {
	family := providerUsageArchivePartitionFamily
	week := family.RangeAt(NowUtc().Add(-20 * testArchiveWeek))
	_, err := family.EnsureRangeFor(ctx, week.Lower)
	connect.AssertEqual(t, err, nil)
	closeTime := week.Lower.Add(90 * time.Minute).Add(250 * time.Millisecond)
	for i := range 5 {
		testExportArchiveContract(t, ctx, week.Lower.Add(time.Duration(i+1)*time.Hour), &closeTime, testArchiveUsage(int64(i+1)))
	}
	testExportArchiveUndatedContract(t, ctx, week.Lower.Add(7*time.Hour))
	return family.LeafName(testArchiveTable, week)
}

// The exporter's session as another session of the same role sees it: its
// state, and whether it holds a snapshot or a transaction.
func testExporterSession(ctx context.Context, pid uint32) (state string, snapshot bool, transaction bool, returnErr error) {
	var visible bool
	MaintenanceDb(ctx, func(probe PgConn) {
		returnErr = probe.QueryRow(
			ctx,
			`SELECT coalesce(state, ''), backend_xmin IS NOT NULL, xact_start IS NOT NULL, query IS NOT NULL FROM pg_stat_activity WHERE pid = $1`,
			int64(pid),
		).Scan(&state, &snapshot, &transaction, &visible)
	})
	if returnErr == nil && !visible {
		returnErr = errors.New("the probe cannot read the exporter's session")
	}
	return
}

// The leaf's rows and row digest in one statement and one snapshot, under the
// export's session settings: the reference the batches' sums must equal.
func testOneStatementDigest(ctx context.Context, leaf string) (rows int64, digest string, returnErr error) {
	MaintenanceDb(ctx, func(conn PgConn) {
		tx, err := conn.Begin(ctx)
		if err != nil {
			returnErr = err
			return
		}
		defer tx.Rollback(ctx)
		for _, statement := range usagearchive.SessionSettingsSql() {
			if _, err := tx.Exec(ctx, statement); err != nil {
				returnErr = err
				return
			}
		}
		returnErr = tx.QueryRow(ctx, usagearchive.DigestSql("public."+quoteIdentifier(leaf))).Scan(&rows, &digest)
	})
	return
}

// Exports leaf to dir on a maintenance session of its own under settings,
// whose hooks may read the session's pid.
func testExportBatchedWeek(ctx context.Context, leaf string, settings func(pid uint32) *usagearchive.ExportSettings) (manifest *usagearchive.Manifest, returnErr error) {
	MaintenanceDb(ctx, func(conn PgConn) {
		leaves, err := usagearchive.ListWeekLeaves(ctx, conn.Conn())
		if err != nil {
			returnErr = err
			return
		}
		index := slices.IndexFunc(leaves, func(l usagearchive.WeekLeaf) bool { return l.Leaf == leaf })
		if index < 0 {
			returnErr = fmt.Errorf("no week leaf %s", leaf)
			return
		}
		manifest, returnErr = usagearchive.ExportWeek(ctx, conn.Conn(), leaves[index], settings(conn.Conn().PgConn().PID()))
	})
	return
}

// The root cause of 2026-11-30: the export read the week of 2026-10-05 (201M
// rows) in one REPEATABLE READ snapshot, its figures and then its COPY, and
// held Main's vacuum horizon for 1h16m until the COPY was canceled. The export
// now reads a week in batches, each in its own transaction: after every
// batch, another session sees the exporter idle, with no transaction and no
// snapshot. The batches' summed figures are the leaf's figures in one
// snapshot, the stream matches them, and the copy restores to them.
func TestProviderUsageArchiveExportHoldsNoSnapshotBetweenBatches(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		leaf := testExportBatchWeek(t, ctx)
		dir := t.TempDir()
		batches := []int64{}
		manifest, err := testExportBatchedWeek(ctx, leaf, func(pid uint32) *usagearchive.ExportSettings {
			return &usagearchive.ExportSettings{
				Dir:   dir,
				Host:  "test",
				Clock: testExportClock(),
				Batch: testExportBatchSettings(2),
				AfterBatch: func(batch int, rows int64) error {
					batches = append(batches, rows)
					state, snapshot, transaction, err := testExporterSession(ctx, pid)
					if err != nil {
						return err
					}
					if state != "idle" || snapshot || transaction {
						return fmt.Errorf("after batch %d the exporter is %q, holding a snapshot %t, in a transaction %t", batch, state, snapshot, transaction)
					}
					return nil
				},
			}
		})
		connect.AssertEqual(t, err, nil)
		// six rows in batches of two: the last batch finds no row after its two
		connect.AssertEqual(t, batches, []int64{2, 2, 2})
		connect.AssertEqual(t, manifest.Rows, int64(6))
		connect.AssertEqual(t, manifest.NullCloseRows, int64(1))
		// the leaf's figures in one snapshot
		rows, digest, err := testOneStatementDigest(ctx, leaf)
		connect.AssertEqual(t, err, nil)
		var minClose, maxClose, minId, maxId string
		MaintenanceDb(ctx, func(conn PgConn) {
			err = conn.QueryRow(
				ctx,
				fmt.Sprintf(`SELECT min(close_time)::text, max(close_time)::text, (SELECT contract_id::text AS first_contract_id FROM public.%[1]s ORDER BY contract_id LIMIT 1), (SELECT contract_id::text AS last_contract_id FROM public.%[1]s ORDER BY contract_id DESC LIMIT 1) FROM public.%[1]s`, quoteIdentifier(leaf)),
			).Scan(&minClose, &maxClose, &minId, &maxId)
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, rows, int64(6))
		connect.AssertEqual(t, manifest.RowDigest, digest)
		connect.AssertEqual(t, manifest.MinCloseTime, minClose)
		connect.AssertEqual(t, manifest.MaxCloseTime, maxClose)
		connect.AssertEqual(t, manifest.MinContractId, minId)
		connect.AssertEqual(t, manifest.MaxContractId, maxId)
		manifestPath := filepath.Join(dir, usagearchive.ManifestPathOf(manifest.File))
		_, err = usagearchive.VerifyManifest(manifestPath)
		connect.AssertEqual(t, err, nil)
		// the copy of three batches restores to the week's rows
		var restored *usagearchive.RestoreReport
		MaintenanceDb(ctx, func(conn PgConn) {
			restored, err = usagearchive.Restore(ctx, conn.Conn(), manifestPath, "st_provider_usage_archive_restore_batch_test")
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, restored.Rows, int64(6))
		connect.AssertEqual(t, restored.RowDigest, digest)
	})
}

// A batch slower than its bound means Main reads slowly: the export pauses,
// holding no transaction, then reads the rest in smaller batches, to the
// same copy.
func TestProviderUsageArchiveExportPausesAfterASlowBatch(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		leaf := testExportBatchWeek(t, ctx)
		now := time.Date(2026, 12, 1, 1, 30, 0, 0, time.UTC)
		batches := []int64{}
		pauses := []time.Duration{}
		bounds := testExportBatchSettings(3)
		bounds.Slow = 30 * time.Second
		manifest, err := testExportBatchedWeek(ctx, leaf, func(pid uint32) *usagearchive.ExportSettings {
			return &usagearchive.ExportSettings{
				Dir:   t.TempDir(),
				Host:  "test",
				Clock: func() time.Time { return now },
				Batch: bounds,
				AfterBatch: func(batch int, rows int64) error {
					batches = append(batches, rows)
					if batch == 1 {
						// the first batch took a minute
						now = now.Add(time.Minute)
					}
					return nil
				},
				Sleep: func(ctx context.Context, d time.Duration) error {
					pauses = append(pauses, d)
					state, snapshot, transaction, err := testExporterSession(ctx, pid)
					if err != nil {
						return err
					}
					if state != "idle" || snapshot || transaction {
						return fmt.Errorf("the paused exporter is %q, holding a snapshot %t, in a transaction %t", state, snapshot, transaction)
					}
					now = now.Add(d)
					return nil
				},
			}
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, pauses, []time.Duration{10 * time.Minute})
		// three rows, the pause, one row at half the size, then the batches
		// grow again
		connect.AssertEqual(t, batches, []int64{3, 1, 2})
		connect.AssertEqual(t, manifest.Rows, int64(6))
	})
}

// The export starts no batch at or past its deadline: it stops at the batch
// boundary and keeps the batch it read as a part, recorded in the export's
// progress file, for the next run to read on from. No manifest is written, so
// nothing of the week is verified or registered. A pause that would run past
// the deadline stops it too. Until 2026-12-21 a stop kept no file, and the
// next run read the week from its first batch again.
func TestProviderUsageArchiveExportStopsAtItsDeadline(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		leaf := testExportBatchWeek(t, ctx)
		for _, slow := range []bool{false, true} {
			now := time.Date(2026, 12, 1, 1, 30, 0, 0, time.UTC)
			deadline := now.Add(3 * time.Hour)
			dir := t.TempDir()
			batches := 0
			bounds := testExportBatchSettings(2)
			// three hours of one batch are slow only when the test says so
			bounds.Slow = 24 * time.Hour
			_, err := testExportBatchedWeek(ctx, leaf, func(pid uint32) *usagearchive.ExportSettings {
				return &usagearchive.ExportSettings{
					Dir:      dir,
					Host:     "test",
					Clock:    func() time.Time { return now },
					Batch:    bounds,
					Deadline: deadline,
					AfterBatch: func(batch int, rows int64) error {
						batches++
						if slow {
							// a slow batch a minute before the deadline:
							// its pause would pass it
							bounds.Slow = 30 * time.Second
							now = deadline.Add(-2 * time.Minute)
							return nil
						}
						now = deadline
						return nil
					},
					Sleep: func(ctx context.Context, d time.Duration) error {
						return fmt.Errorf("paused %s past the deadline", d)
					},
				}
			})
			var stopped *usagearchive.ExportStopped
			if !errors.Is(err, usagearchive.ErrExportDeadline) || !errors.As(err, &stopped) {
				t.Fatalf("slow %t: the export did not stop at its deadline: %v", slow, err)
			}
			connect.AssertEqual(t, batches, 1)
			connect.AssertEqual(t, stopped.PartsThisRun, 1)
			connect.AssertEqual(t, stopped.Rows, int64(2))
			entries, err := os.ReadDir(dir)
			connect.AssertEqual(t, err, nil)
			names := []string{}
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			if len(names) != 2 || !strings.HasSuffix(names[0], ".part000001.copy.zst") || !strings.HasSuffix(names[1], ".progress.json") {
				t.Fatalf("slow %t: the stopped export kept %v", slow, names)
			}
			manifests, err := usagearchive.ListManifests(dir)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, len(manifests), 0)
		}
	})
}

// The drop fence's digest of a week reads it in batches, each in a snapshot
// of its own, and a pass that stops between batches is continued by the next:
// one statement over the week of 2026-10-26 (525M rows) would hold Main's
// vacuum horizon for about 25 minutes, past the fence's 20-minute bound. The
// batches' sums equal the digest of one snapshot; a row archived into a batch
// already read leaves the sum short of the leaf's count, which keeps the week.
func TestProviderUsageArchiveDropDigestReadsInBatches(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		leaf := testExportBatchWeek(t, ctx)
		week := providerUsageArchivePartitionFamily.RangeAt(NowUtc().Add(-20 * testArchiveWeek))
		lower, upper := ContractIdFloor(week.Lower).String(), ContractIdFloor(week.Upper).String()
		settings := DefaultProviderUsageArchiveExportSettings()
		settings.DigestBatchRows = 2
		read := newProviderUsageArchiveLeafDigest(leaf, lower, upper)
		pass := func() bool {
			var done bool
			var err error
			MaintenanceDb(ctx, func(conn PgConn) {
				// one batch a pass
				done, err = read.advance(ctx, conn, settings, func() bool { return true })
			})
			connect.AssertEqual(t, err, nil)
			return done
		}
		connect.AssertEqual(t, pass(), false)
		connect.AssertEqual(t, read.rows, int64(2))
		connect.AssertEqual(t, pass(), false)
		connect.AssertEqual(t, read.rows, int64(4))
		connect.AssertEqual(t, pass(), true)
		connect.AssertEqual(t, read.batches, int64(3))
		rows, digest, err := testOneStatementDigest(ctx, leaf)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, read.rows, rows)
		connect.AssertEqual(t, read.digest.String(), digest)

		// a row archived behind a read in progress is not in its sum
		read = newProviderUsageArchiveLeafDigest(leaf, lower, upper)
		connect.AssertEqual(t, pass(), false)
		testExportArchiveContract(t, ctx, week.Lower.Add(30*time.Minute), &week.Lower, testArchiveUsage(9))
		for !pass() {
		}
		rows, _, err = testOneStatementDigest(ctx, leaf)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, rows, int64(7))
		connect.AssertEqual(t, read.rows, int64(6))
	})
}

// One node of a plan as EXPLAIN (ANALYZE, FORMAT JSON) prints it, with the
// nodes under it.
type testPlanNode struct {
	NodeType           string         `json:"Node Type"`
	ParentRelationship string         `json:"Parent Relationship"`
	RelationName       string         `json:"Relation Name"`
	SortKey            []string       `json:"Sort Key"`
	ActualRows         float64        `json:"Actual Rows"`
	ActualLoops        float64        `json:"Actual Loops"`
	Plans              []testPlanNode `json:"Plans"`
}

// Visits the node and every node under it, depth first, with whether the
// node runs inside an InitPlan.
func (self testPlanNode) walk(initPlan bool, visit func(node testPlanNode, initPlan bool)) {
	initPlan = initPlan || self.ParentRelationship == "InitPlan"
	visit(self, initPlan)
	for _, child := range self.Plans {
		child.walk(initPlan, visit)
	}
}

// The root cause of the export that read 2M rows in 126 s on 2026-12-02 and
// left every later run unable to finish a week: BatchNextSql selected
// contract_id::text, an output column that keeps the name contract_id, and a
// bare ORDER BY name binds to an output column before an input column. So
// ORDER BY contract_id sorted by the text, which no index gives, and each
// batch's boundary scanned and sorted the whole rest of the week: on Main a
// parallel scan of 203M to 525M rows at a planner cost of 9.2M to 23.4M,
// where the key's index costs 56k. The batch's figures sorted the batch's
// rows twice the same way for its first and last id, and the drop fence's
// digest reads its batches' bounds with the same statement. Over the six rows
// of a week, the boundary two rows on reads the three rows up to it from the
// key's index, each end of the batch's figures reads one row, and no plan
// sorts.
func TestProviderUsageArchiveBatchStatementsReadOnlyTheBatch(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		leaf := testExportBatchWeek(t, ctx)
		week := providerUsageArchivePartitionFamily.RangeAt(NowUtc().Add(-20 * testArchiveWeek))
		lower, upper := ContractIdFloor(week.Lower).String(), ContractIdFloor(week.Upper).String()
		table := "public." + quoteIdentifier(leaf)
		var err error
		MaintenanceDb(ctx, func(conn PgConn) {
			_, err = conn.Exec(ctx, "ANALYZE "+table)
		})
		connect.AssertEqual(t, err, nil)
		// runs the statement under EXPLAIN ANALYZE where the plan alone
		// decides: with no sequential, bitmap or parallel scan, the key's index
		// is the one way to the leaf's rows, and a statement that wants them in
		// another order than the index's must sort them
		explain := func(sql string, args ...any) testPlanNode {
			var output []byte
			var explainErr error
			MaintenanceDb(ctx, func(conn PgConn) {
				tx, err := conn.Begin(ctx)
				if err != nil {
					explainErr = err
					return
				}
				defer tx.Rollback(ctx)
				for _, setting := range []string{
					`SET LOCAL enable_seqscan = off`,
					`SET LOCAL enable_bitmapscan = off`,
					`SET LOCAL max_parallel_workers_per_gather = 0`,
					`SET LOCAL jit = off`,
				} {
					if _, err := tx.Exec(ctx, setting); err != nil {
						explainErr = err
						return
					}
				}
				explainErr = tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+sql, args...).Scan(&output)
			})
			connect.AssertEqual(t, explainErr, nil)
			var explained []struct {
				Plan testPlanNode `json:"Plan"`
			}
			connect.AssertEqual(t, json.Unmarshal(output, &explained), nil)
			connect.AssertEqual(t, len(explained), 1)
			return explained[0].Plan
		}

		// the boundary of a batch of two rows from the week's lower bound
		scans := 0
		explain(usagearchive.BatchNextSql(table, lower), 2).walk(false, func(node testPlanNode, initPlan bool) {
			if strings.Contains(node.NodeType, "Sort") {
				t.Errorf("the batch boundary sorts the week's rows by %v", node.SortKey)
			}
			if node.RelationName == leaf {
				scans++
				if read := node.ActualRows * node.ActualLoops; 3 < read {
					t.Errorf("the batch boundary's %s read %v rows of the week, not the 3 up to the boundary", node.NodeType, read)
				}
			}
		})
		connect.AssertEqual(t, scans, 1)

		// the figures of a batch of the whole week: the aggregate reads the
		// batch's rows, and each end of the batch one row
		ends := 0
		explain(usagearchive.StatsRangeSql(table, lower, upper)).walk(false, func(node testPlanNode, initPlan bool) {
			if strings.Contains(node.NodeType, "Sort") {
				t.Errorf("the batch's figures sort the batch's rows by %v", node.SortKey)
			}
			if node.RelationName == leaf && initPlan {
				ends++
				if read := node.ActualRows * node.ActualLoops; 1 < read {
					t.Errorf("the batch's figures read %v rows of the week for one end of the batch", read)
				}
			}
		})
		connect.AssertEqual(t, ends, 2)
	})
}
