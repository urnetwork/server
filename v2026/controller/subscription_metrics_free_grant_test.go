package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

// The snapshot publishes the latest complete day of the daily free grant: its
// start, how long it took and its counts, a zero repair included. Before the
// first complete day there is no series, not a day in 1970.
func TestSubscriptionMetricsCollectorPublishesTheFreeGrantDay(t *testing.T) {
	refreshedAt := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	names := []string{
		"urnetwork_free_grant_complete_day_start_timestamp_seconds",
		"urnetwork_free_grant_complete_delay_seconds",
		"urnetwork_free_grant_networks",
	}
	collector := newSubscriptionMetricsCollector()
	collector.set(&model.SubscriptionMetricsSnapshot{}, refreshedAt)
	metricFamilies := gatherSubscriptionMetricFamilies(t, collector)
	for _, name := range names {
		if metricFamilies[name] != nil {
			t.Errorf("%s is published before the first complete day", name)
		}
	}

	startTime := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	completeTime := startTime.Add(15 * time.Minute)
	collector.set(&model.SubscriptionMetricsSnapshot{
		FreeGrantDay: &model.FreeGrantDay{
			StartTime:    startTime,
			GrantedCount: 41,
			CompleteTime: &completeTime,
		},
	}, refreshedAt)
	metricFamilies = gatherSubscriptionMetricFamilies(t, collector)
	for _, c := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{name: names[0], want: float64(startTime.Unix())},
		{name: names[1], want: 900},
		{name: names[2], labels: map[string]string{"result": "granted"}, want: 41},
		{name: names[2], labels: map[string]string{"result": "repaired"}, want: 0},
	} {
		if got := subscriptionMetricValue(t, metricFamilies, c.name, c.labels); got != c.want {
			t.Errorf("%s%v = %v, want %v", c.name, c.labels, got, c.want)
		}
	}
}
