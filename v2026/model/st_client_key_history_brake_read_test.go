package model

// A key history retention run and its first read of the brake, against
// PostgreSQL (incident 2026-11-30, the close evidence retention's twin).

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A run reads the brake once for its horizon and again before every batch. A
// run whose first read fails deletes nothing, discovers nothing and leaves its
// cursor, even when the read before its first batch succeeds, and the next
// run resumes the pass. It used to run at the code's Retention (runHorizon of
// no brake) while that later read let its batches delete: with a Retention
// longer than the brake's horizon, the run read past the pass's cursor below
// the longer horizon, found a short page and ended the pass, so the next run
// started over at the oldest record. On 2026-11-30 the close evidence
// retention ended a pass the same way and stalled for hours.
func TestGoneStClientKeyHistoryRunStopsWhenItsFirstBrakeReadFails(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		const day = 24 * time.Hour
		dueId := server.NewId()
		insertGoneKeyHistoryTestRows(t, ctx, dueId, server.NewId())
		setGoneKeyHistoryTestDays(t, ctx, dueId, 9)
		now := goneKeyHistoryTestDbNow(t, ctx)

		// a code Retention longer than the brake's horizon, 7 days
		settings := DefaultStClientKeyHistoryRetentionSettings()
		settings.Retention = 30 * day
		reads := 0
		settings.readControl = func(ctx context.Context, settings *StClientKeyHistoryRetentionSettings) (*StClientKeyHistoryRetentionControl, error) {
			reads += 1
			if reads == 1 {
				return nil, errors.New("dial tcp: i/o timeout")
			}
			return NarrowStClientKeyHistoryRetentionControl(map[string]string{
				StClientKeyHistoryRetentionControlFieldMode:                "on",
				StClientKeyHistoryRetentionControlFieldMaxClientsPerSecond: "1000",
				StClientKeyHistoryRetentionControlFieldHorizonDays:         "7",
			}, settings), nil
		}

		// a delete pass that began ten minutes ago and stands at a record
		// gone 10 days ago, before the client gone 9 days
		passStartTime := now.Add(-10 * time.Minute)
		afterGoneTime := now.Add(-10 * day)
		afterClientId := server.NewId()
		cursor := StClientKeyHistoryRetentionCursor{
			DeleteAfterGoneTime:  &afterGoneTime,
			DeleteAfterClientId:  &afterClientId,
			DeletePassStartTime:  &passStartTime,
			DiscoverCompleteTime: &now,
		}

		report, next := RemoveGoneStClientKeyHistory(ctx, now, cursor, settings)
		if report.DeleteStop != StClientKeyHistoryRetentionStopBrakeUnread || report.RemovedClientCount != 0 || reads != 1 || !reflect.DeepEqual(next, cursor) {
			t.Fatalf(
				"a run whose first brake read failed: stop %s, removed %d, %d brake reads, cursor %+v; want brake_unread, nothing removed, one read, and the cursor as it was",
				report.DeleteStop,
				report.RemovedClientCount,
				reads,
				next,
			)
		}
		if rows := readGoneKeyHistoryTestRows(t, ctx, dueId); rows.history != 1 || rows.heads != 1 || !rows.gone {
			t.Fatalf("a run whose first brake read failed removed rows: %+v", rows)
		}

		// the next run reads the brake and resumes the pass at its cursor: the
		// client gone 9 days goes at the brake's 7 days
		report, _ = RemoveGoneStClientKeyHistory(ctx, now, cursor, settings)
		if report.Horizon != 7*day || report.RemovedClientCount != 1 || report.DeleteStop != StClientKeyHistoryRetentionStopDue {
			t.Fatalf("the next run: horizon %v, removed %d, stop %s; want 7 days, one client, due", report.Horizon, report.RemovedClientCount, report.DeleteStop)
		}
		if rows := readGoneKeyHistoryTestRows(t, ctx, dueId); rows != (goneKeyHistoryTestRows{}) {
			t.Fatalf("the client gone 9 days kept rows %+v", rows)
		}
	})
}
