package controller

// The campaigns dashboard (grafana/dashboards/campaigns.json): sign-ups and
// Pro per campaign code, the channel and utm_* values an ad or link brought
// (network_acquisition). Refreshed by the subscription snapshot task
// (SubscriptionMetricsSync) after its own snapshot, so it adds no task chain;
// a failed refresh keeps the previous generation, which the dashboard shows
// as stale, and never fails the subscription snapshot.
//
// The label set is bounded: the campaignMetricsLimit groups with the most
// sign-ups, and one "other" series for the rest. The values are the coarse
// allowlisted ones the server keeps (model/network_acquisition_model.go): no
// network, user or address enters Prometheus.

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026/model"
)

const (
	campaignMetricsLimit = 100
	// the label value of the series that folds the rest in
	campaignMetricsOther = "other"
	// the label value of an empty utm_* value: outside the values the server
	// keeps, so it never names a real one
	campaignMetricsNone = "(none)"
)

var campaignMetricsLabels = []string{"channel", "source", "medium", "campaign", "content"}

var campaignSnapshotTimestampDesc = prometheus.NewDesc(
	"urnetwork_campaign_snapshot_timestamp_seconds",
	"Unix time of the newest complete campaign snapshot; 0 before the first.",
	nil,
	nil,
)

var campaignRefreshFailuresDesc = prometheus.NewDesc(
	"urnetwork_campaign_refresh_failures",
	"Campaign refreshes in a row that failed; the previous snapshot stays published.",
	nil,
	nil,
)

var campaignSignupsDesc = prometheus.NewDesc(
	"urnetwork_campaign_signups",
	"Networks created with this channel and utm_* values (network_acquisition), all time.",
	campaignMetricsLabels,
	nil,
)

var campaignPaidDesc = prometheus.NewDesc(
	"urnetwork_campaign_paid_accounts",
	"Of the campaign's sign-ups, networks with a supporter window that earned revenue.",
	campaignMetricsLabels,
	nil,
)

var campaignProUnpaidDesc = prometheus.NewDesc(
	"urnetwork_campaign_pro_unpaid_accounts",
	"Of the campaign's sign-ups, networks with supporter windows but none that earned revenue (trial or free window).",
	campaignMetricsLabels,
	nil,
)

var campaignMetricsDescs = []*prometheus.Desc{
	campaignSnapshotTimestampDesc,
	campaignRefreshFailuresDesc,
	campaignSignupsDesc,
	campaignPaidDesc,
	campaignProUnpaidDesc,
}

// One immutable generation of samples, swapped whole.
type campaignMetricsCollector struct {
	stateLock       sync.Mutex
	series          []prometheus.Metric
	refreshedAt     time.Time
	refreshFailures int64
}

var campaignMetrics = &campaignMetricsCollector{}

func init() {
	prometheus.MustRegister(campaignMetrics)
}

func (self *campaignMetricsCollector) Describe(descs chan<- *prometheus.Desc) {
	for _, desc := range campaignMetricsDescs {
		descs <- desc
	}
}

func (self *campaignMetricsCollector) Collect(metrics chan<- prometheus.Metric) {
	var collected []prometheus.Metric
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		timestamp := 0.0
		if !self.refreshedAt.IsZero() {
			timestamp = float64(self.refreshedAt.Unix())
		}
		collected = append(
			[]prometheus.Metric{
				prometheus.MustNewConstMetric(campaignSnapshotTimestampDesc, prometheus.GaugeValue, timestamp),
				prometheus.MustNewConstMetric(campaignRefreshFailuresDesc, prometheus.GaugeValue, float64(self.refreshFailures)),
			},
			self.series...,
		)
	}()
	for _, metric := range collected {
		metrics <- metric
	}
}

// Publishes a complete generation.
func (self *campaignMetricsCollector) set(rows []*model.NetworkAcquisitionReportRow, refreshedAt time.Time) {
	series := campaignMetricsSeries(rows)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.series = series
	self.refreshedAt = refreshedAt
	self.refreshFailures = 0
}

// Counts a failed refresh; the previous generation stays.
func (self *campaignMetricsCollector) failed() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refreshFailures += 1
}

// The series of one generation, bounded.
func campaignMetricsSeries(rows []*model.NetworkAcquisitionReportRow) []prometheus.Metric {
	series := []prometheus.Metric{}
	for _, row := range campaignMetricsFold(rows, campaignMetricsLimit) {
		labels := []string{
			campaignMetricsLabel(row.Channel),
			campaignMetricsLabel(row.UtmSource),
			campaignMetricsLabel(row.UtmMedium),
			campaignMetricsLabel(row.UtmCampaign),
			campaignMetricsLabel(row.UtmContent),
		}
		series = append(
			series,
			prometheus.MustNewConstMetric(campaignSignupsDesc, prometheus.GaugeValue, float64(row.Signups), labels...),
			prometheus.MustNewConstMetric(campaignPaidDesc, prometheus.GaugeValue, float64(row.Paid), labels...),
			prometheus.MustNewConstMetric(campaignProUnpaidDesc, prometheus.GaugeValue, float64(row.ProUnpaid), labels...),
		)
	}
	return series
}

func campaignMetricsLabel(value string) string {
	if value == "" {
		return campaignMetricsNone
	}
	return value
}

// The limit groups with the most sign-ups, and one "other" group (every label
// "other") holding the rest when there is a rest.
func campaignMetricsFold(rows []*model.NetworkAcquisitionReportRow, limit int) []*model.NetworkAcquisitionReportRow {
	sorted := append([]*model.NetworkAcquisitionReportRow{}, rows...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[j].Signups < sorted[i].Signups
	})
	if len(sorted) <= limit {
		return sorted
	}
	other := &model.NetworkAcquisitionReportRow{
		Channel:     campaignMetricsOther,
		UtmSource:   campaignMetricsOther,
		UtmMedium:   campaignMetricsOther,
		UtmCampaign: campaignMetricsOther,
		UtmContent:  campaignMetricsOther,
	}
	for _, row := range sorted[limit:] {
		other.Signups += row.Signups
		other.Paid += row.Paid
		other.ProUnpaid += row.ProUnpaid
	}
	return append(sorted[:limit:limit], other)
}

// Loads and publishes one campaign generation. A failure is logged and
// counted, never raised: the subscription snapshot that calls this has
// already been published.
func refreshCampaignMetrics(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[campaign]refresh failed: %v\n", r)
			campaignMetrics.failed()
		}
	}()
	rows := model.NetworkAcquisitionReport(ctx, "")
	campaignMetrics.set(rows, time.Now().UTC())
}
