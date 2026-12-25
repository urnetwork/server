// Where a close evidence row retention pass starts, without a database or
// Redis (incident 2026-11-30).
package server

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// A new pass starts at the low water the last pass left, whatever the day.
// Until 2026-12-01 the day's first pass started from the first key instead,
// to take the evidence of contracts that were unresolved when a pass read
// them; on 2026-11-30 the index's first keys were the entries of rows deleted
// days before and not yet vacuumed away, so that pass's first batch ran into
// its statement timeout run after run and nothing was deleted for hours.
// Only the retention's first pass, a cursor without a low water, starts from
// the first key.
func TestCloseEvidenceRemovalStartsEveryPassAtItsLowWater(t *testing.T) {
	ctx := context.Background()
	now := NowUtc()
	const day = 24 * time.Hour
	settings := DefaultCloseEvidenceRetentionSettings()
	soon := time.Now().Add(time.Minute)
	today := now.UTC().Format(time.DateOnly)
	lowWater := ContractIdFloor(now.Add(-8 * day))

	for _, fullPassDay := range []string{
		today,
		now.Add(-day).UTC().Format(time.DateOnly),
		now.Add(-6 * day).UTC().Format(time.DateOnly),
		"",
	} {
		steps := &testCloseEvidenceSteps{
			targets:   []string{closeEvidenceTable},
			retention: CloseEvidenceRetentionWindow,
			brakes:    []testCloseEvidenceBrake{testCloseEvidenceBrakeOn(5000)},
		}
		report, cursor, _ := steps.run(ctx, now, CloseEvidenceRemovalCursor{LowWater: &lowWater, FullPassDay: fullPassDay}, soon, settings)
		if report.FullPass || len(steps.batchArgs) == 0 || steps.batchArgs[0].after != closeEvidenceKeyBefore(&lowWater) {
			var after closeEvidenceKey
			if 0 < len(steps.batchArgs) {
				after = steps.batchArgs[0].after
			}
			t.Fatalf(
				"the pass after one that left its low water (last pass from the first key on %q) started after contract %s, full pass %t; want after the low water %s",
				fullPassDay,
				after.contractId,
				report.FullPass,
				lowWater,
			)
		}
		connect.AssertEqual(t, cursor.FullPassDay, fullPassDay)
	}

	// the retention's first pass has no low water to start at
	steps := &testCloseEvidenceSteps{
		targets:   []string{closeEvidenceTable},
		retention: CloseEvidenceRetentionWindow,
		brakes:    []testCloseEvidenceBrake{testCloseEvidenceBrakeOn(5000)},
	}
	report, cursor, _ := steps.run(ctx, now, CloseEvidenceRemovalCursor{}, soon, settings)
	connect.AssertEqual(t, report.FullPass, true)
	connect.AssertEqual(t, steps.batchArgs[0].after, closeEvidenceKey{})
	connect.AssertEqual(t, cursor.FullPassDay, today)
}
