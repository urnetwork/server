package controller

// The Embed partners dashboard (grafana/dashboards/embed-partners.json): how
// many Embed partners there are, and each one's users and data
// (model/network_embed_partner_stats.go defines the measures). Refreshed by
// the subscription snapshot task (SubscriptionMetricsSync) after its own
// snapshot and the campaigns', so it adds no task chain; a failed refresh
// keeps the previous generation, which the dashboard shows as stale, and never
// fails the subscription snapshot.
//
// The label set is bounded: one series per partner, labelled by its network
// id (the stable key the ops commands take) and its network name (partners are
// companies), for the PartnerSeriesLimit partners with the most users, and one
// "other" series for the rest. The totals cover every partner. Partners are
// few, and each one is enabled by the team. No installation, user or address
// enters Prometheus.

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
	// the label value of the series that folds the rest in
	embedPartnerMetricsOther = "other"
	// the name of a partner whose network row is gone
	embedPartnerMetricsNoName = "(none)"
	// the windows of the month totals, beside the rolling ones
	embedPartnerMetricsMonth         = "month"
	embedPartnerMetricsPreviousMonth = "previous_month"
	// the partner flags
	embedPartnerMetricsFlagEnabled = "enabled"
	embedPartnerMetricsFlagPack    = "pack"
	embedPartnerMetricsFlagPaying  = "paying"
	// the partner states
	embedPartnerMetricsStateEnabled  = "enabled"
	embedPartnerMetricsStateDisabled = "disabled"
)

type EmbedPartnerMetricsSettings struct {
	// The partners with their own series, the ones with the most users in
	// the longest window; the rest fold into one "other" series. Bounds the
	// label set.
	PartnerSeriesLimit int
	// The bound of one refresh, inside the subscription snapshot task's own
	// (subscriptionMetricsSyncMaxTime). A refresh that runs out fails and
	// keeps the previous generation.
	RefreshTimeout time.Duration
	Stats          *model.EmbedPartnerStatsSettings
}

func DefaultEmbedPartnerMetricsSettings() *EmbedPartnerMetricsSettings {
	return &EmbedPartnerMetricsSettings{
		// partners are enabled one by one; well above the count for years
		PartnerSeriesLimit: 200,
		// a few reads per partner, each bounded by the statement timeout
		RefreshTimeout: 2 * time.Minute,
		Stats:          model.DefaultEmbedPartnerStatsSettings(),
	}
}

var embedSnapshotTimestampDesc = prometheus.NewDesc(
	"urnetwork_embed_snapshot_timestamp_seconds",
	"Unix time of this taskworker's newest complete Embed partner snapshot; 0 while its refreshes have only failed.",
	nil,
	nil,
)

var embedRefreshFailuresDesc = prometheus.NewDesc(
	"urnetwork_embed_refresh_failures",
	"Embed partner refreshes in a row that failed; the previous snapshot stays published.",
	nil,
	nil,
)

var embedPartnersDesc = prometheus.NewDesc(
	"urnetwork_embed_partners",
	"Embed partners, networks that were ever Embed-enabled (network_embed), by state: enabled now, or disabled.",
	[]string{"state"},
	nil,
)

var embedActivePartnersDesc = prometheus.NewDesc(
	"urnetwork_embed_active_partners",
	"Enabled Embed partners with at least one installation that paid for a contract inside the rolling window.",
	[]string{"window"},
	nil,
)

var embedPayingPartnersDesc = prometheus.NewDesc(
	"urnetwork_embed_paying_partners",
	"Enabled Embed partners holding a paid balance that covers now (a Pro subscription or a data purchase). The Embed pack is a free grant and never counts.",
	nil,
	nil,
)

var embedRequestsDesc = prometheus.NewDesc(
	"urnetwork_embed_requests",
	"Self-serve Embed requests (embed_request) by status: pending, approved (offer not yet accepted), declined, accepted.",
	[]string{"status"},
	nil,
)

var embedBytesDesc = prometheus.NewDesc(
	"urnetwork_embed_bytes",
	"Billable bytes of every Embed partner: the rolling windows (24h, 7d, 30d), published only when every partner's window is known, and the current and previous UTC month.",
	[]string{"window"},
	nil,
)

var embedBytesUnknownPartnersDesc = prometheus.NewDesc(
	"urnetwork_embed_bytes_unknown_partners",
	"Embed partners whose bytes in the rolling window are not known yet: their usage history does not reach back to the window's start.",
	[]string{"window"},
	nil,
)

var embedPartnerInstallationsDesc = prometheus.NewDesc(
	"urnetwork_embed_partner_installations",
	"A partner's installations: what the Embed client allowance counts, its active top-level clients that are neither provider installs nor hosted proxies.",
	[]string{"network_id", "name"},
	nil,
)

var embedPartnerUsersDesc = prometheus.NewDesc(
	"urnetwork_embed_partner_users",
	"A partner's installations that paid for a contract inside the rolling window.",
	[]string{"network_id", "name", "window"},
	nil,
)

var embedPartnerBytesDesc = prometheus.NewDesc(
	"urnetwork_embed_partner_bytes",
	"A partner's billable bytes: the rolling windows (24h, 7d, 30d) when known, and the current and previous UTC month.",
	[]string{"network_id", "name", "window"},
	nil,
)

var embedPartnerFlagsDesc = prometheus.NewDesc(
	"urnetwork_embed_partner_flags",
	"A partner's flags, 1 or 0: enabled (Embed is on now), pack (an Embed monthly grant term covers now), paying (a paid balance covers now).",
	[]string{"network_id", "name", "flag"},
	nil,
)

var embedPartnerMetricsDescs = []*prometheus.Desc{
	embedSnapshotTimestampDesc,
	embedRefreshFailuresDesc,
	embedPartnersDesc,
	embedActivePartnersDesc,
	embedPayingPartnersDesc,
	embedRequestsDesc,
	embedBytesDesc,
	embedBytesUnknownPartnersDesc,
	embedPartnerInstallationsDesc,
	embedPartnerUsersDesc,
	embedPartnerBytesDesc,
	embedPartnerFlagsDesc,
}

// One immutable generation of samples, swapped whole.
type embedPartnerMetricsCollector struct {
	stateLock       sync.Mutex
	series          []prometheus.Metric
	refreshedAt     time.Time
	refreshFailures int64
}

var embedPartnerMetrics = &embedPartnerMetricsCollector{}

func init() {
	prometheus.MustRegister(embedPartnerMetrics)
}

func (self *embedPartnerMetricsCollector) Describe(descs chan<- *prometheus.Desc) {
	for _, desc := range embedPartnerMetricsDescs {
		descs <- desc
	}
}

// A process that never ran a refresh exports nothing: every service links the
// collector, and only the taskworker that runs the subscription snapshot
// refreshes it.
func (self *embedPartnerMetricsCollector) Collect(metrics chan<- prometheus.Metric) {
	var collected []prometheus.Metric
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.refreshedAt.IsZero() && self.refreshFailures == 0 {
			return
		}
		timestamp := 0.0
		if !self.refreshedAt.IsZero() {
			timestamp = float64(self.refreshedAt.Unix())
		}
		collected = append(
			[]prometheus.Metric{
				prometheus.MustNewConstMetric(embedSnapshotTimestampDesc, prometheus.GaugeValue, timestamp),
				prometheus.MustNewConstMetric(embedRefreshFailuresDesc, prometheus.GaugeValue, float64(self.refreshFailures)),
			},
			self.series...,
		)
	}()
	for _, metric := range collected {
		metrics <- metric
	}
}

// Publishes a complete generation.
func (self *embedPartnerMetricsCollector) set(stats *model.EmbedPartnerStats, settings *EmbedPartnerMetricsSettings, refreshedAt time.Time) {
	series := embedPartnerMetricsSeries(stats, settings)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.series = series
	self.refreshedAt = refreshedAt
	self.refreshFailures = 0
}

// Counts a failed refresh; the previous generation stays.
func (self *embedPartnerMetricsCollector) failed() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refreshFailures += 1
}

// The series of one generation: the totals over every partner, then one
// series set per partner up to the limit and one "other" set for the rest.
func embedPartnerMetricsSeries(stats *model.EmbedPartnerStats, settings *EmbedPartnerMetricsSettings) []prometheus.Metric {
	windows := model.EmbedPartnerStatsWindows()
	series := []prometheus.Metric{}
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		series = append(series, prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...))
	}

	enabledCount := 0
	payingCount := 0
	activeCounts := map[string]int{}
	for _, partner := range stats.Partners {
		if !partner.Enabled {
			continue
		}
		enabledCount += 1
		if partner.Paying {
			payingCount += 1
		}
		for _, window := range windows {
			if 0 < partner.WindowUsers[window.Name] {
				activeCounts[window.Name] += 1
			}
		}
	}
	gauge(embedPartnersDesc, float64(enabledCount), embedPartnerMetricsStateEnabled)
	gauge(embedPartnersDesc, float64(len(stats.Partners)-enabledCount), embedPartnerMetricsStateDisabled)
	gauge(embedPayingPartnersDesc, float64(payingCount))
	for _, window := range windows {
		gauge(embedActivePartnersDesc, float64(activeCounts[window.Name]), window.Name)
	}
	for _, status := range model.EmbedRequestStatuses() {
		gauge(embedRequestsDesc, float64(stats.RequestCounts[status]), status)
	}

	total := embedPartnerMetricsSum(stats.Partners)
	for _, window := range windows {
		unknown := 0
		for _, partner := range stats.Partners {
			if _, ok := partner.WindowByteCounts[window.Name]; !ok {
				unknown += 1
			}
		}
		gauge(embedBytesUnknownPartnersDesc, float64(unknown), window.Name)
		if byteCount, ok := total.WindowByteCounts[window.Name]; ok {
			gauge(embedBytesDesc, float64(byteCount), window.Name)
		}
	}
	gauge(embedBytesDesc, float64(total.MonthByteCount), embedPartnerMetricsMonth)
	gauge(embedBytesDesc, float64(total.PreviousMonthByteCount), embedPartnerMetricsPreviousMonth)

	listed, rest := embedPartnerMetricsFold(stats.Partners, settings.PartnerSeriesLimit)
	partnerSeries := func(partner *model.EmbedPartnerStat, networkId string, name string, flags bool) {
		gauge(embedPartnerInstallationsDesc, float64(partner.Installations), networkId, name)
		for _, window := range windows {
			gauge(embedPartnerUsersDesc, float64(partner.WindowUsers[window.Name]), networkId, name, window.Name)
			if byteCount, ok := partner.WindowByteCounts[window.Name]; ok {
				gauge(embedPartnerBytesDesc, float64(byteCount), networkId, name, window.Name)
			}
		}
		gauge(embedPartnerBytesDesc, float64(partner.MonthByteCount), networkId, name, embedPartnerMetricsMonth)
		gauge(embedPartnerBytesDesc, float64(partner.PreviousMonthByteCount), networkId, name, embedPartnerMetricsPreviousMonth)
		if flags {
			flag := func(value bool) float64 {
				if value {
					return 1
				}
				return 0
			}
			gauge(embedPartnerFlagsDesc, flag(partner.Enabled), networkId, name, embedPartnerMetricsFlagEnabled)
			gauge(embedPartnerFlagsDesc, flag(partner.Pack), networkId, name, embedPartnerMetricsFlagPack)
			gauge(embedPartnerFlagsDesc, flag(partner.Paying), networkId, name, embedPartnerMetricsFlagPaying)
		}
	}
	for _, partner := range listed {
		name := partner.NetworkName
		if name == "" {
			name = embedPartnerMetricsNoName
		}
		partnerSeries(partner, partner.NetworkId.String(), name, true)
	}
	if 0 < len(rest) {
		partnerSeries(embedPartnerMetricsSum(rest), embedPartnerMetricsOther, embedPartnerMetricsOther, false)
	}
	return series
}

// The partners with their own series, the limit with the most users in the
// longest window (then installations, then network id), and the rest. The
// caller's slice is not reordered.
func embedPartnerMetricsFold(partners []*model.EmbedPartnerStat, limit int) (listed []*model.EmbedPartnerStat, rest []*model.EmbedPartnerStat) {
	windows := model.EmbedPartnerStatsWindows()
	longest := windows[len(windows)-1].Name
	sorted := append([]*model.EmbedPartnerStat{}, partners...)
	sort.SliceStable(sorted, func(i, j int) bool {
		a := sorted[i]
		b := sorted[j]
		if a.WindowUsers[longest] != b.WindowUsers[longest] {
			return b.WindowUsers[longest] < a.WindowUsers[longest]
		}
		if a.Installations != b.Installations {
			return b.Installations < a.Installations
		}
		return a.NetworkId.String() < b.NetworkId.String()
	})
	limit = max(0, limit)
	if len(sorted) <= limit {
		return sorted, nil
	}
	return sorted[:limit:limit], sorted[limit:]
}

// The partners added together. A window's bytes are known only when every
// partner's are.
func embedPartnerMetricsSum(partners []*model.EmbedPartnerStat) *model.EmbedPartnerStat {
	windows := model.EmbedPartnerStatsWindows()
	sum := &model.EmbedPartnerStat{
		WindowUsers:      map[string]int64{},
		WindowByteCounts: map[string]model.ByteCount{},
	}
	for _, window := range windows {
		sum.WindowByteCounts[window.Name] = 0
	}
	for _, partner := range partners {
		sum.Installations += partner.Installations
		sum.MonthByteCount += partner.MonthByteCount
		sum.PreviousMonthByteCount += partner.PreviousMonthByteCount
		for _, window := range windows {
			sum.WindowUsers[window.Name] += partner.WindowUsers[window.Name]
			if byteCount, ok := partner.WindowByteCounts[window.Name]; ok {
				if _, known := sum.WindowByteCounts[window.Name]; known {
					sum.WindowByteCounts[window.Name] += byteCount
				}
			} else {
				delete(sum.WindowByteCounts, window.Name)
			}
		}
	}
	return sum
}

// Loads and publishes one Embed partner generation. A failure is logged and
// counted, never raised: the subscription snapshot that calls this has
// already been published.
func refreshEmbedPartnerMetrics(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[embed]partner stats refresh failed: %v\n", r)
			embedPartnerMetrics.failed()
		}
	}()
	settings := DefaultEmbedPartnerMetricsSettings()
	ctx, cancel := context.WithTimeout(ctx, settings.RefreshTimeout)
	defer cancel()
	now := time.Now().UTC()
	stats := model.LoadEmbedPartnerStats(ctx, now, settings.Stats)
	embedPartnerMetrics.set(stats, settings, now)
}
