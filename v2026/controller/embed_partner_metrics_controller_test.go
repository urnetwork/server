package controller

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The series as "name{label=value,...}" keys, labels in name order.
func testingEmbedPartnerSeries(t *testing.T, metrics []prometheus.Metric) map[string]float64 {
	t.Helper()
	series := map[string]float64{}
	for _, metric := range metrics {
		out := &dto.Metric{}
		if err := metric.Write(out); err != nil {
			t.Fatal(err)
		}
		description := metric.Desc().String()
		name := strings.TrimSuffix(strings.SplitN(strings.TrimPrefix(description, `Desc{fqName: "`), `"`, 2)[0], `"`)
		labels := []string{}
		for _, label := range out.GetLabel() {
			labels = append(labels, label.GetName()+"="+label.GetValue())
		}
		sort.Strings(labels)
		key := name + "{" + strings.Join(labels, ",") + "}"
		if _, ok := series[key]; ok {
			t.Fatalf("duplicate series %s", key)
		}
		series[key] = out.GetGauge().GetValue()
	}
	return series
}

func testingEmbedPartner(name string, enabled bool, paying bool, installations int64, users30d int64, byteCounts map[string]model.ByteCount) *model.EmbedPartnerStat {
	return &model.EmbedPartnerStat{
		NetworkId:              server.NewId(),
		NetworkName:            name,
		Enabled:                enabled,
		Paying:                 paying,
		Installations:          installations,
		WindowUsers:            map[string]int64{"24h": users30d / 3, "7d": users30d / 2, "30d": users30d},
		MonthByteCount:         1000,
		PreviousMonthByteCount: 100,
		WindowByteCounts:       byteCounts,
	}
}

// The partners with the most users in the longest window keep their own
// series; the rest fold, and the caller's order stays.
func TestEmbedPartnerMetricsFoldKeepsThePartnersWithTheMostUsers(t *testing.T) {
	small := testingEmbedPartner("small", true, false, 50, 3, nil)
	big := testingEmbedPartner("big", true, false, 10, 90, nil)
	mid := testingEmbedPartner("mid", false, false, 70, 30, nil)
	partners := []*model.EmbedPartnerStat{small, big, mid}
	listed, rest := embedPartnerMetricsFold(partners, 2)
	if len(listed) != 2 || listed[0] != big || listed[1] != mid || len(rest) != 1 || rest[0] != small {
		t.Fatalf("listed %v rest %v", listed, rest)
	}
	if listed, rest := embedPartnerMetricsFold(partners, 10); len(listed) != 3 || len(rest) != 0 {
		t.Fatalf("under the limit nothing folds: %d %d", len(listed), len(rest))
	}
	if partners[0] != small {
		t.Fatal("fold reordered its input")
	}
}

// One generation: partner counts by state, the active and paying counts over
// enabled partners only, the requests, the byte totals published only for the
// windows every partner knows, one series set per listed partner with its
// flags, and an "other" set without flags whose window is known only when
// every folded partner's is.
func TestEmbedPartnerMetricsSeriesCountTotalsAndPartners(t *testing.T) {
	known := map[string]model.ByteCount{"24h": 10, "7d": 70, "30d": 300}
	partial := map[string]model.ByteCount{"24h": 5, "7d": 35}
	a := testingEmbedPartner("partner-a", true, true, 40, 30, known)
	b := testingEmbedPartner("partner-b", true, false, 20, 10, known)
	c := testingEmbedPartner("partner-c", false, true, 5, 3, partial)
	stats := &model.EmbedPartnerStats{
		Time: time.Date(2030, 4, 10, 12, 0, 0, 0, time.UTC),
		RequestCounts: map[string]int64{
			model.EmbedRequestPending:  4,
			model.EmbedRequestApproved: 1,
			model.EmbedRequestDeclined: 2,
			model.EmbedRequestAccepted: 0,
		},
		Partners: []*model.EmbedPartnerStat{a, b, c},
	}
	settings := DefaultEmbedPartnerMetricsSettings()
	settings.PartnerSeriesLimit = 2
	series := testingEmbedPartnerSeries(t, embedPartnerMetricsSeries(stats, settings))

	want := map[string]float64{
		"urnetwork_embed_partners{state=enabled}":                                 2,
		"urnetwork_embed_partners{state=disabled}":                                1,
		"urnetwork_embed_paying_partners{}":                                       1,
		"urnetwork_embed_active_partners{window=24h}":                             2,
		"urnetwork_embed_active_partners{window=7d}":                              2,
		"urnetwork_embed_active_partners{window=30d}":                             2,
		"urnetwork_embed_requests{status=pending}":                                4,
		"urnetwork_embed_requests{status=approved}":                               1,
		"urnetwork_embed_requests{status=declined}":                               2,
		"urnetwork_embed_requests{status=accepted}":                               0,
		"urnetwork_embed_bytes{window=24h}":                                       25,
		"urnetwork_embed_bytes{window=7d}":                                        175,
		"urnetwork_embed_bytes{window=month}":                                     3000,
		"urnetwork_embed_bytes{window=previous_month}":                            300,
		"urnetwork_embed_bytes_unknown_partners{window=24h}":                      0,
		"urnetwork_embed_bytes_unknown_partners{window=7d}":                       0,
		"urnetwork_embed_bytes_unknown_partners{window=30d}":                      1,
		"urnetwork_embed_partner_installations{name=other,network_id=other}":      5,
		"urnetwork_embed_partner_users{name=other,network_id=other,window=30d}":   3,
		"urnetwork_embed_partner_bytes{name=other,network_id=other,window=24h}":   5,
		"urnetwork_embed_partner_bytes{name=other,network_id=other,window=month}": 1000,
	}
	for key, value := range want {
		got, ok := series[key]
		if !ok {
			t.Errorf("missing %s", key)
		} else if got != value {
			t.Errorf("%s = %v, want %v", key, got, value)
		}
	}
	for _, absent := range []string{
		"urnetwork_embed_bytes{window=30d}",
		"urnetwork_embed_partner_bytes{name=other,network_id=other,window=30d}",
		"urnetwork_embed_partner_flags{flag=paying,name=other,network_id=other}",
	} {
		if _, ok := series[absent]; ok {
			t.Errorf("%s must not be published", absent)
		}
	}
	for _, partner := range []*model.EmbedPartnerStat{a, b} {
		labels := "name=" + partner.NetworkName + ",network_id=" + partner.NetworkId.String()
		for key, value := range map[string]float64{
			"urnetwork_embed_partner_installations{" + labels + "}":               float64(partner.Installations),
			"urnetwork_embed_partner_users{" + labels + ",window=30d}":            float64(partner.WindowUsers["30d"]),
			"urnetwork_embed_partner_bytes{" + labels + ",window=30d}":            300,
			"urnetwork_embed_partner_bytes{" + labels + ",window=previous_month}": 100,
			"urnetwork_embed_partner_flags{flag=enabled," + labels + "}":          1,
			"urnetwork_embed_partner_flags{flag=pack," + labels + "}":             0,
		} {
			if got, ok := series[key]; !ok || got != value {
				t.Errorf("%s = %v (%v), want %v", key, got, ok, value)
			}
		}
	}
	if got := series["urnetwork_embed_partner_flags{flag=paying,name=partner-a,network_id="+a.NetworkId.String()+"}"]; got != 1 {
		t.Errorf("partner a paying = %v", got)
	}
	// no partner name and no other identifier in any series but the partner
	// key and name labels
	for key := range series {
		if strings.Contains(key, "partner-c") || strings.Contains(key, c.NetworkId.String()) {
			t.Errorf("a folded partner keeps its own series: %s", key)
		}
	}

	// a process that never refreshed exports nothing; a failed refresh keeps
	// the generation and counts the failure
	collector := &embedPartnerMetricsCollector{}
	idle := make(chan prometheus.Metric, 10)
	collector.Collect(idle)
	close(idle)
	if 0 < len(idle) {
		t.Fatalf("a collector that never refreshed exported %d series", len(idle))
	}
	collector.set(stats, settings, stats.Time)
	collector.failed()
	collector.failed()
	collected := make(chan prometheus.Metric, 1000)
	collector.Collect(collected)
	close(collected)
	metrics := []prometheus.Metric{}
	for metric := range collected {
		metrics = append(metrics, metric)
	}
	collectedSeries := testingEmbedPartnerSeries(t, metrics)
	if collectedSeries["urnetwork_embed_refresh_failures{}"] != 2 ||
		collectedSeries["urnetwork_embed_snapshot_timestamp_seconds{}"] != float64(stats.Time.Unix()) ||
		collectedSeries["urnetwork_embed_partners{state=enabled}"] != 2 {
		t.Fatalf("collected %v", collectedSeries)
	}
}

// With no partner, the counts are zero and the byte totals of every window
// are known zeros, so the dashboard shows 0 rather than no data.
func TestEmbedPartnerMetricsSeriesWithoutPartnersPublishZeros(t *testing.T) {
	stats := &model.EmbedPartnerStats{
		Time:          time.Date(2030, 4, 10, 12, 0, 0, 0, time.UTC),
		RequestCounts: map[string]int64{},
		Partners:      []*model.EmbedPartnerStat{},
	}
	series := testingEmbedPartnerSeries(t, embedPartnerMetricsSeries(stats, DefaultEmbedPartnerMetricsSettings()))
	for _, key := range []string{
		"urnetwork_embed_partners{state=enabled}",
		"urnetwork_embed_active_partners{window=30d}",
		"urnetwork_embed_paying_partners{}",
		"urnetwork_embed_requests{status=pending}",
		"urnetwork_embed_bytes{window=24h}",
		"urnetwork_embed_bytes{window=30d}",
		"urnetwork_embed_bytes{window=month}",
		"urnetwork_embed_bytes_unknown_partners{window=30d}",
	} {
		if value, ok := series[key]; !ok || value != 0 {
			t.Errorf("%s = %v (%v), want 0", key, value, ok)
		}
	}
	for key := range series {
		if strings.HasPrefix(key, "urnetwork_embed_partner_") {
			t.Errorf("no partner, yet %s", key)
		}
	}
}

// The refresh the subscription snapshot runs reads the partners from the
// database and publishes a whole generation: an enabled partner, its
// installation and the fresh snapshot time.
func TestRefreshEmbedPartnerMetricsPublishesAGeneration(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "embed-metrics-refresh", server.NewId())
		if err := model.EnableNetworkEmbed(ctx, networkId, nil); err != nil {
			t.Fatal(err)
		}
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_client (client_id, network_id, active, contract_time) VALUES ($1, $2, true, $3)`,
				server.NewId(),
				networkId,
				now,
			))
		})
		previous := embedPartnerMetrics
		embedPartnerMetrics = &embedPartnerMetricsCollector{}
		defer func() {
			embedPartnerMetrics = previous
		}()

		refreshEmbedPartnerMetrics(ctx)

		collected := make(chan prometheus.Metric, 1000)
		embedPartnerMetrics.Collect(collected)
		close(collected)
		metrics := []prometheus.Metric{}
		for metric := range collected {
			metrics = append(metrics, metric)
		}
		series := map[string]float64{}
		for _, metric := range metrics {
			out := &dto.Metric{}
			if err := metric.Write(out); err != nil {
				t.Fatal(err)
			}
			description := metric.Desc().String()
			name := strings.SplitN(strings.TrimPrefix(description, `Desc{fqName: "`), `"`, 2)[0]
			labels := []string{}
			for _, label := range out.GetLabel() {
				labels = append(labels, label.GetName()+"="+label.GetValue())
			}
			sort.Strings(labels)
			series[name+"{"+strings.Join(labels, ",")+"}"] = out.GetGauge().GetValue()
		}
		labels := "name=embed-metrics-refresh,network_id=" + networkId.String()
		if series["urnetwork_embed_refresh_failures{}"] != 0 ||
			series["urnetwork_embed_snapshot_timestamp_seconds{}"] < float64(now.Unix()) ||
			series["urnetwork_embed_partners{state=enabled}"] != 1 ||
			series["urnetwork_embed_partner_installations{"+labels+"}"] != 1 ||
			series["urnetwork_embed_partner_users{"+labels+",window=24h}"] != 1 {
			t.Fatalf("series %v", series)
		}
	})
}
