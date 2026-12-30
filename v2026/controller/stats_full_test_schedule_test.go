package controller

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

// The published schedule as the dashboard and the alert rule read it: one
// stage and at most one stop at 1, and the share within the target age over
// every provider of the stage, the never tested included.
func TestStatsProviderFullTest(t *testing.T) {
	settings := model.DefaultProviderFullTestSettings()
	start := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	status := model.ProviderFullTestStatus{
		Stage:                 1,
		StageName:             "offer_8h",
		StageStartTime:        start,
		PassStartTime:         start,
		Stop:                  model.ProviderFullTestStopOverdue,
		UpdateTime:            start.Add(time.Hour),
		ProviderCount:         200,
		WithinCadence:         190,
		WithinTargetAge:       180,
		NeverTestedCount:      4,
		FigureWithinTargetAge: 170,
		OldestTestAge:         9 * time.Hour,
		DayCount:              70,
		DayLimit:              750,
	}
	setStatsProviderFullTest(status, settings)
	for _, stage := range settings.Stages {
		want := 0.0
		if stage.Name == "offer_8h" {
			want = 1
		}
		connect.AssertEqual(t, testutil.ToFloat64(statsProviderFullTestStageGauge.gauge.WithLabelValues(stage.Name)), want)
	}
	for _, reason := range model.ProviderFullTestStops {
		want := 0.0
		if reason == model.ProviderFullTestStopOverdue {
			want = 1
		}
		connect.AssertEqual(t, testutil.ToFloat64(statsProviderFullTestStopGauge.gauge.WithLabelValues(reason)), want)
	}
	connect.AssertEqual(t, testutil.ToFloat64(statsProviderFullTestShareGauge.gauge), 0.9)
	connect.AssertEqual(t, testutil.ToFloat64(statsProviderFullTestProvidersGauge.gauge.WithLabelValues("never")), 4.0)
	connect.AssertEqual(t, testutil.ToFloat64(statsProviderFullTestProvidersGauge.gauge.WithLabelValues("target_age_figure")), 170.0)
	connect.AssertEqual(t, testutil.ToFloat64(statsProviderFullTestOldestGauge.gauge), 32400.0)
	connect.AssertEqual(t, testutil.ToFloat64(statsProviderFullTestStageStartGauge.gauge), float64(start.Unix()))
	connect.AssertEqual(t, testutil.ToFloat64(statsProviderFullTestDayGauge.gauge.WithLabelValues("limit")), 750.0)
}
