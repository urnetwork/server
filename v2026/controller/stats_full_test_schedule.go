package controller

import (
	"context"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The full test's schedule (model/provider_url_probe_full_test_turns.go), as
// the URL lane last advanced it, for the provider quality probes dashboard
// (grafana/dashboards/egress-probes.json) and the warp alert rules. Every
// collector reads the same published status, so a reader takes the largest
// copy. Every label is a bounded enum.
var statsProviderFullTestStageGauge = newStatsGaugeVec(
	"provider_full_test_stage",
	"1 for the stage the provider full test schedule is in, 0 for the others",
	"stage",
)

var statsProviderFullTestStageStartGauge = newStatsGauge(
	"provider_full_test_stage_start_timestamp_seconds",
	"When the provider full test schedule entered its stage",
)

var statsProviderFullTestStopGauge = newStatsGaugeVec(
	"provider_full_test_stop",
	"1 for the reason the provider full test schedule asks no turn (offer, overdue, failures, day_limit), 0 for the others",
	"reason",
)

var statsProviderFullTestProvidersGauge = newStatsGaugeVec(
	"provider_full_test_providers",
	"Providers the full test's stage covers (all), and of those the ones whose last full test is within the target age (target_age), whose last figure is (target_age_figure; the other tested ones had only turns without one), whose last full test is within the stage's cadence (cadence), and missing (never)",
	"tested",
)

var statsProviderFullTestShareGauge = newStatsGauge(
	"provider_full_test_target_age_share",
	"Share of the providers the full test's stage covers whose last full test is within the target age of 8 hours",
)

var statsProviderFullTestOldestGauge = newStatsGauge(
	"provider_full_test_oldest_age_seconds",
	"Age of the oldest last full test among the tested providers the stage covers",
)

var statsProviderFullTestDayGauge = newStatsGaugeVec(
	"provider_full_test_day",
	"Full test downloads since the UTC day began (count), and the most the day may take (limit)",
	"kind",
)

var statsProviderFullTestUpdatedGauge = newStatsGauge(
	"provider_full_test_updated_timestamp_seconds",
	"When the URL lane last advanced the provider full test schedule",
)

func statsRefreshProviderFullTest(ctx context.Context) {
	status, ok, err := model.GetProviderFullTestStatus(ctx)
	if err != nil {
		glog.Warningf("[stats]full test schedule was not read: %s\n", err)
	}
	if err != nil || !ok {
		return
	}
	setStatsProviderFullTest(status, model.DefaultProviderFullTestSettings())
}

func setStatsProviderFullTest(status model.ProviderFullTestStatus, settings *model.ProviderFullTestSettings) {
	flag := func(on bool) float64 {
		if on {
			return 1
		}
		return 0
	}
	stages := []statsLabeledValue{}
	for _, stage := range settings.Stages {
		stages = append(stages, statsLabeledValue{labelValues: []string{stage.Name}, value: flag(stage.Name == status.StageName)})
	}
	stops := []statsLabeledValue{}
	for _, stop := range model.ProviderFullTestStops {
		stops = append(stops, statsLabeledValue{labelValues: []string{stop}, value: flag(stop == status.Stop)})
	}
	statsProviderFullTestStageGauge.replace(stages)
	statsProviderFullTestStageStartGauge.set(float64(status.StageStartTime.Unix()))
	statsProviderFullTestStopGauge.replace(stops)
	statsProviderFullTestProvidersGauge.replace([]statsLabeledValue{
		{labelValues: []string{"all"}, value: float64(status.ProviderCount)},
		{labelValues: []string{"target_age"}, value: float64(status.WithinTargetAge)},
		{labelValues: []string{"target_age_figure"}, value: float64(status.FigureWithinTargetAge)},
		{labelValues: []string{"cadence"}, value: float64(status.WithinCadence)},
		{labelValues: []string{"never"}, value: float64(status.NeverTestedCount)},
	})
	// no provider to test is a schedule that tests none
	statsProviderFullTestShareGauge.set(float64(status.WithinTargetAge) / float64(max(1, status.ProviderCount)))
	statsProviderFullTestOldestGauge.set(status.OldestTestAge.Seconds())
	statsProviderFullTestDayGauge.replace([]statsLabeledValue{
		{labelValues: []string{"count"}, value: float64(status.DayCount)},
		{labelValues: []string{"limit"}, value: float64(status.DayLimit)},
	})
	statsProviderFullTestUpdatedGauge.set(float64(status.UpdateTime.Unix()))
}
