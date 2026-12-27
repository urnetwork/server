// A close evidence row retention run and its task's brake read, against
// PostgreSQL and Redis (incident 2026-11-30).
package server

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// Makes the brake unreadable as a hash, so a read of it fails.
func testSetCloseEvidenceRetentionControlUnreadable(t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	testCloseEvidenceNoError(t, RemoveCloseEvidenceRetentionControl(ctx))
	Redis(ctx, func(r RedisClient) {
		Raise(r.Set(ctx, closeEvidenceRetentionControlKey, "not a hash", 0).Err())
	})
}

func testCloseEvidenceCursorJson(cursor CloseEvidenceRemovalCursor) string {
	cursorJson, err := json.Marshal(cursor)
	if err != nil {
		return err.Error()
	}
	return string(cursorJson)
}

// A run takes its window from its task's read of the brake
// (WithCloseEvidenceRetentionControl), and reads the brake again before every
// batch. When the task's read failed, or found the brake off, the run deletes
// nothing and leaves its pass where it stood, even when the brake reads on
// again before the run's first batch, and the next run resumes the pass. On
// 2026-11-30 a task's read could not reach Redis, so its run kept 91 days
// while the read before its first batch found the brake on: the batch read
// past the pass's key, 11 days back, below the 91-day bound, which is
// nothing, so the pass ended, its low water fell to the 91-day bound, and
// every run after it started over from the first key and ran its first batch
// into the statement timeout.
func TestCloseEvidenceRetentionRunKeepsItsPassWhenItsBrakeReadFailed(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := NowUtc()
		const day = 24 * time.Hour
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

		for _, test := range []struct {
			read string
			set  func()
			stop string
		}{
			{
				read: "failed",
				set:  func() { testSetCloseEvidenceRetentionControlUnreadable(t) },
				stop: CloseEvidenceRemovalStopBrakeUnread,
			},
			{
				read: "found the brake off",
				set: func() {
					testSetCloseEvidenceRetentionControl(t, map[string]string{CloseEvidenceRetentionControlFieldMode: "off"})
				},
				stop: CloseEvidenceRemovalStopBrakeOff,
			},
		} {
			test.set()
			runCtx := WithCloseEvidenceRetentionControl(ctx)
			// before the run's first batch the brake reads on: absent, at its
			// default rate
			testRemoveCloseEvidenceRetentionControl(t)
			report, cursor, more := RemoveExpiredCloseEvidence(runCtx, now, inProgress, time.Now().Add(time.Minute))
			if report.Stop != test.stop || report.Removed != 0 || more || !reflect.DeepEqual(cursor, inProgress) {
				t.Fatalf(
					"a run whose task's brake read %s: stop %s, removed %d, more %t, cursor %s; want stop %s, nothing removed, and the pass where it stood, %s",
					test.read,
					report.Stop,
					report.Removed,
					more,
					testCloseEvidenceCursorJson(cursor),
					test.stop,
					testCloseEvidenceCursorJson(inProgress),
				)
			}
			connect.AssertEqual(t, present(), true)
		}

		// the next run reads the brake on and resumes the pass at its key
		report, cursor, _ := RemoveExpiredCloseEvidence(WithCloseEvidenceRetentionControl(ctx), now, inProgress, time.Now().Add(time.Minute))
		connect.AssertEqual(t, report.Retention, CloseEvidenceRetentionWindow)
		connect.AssertEqual(t, report.FullPass, false)
		connect.AssertEqual(t, report.Removed, int64(1))
		connect.AssertEqual(t, present(), false)
		connect.AssertEqual(t, cursor.FullPassDay, inProgress.FullPassDay)
	})
}
