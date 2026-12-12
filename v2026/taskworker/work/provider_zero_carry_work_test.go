package work

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A run exports when it ran and what is in force, carries its place in the
// pass on, and a run that finds no connected provider completes the pass. A
// country whose last verdict cleared leaves the gauge.
func TestJudgeProviderZeroCarryExportsTheRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// a country left over from an earlier run
		providerZeroCarryProviders.WithLabelValues("kz").Set(14)

		now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
		cursor := server.NewId()
		result := judgeProviderZeroCarry(ctx, now, &JudgeProviderZeroCarryArgs{Cursor: cursor}, model.DefaultProviderZeroCarrySettings())
		if !result.PassComplete || result.Cursor != (server.Id{}) || result.Created != 0 || result.Verdicts != 0 {
			t.Fatalf("a run over no provider reported %+v", result)
		}
		if got := testutil.ToFloat64(providerZeroCarryJudgeLastRunTimestamp); got != float64(now.Unix()) {
			t.Fatalf("the last run timestamp is %v", got)
		}
		if got := testutil.ToFloat64(providerZeroCarryJudgeLastPassTimestamp); got != float64(now.Unix()) {
			t.Fatalf("the last pass timestamp is %v", got)
		}
		if got := testutil.CollectAndCount(providerZeroCarryProviders); got != 0 {
			t.Fatalf("the providers gauge kept %d countries no verdict holds", got)
		}
		if got := testutil.ToFloat64(providerZeroCarryVerdicts); got != 0 {
			t.Fatalf("the verdicts gauge is %v", got)
		}
	})
}

// Each candidate read again is one outcome: a verdict, or kept for one
// reason. A provider too busy to confirm is kept, never counted a verdict.
func TestProviderZeroCarryConfirmationsCountEachOutcome(t *testing.T) {
	before := map[string]float64{}
	for _, outcome := range providerZeroCarryConfirmationOutcomes {
		before[outcome] = testutil.ToFloat64(providerZeroCarryConfirmationsTotal.WithLabelValues(outcome))
	}
	countProviderZeroCarryConfirmations(&model.ProviderZeroCarryJudgement{
		ConfirmedCount:        10,
		KeptOlderCarriedCount: 1,
		KeptCappedCount:       2,
		KeptIdleCount:         3,
	})
	want := map[string]float64{"verdict": 4, "older_carried": 1, "capped": 2, "idle": 3}
	if len(providerZeroCarryConfirmationOutcomes) != len(want) {
		t.Fatalf("the outcomes are %v", providerZeroCarryConfirmationOutcomes)
	}
	for _, outcome := range providerZeroCarryConfirmationOutcomes {
		if got := testutil.ToFloat64(providerZeroCarryConfirmationsTotal.WithLabelValues(outcome)) - before[outcome]; got != want[outcome] {
			t.Errorf("%s counted %v, want %v", outcome, got, want[outcome])
		}
	}
}

// Each whole-day check is counted once by its outcome, deferred included,
// and every outcome is exported from the start.
func TestProviderZeroCarryWholeDayChecksCountEachOutcome(t *testing.T) {
	before := map[string]float64{}
	for _, outcome := range model.ProviderZeroCarryWholeDayOutcomes {
		before[outcome] = testutil.ToFloat64(providerZeroCarryWholeDayChecksTotal.WithLabelValues(outcome))
	}
	want := map[string]int{
		model.ProviderZeroCarryWholeDayVerdict:      5,
		model.ProviderZeroCarryWholeDayOlderCarried: 1,
		model.ProviderZeroCarryWholeDayIdle:         0,
		model.ProviderZeroCarryWholeDayCapped:       2,
		model.ProviderZeroCarryWholeDayTimeout:      3,
		model.ProviderZeroCarryWholeDayDeferred:     4,
	}
	countProviderZeroCarryWholeDayChecks(&model.ProviderZeroCarryJudgement{KeptCappedCount: 15, WholeDayCounts: want})
	for _, outcome := range model.ProviderZeroCarryWholeDayOutcomes {
		if got := testutil.ToFloat64(providerZeroCarryWholeDayChecksTotal.WithLabelValues(outcome)) - before[outcome]; got != float64(want[outcome]) {
			t.Errorf("%s counted %v, want %v", outcome, got, want[outcome])
		}
	}
	if got := testutil.CollectAndCount(providerZeroCarryWholeDayChecksTotal); got != len(model.ProviderZeroCarryWholeDayOutcomes) {
		t.Fatalf("the whole-day checks counter exports %d outcomes", got)
	}
}

// A run's whole-day checks at the statement timeout fit inside the run's
// bound, with room for its page and confirming reads.
func TestProviderZeroCarryWholeDayChecksFitTheRun(t *testing.T) {
	settings := model.DefaultProviderZeroCarrySettings()
	if checks := time.Duration(settings.WholeDayCheckLimit) * settings.StatementTimeout; providerZeroCarryJudgeMaxTime/2 < checks {
		t.Fatalf("%d whole-day checks may take %s of a run's %s", settings.WholeDayCheckLimit, checks, providerZeroCarryJudgeMaxTime)
	}
}
