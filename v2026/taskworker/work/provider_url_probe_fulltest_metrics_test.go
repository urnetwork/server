package work

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/qualityprobe/speedtest"
)

// An acknowledged turn's full test is counted once, by the claim's country and
// the file's site, with its speed and bytes; a turn without one, and a turn the
// ingest refused, count nothing.
func TestUrlProbeFullTestMetrics(t *testing.T) {
	const host = "files.synthetic.example"
	read := func() [9]float64 {
		speeds, _ := urlProbePerformanceTestFleet(t, urlProbeDownloadBytesPerSecond.WithLabelValues(host).(prometheus.Histogram))
		return [9]float64{
			testutil.ToFloat64(urlProbeFullTestsTotal.WithLabelValues("download", "de", "measured")),
			testutil.ToFloat64(urlProbeFullTestsTotal.WithLabelValues("download", "de", "failed")),
			testutil.ToFloat64(urlProbeFullTestsTotal.WithLabelValues("speed_test", "de", "late")),
			testutil.ToFloat64(urlProbeDownloadsBySiteTotal.WithLabelValues(host, "measured")),
			testutil.ToFloat64(urlProbeDownloadsBySiteTotal.WithLabelValues(host, "failed")),
			testutil.ToFloat64(urlProbeDownloadBytesTotal),
			float64(speeds),
			testutil.ToFloat64(urlProbeFullTestsNotTestedTotal.WithLabelValues("download", "stalled")),
			testutil.ToFloat64(urlProbeFullTestsNotTestedTotal.WithLabelValues("speed_test", "no_time")),
		}
	}
	turn := func(outcome download.Outcome, byteCount int64, bytesPerSecond float64) *egresshealth.UrlProbeFullTestEvidence {
		return &egresshealth.UrlProbeFullTestEvidence{
			Download:  egresshealth.UrlProbeDownloadEvidenceOf(host, download.Sample{Outcome: outcome, ByteCount: byteCount, BytesPerSecond: bytesPerSecond}),
			SpeedTest: egresshealth.UrlProbeSpeedTestEvidence{Outcome: speedtest.OutcomeLate, ConnectMillis: 3100, PingMillis: 90},
		}
	}
	for _, c := range []struct {
		name     string
		fullTest *egresshealth.UrlProbeFullTestEvidence
		refused  bool
		want     [9]float64
	}{
		{name: "unmarked"},
		{name: "refused", fullTest: turn(download.OutcomeMeasured, 1<<20, 1_500_000), refused: true},
		{name: "failed", fullTest: turn(download.OutcomeFailed, 4096, 0), want: [9]float64{0, 1, 1, 0, 1, 4096, 0, 0, 0}},
		{name: "measured", fullTest: turn(download.OutcomeMeasured, 1<<20, 1_500_000), want: [9]float64{1, 0, 1, 1, 0, 1 << 20, 1, 0, 0}},
		{name: "not tested", fullTest: &egresshealth.UrlProbeFullTestEvidence{
			Download:  egresshealth.UrlProbeDownloadEvidence{Outcome: download.OutcomeNotTested, Reason: egresshealth.UrlProbeNotTestedStalled, Host: host},
			SpeedTest: egresshealth.UrlProbeSpeedTestEvidence{Outcome: speedtest.OutcomeNotTested, Reason: egresshealth.UrlProbeNotTestedNoTime},
		}, want: [9]float64{0, 0, 0, 0, 0, 0, 0, 1, 1}},
	} {
		run := udpCountryTestRun(t, "de", udpCountryTestSilentLeg())
		run.UrlProbeEvidence.FullTest = c.fullTest
		var ingest egressProbeIngest = &testH3AckIngest{}
		if c.refused {
			ingest = &udpCountryTestRefusingIngest{}
		}
		before := read()
		ctx := withProviderEgressClaimCountry(context.Background(), "synthetic-provider", "de")
		err := newEgressProbeMetricsReporter(ingest, nil).submitEgressHealthScored(ctx, "synthetic-provider", run, run)
		if (err != nil) != c.refused {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := read()
		for i := range got {
			got[i] -= before[i]
		}
		if got != c.want {
			t.Errorf("%s: counted %v, want %v", c.name, got, c.want)
		}
	}
}

func TestUrlProbeDownloadMetricsCanBePushed(t *testing.T) {
	const site = "push-test.example"
	urlProbeDownloadsBySiteTotal.WithLabelValues(site, "measured").Inc()
	urlProbeDownloadBytesPerSecond.WithLabelValues(site).Observe(125_000)
	t.Cleanup(func() {
		urlProbeDownloadsBySiteTotal.DeleteLabelValues(site, "measured")
		urlProbeDownloadBytesPerSecond.DeleteLabelValues(site)
	})
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(urlProbeDownloadsBySiteTotal, urlProbeDownloadBytesPerSecond)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	pusher := push.New(receiver.URL, "taskworker").Gatherer(registry)
	for _, label := range server.StatsPushReservedLabelNames() {
		if label != "job" {
			pusher.Grouping(label, "test")
		}
	}
	if err := pusher.Push(); err != nil {
		t.Fatal(err)
	}
}
