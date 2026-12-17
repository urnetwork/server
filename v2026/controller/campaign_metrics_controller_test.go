package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/urnetwork/server/v2026/model"
)

func TestCampaignMetricsFoldKeepsTheLargestGroupsAndSumsTheRest(t *testing.T) {
	rows := []*model.NetworkAcquisitionReportRow{
		{Channel: "web", UtmCampaign: "small", Signups: 1, Paid: 1},
		{Channel: "web", UtmCampaign: "big", Signups: 9, Paid: 2, ProUnpaid: 1},
		{Channel: "play", UtmCampaign: "mid", Signups: 5, ProUnpaid: 2},
		{Channel: "web", UtmCampaign: "tiny", Signups: 1, ProUnpaid: 1},
	}
	folded := campaignMetricsFold(rows, 2)
	if len(folded) != 3 || folded[0].UtmCampaign != "big" || folded[1].UtmCampaign != "mid" {
		t.Fatalf("top groups: %+v", folded)
	}
	other := folded[2]
	if other.UtmCampaign != campaignMetricsOther || other.Channel != campaignMetricsOther || other.Signups != 2 || other.Paid != 1 || other.ProUnpaid != 1 {
		t.Fatalf("other: %+v", other)
	}
	if got := campaignMetricsFold(rows, 10); len(got) != 4 {
		t.Fatalf("under the limit nothing folds: %d", len(got))
	}
	// the caller's slice is not reordered
	if rows[0].UtmCampaign != "small" {
		t.Fatal("fold reordered its input")
	}
}

func TestCampaignMetricsSeriesLabelEmptyValuesAndPublishOnce(t *testing.T) {
	rows := []*model.NetworkAcquisitionReportRow{
		{Channel: "web", UtmSource: "x", UtmMedium: "paid", UtmCampaign: "2026-12-w1", UtmContent: "free", Signups: 8},
		{Channel: "web", Signups: 44050, Paid: 149, ProUnpaid: 296},
	}
	series := campaignMetricsSeries(rows)
	if len(series) != 6 {
		t.Fatalf("series: %d", len(series))
	}
	seen := map[string]float64{}
	for _, metric := range series {
		out := &dto.Metric{}
		if err := metric.Write(out); err != nil {
			t.Fatal(err)
		}
		key := metric.Desc().String()
		for _, label := range out.GetLabel() {
			key += "," + label.GetName() + "=" + label.GetValue()
		}
		if _, ok := seen[key]; ok {
			t.Fatalf("duplicate series %s", key)
		}
		seen[key] = out.GetGauge().GetValue()
	}
	found := false
	for key, value := range seen {
		if value == 44050 {
			found = true
			for _, want := range []string{"source=(none)", "medium=(none)", "campaign=(none)", "content=(none)"} {
				if !strings.Contains(key, want) {
					t.Fatalf("empty values must read %s: %s", want, key)
				}
			}
		}
	}
	if !found {
		t.Fatal("missing the group without a campaign")
	}

	// a failed refresh keeps the series and counts the failure
	collector := &campaignMetricsCollector{}
	collector.set(rows, time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))
	collector.failed()
	registry := prometheus.NewRegistry()
	registry.MustRegister(collector)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]float64{}
	for _, family := range families {
		values[family.GetName()] += float64(len(family.GetMetric()))
		if family.GetName() == "urnetwork_campaign_refresh_failures" {
			values["failures"] = family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	if values["urnetwork_campaign_signups"] != 2 || values["failures"] != 1 || values["urnetwork_campaign_snapshot_timestamp_seconds"] != 1 {
		t.Fatalf("collected: %v", values)
	}
}
