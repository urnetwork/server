// A close evidence row retention run and its read of the installed guard,
// against PostgreSQL and Redis (incident 2026-11-30).
package server

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// A run whose read of the installed guard's body fails deletes nothing and
// leaves its pass where it stood, and the next run resumes the pass. The
// weekly drops keep ContractRetention when that read fails
// (closeEvidenceGuardFloor), and the row retention used to keep it too: its
// pass in progress, 11 days back, then lay above the 91-day bound, so the
// batch read nothing, the pass ended and its low water fell to that bound, as
// it did after a failed brake read on 2026-11-30.
func TestCloseEvidenceRetentionRunKeepsItsPassWhenItsGuardReadFailed(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := NowUtc()
		const day = 24 * time.Hour
		testRemoveCloseEvidenceRetentionControl(t)
		defer testRemoveCloseEvidenceRetentionControl(t)

		// a resolved contract minted 10 days ago: its report is due at the
		// evidence window, after the pass's key
		dueId := testContractIdAt(now.Add(-10 * day))
		testInsertContractRows(t, ctx, dueId, true)
		due := testCloseEvidenceReportAt(now.Add(-10*day), dueId, now.Add(-10*day))
		connect.AssertEqual(t, testInsertCloseEvidenceReport(ctx, due), true)
		present := func() bool {
			return testCloseEvidencePartitionOf(t, ctx, due) != ""
		}

		// a pass that started six days ago at a low water 43 days back and
		// stands at a contract 11 days back
		floor := ContractIdFloor(now.Add(-43 * day))
		at := closeEvidenceKey{contractId: ContractIdFloor(now.Add(-11 * day)), clientId: NewId(), reportId: NewId()}
		inProgress := CloseEvidenceRemovalCursor{
			PassFloor:   &floor,
			FullPassDay: now.Add(-6 * day).UTC().Format(time.DateOnly),
		}.at(closeEvidenceTable, at)

		// one run with the brake on, its guard read through readGuardBody
		run := func(readGuardBody func(context.Context, PgQuerier) (string, error)) (CloseEvidenceRemovalReport, CloseEvidenceRemovalCursor, bool) {
			removal := &closeEvidenceRemoval{
				settings: DefaultCloseEvidenceRetentionSettings(),
				steps:    closeEvidenceRemovalStore{readGuardBody: readGuardBody},
				pace:     newCloseEvidenceRetentionPace(),
				deadline: time.Now().Add(time.Minute),
			}
			return removal.run(WithCloseEvidenceRetentionControl(ctx), now, inProgress)
		}

		report, cursor, more := run(func(ctx context.Context, conn PgQuerier) (string, error) {
			return "", errors.New("the connection closed")
		})
		if report.Stop != CloseEvidenceRemovalStopError || report.Removed != 0 || more || !reflect.DeepEqual(cursor, inProgress) {
			t.Fatalf(
				"a run whose guard read failed: stop %s, retention %s, removed %d, more %t, cursor %s; want stop error, nothing removed, and the pass where it stood, %s",
				report.Stop,
				report.Retention,
				report.Removed,
				more,
				testCloseEvidenceCursorJson(cursor),
				testCloseEvidenceCursorJson(inProgress),
			)
		}
		connect.AssertEqual(t, present(), true)

		// the next run reads the guard and resumes the pass at its key
		report, cursor, _ = run(nil)
		connect.AssertEqual(t, report.Retention, CloseEvidenceRetentionWindow)
		connect.AssertEqual(t, report.FullPass, false)
		connect.AssertEqual(t, report.Removed, int64(1))
		connect.AssertEqual(t, present(), false)
		connect.AssertEqual(t, cursor.FullPassDay, inProgress.FullPassDay)
	})
}
