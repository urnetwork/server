// The full tests of URL turns the claim marked for one (fleetprobe
// url_fulltest.go): how each part ended, by the provider's country, and how
// the downloads went at each site.
package work

import (
	"fmt"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/qualityprobe/download"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

var urlProbeFullTestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_url_probe_full_tests_total",
	Help: "Acknowledged URL turns that made the full test beside a URL whose IPv4 HTTPS leg passed, by the part of it (test: download, a part of a public file; speed_test, the app's speed test at 198.18.0.0/15), the country of the provider's claim, and how the part ended. download: measured; failed, the provider's path did not carry it; refused_by_site; not_tested, the prober's own fault. speed_test: served, as the app would find it; late, answered only at the second try, which the app calls not supported; refused, no_answer or broken, the provider does not serve it; not_tested. No outcome of either changes the turn's result",
}, []string{"test", "country", "outcome"})

var urlProbeFullTestsNotTestedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_url_probe_full_tests_not_tested_total",
	Help: "The parts of full tests (test, as in urnetwork_url_probe_full_tests_total) that are not_tested, by why: no_file, the pool named no file, because the deployment has none or every site rests; no_time, the URL's loads left too little of the turn; turn_ended; path_gone, the tunnel was gone; stalled, the taskworker stood still; one_piece, the body came at once and gave no time to measure",
}, []string{"test", "reason"})

var urlProbeDownloadsBySiteTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_url_probe_downloads_by_site_total",
	Help: "The full tests' downloads by the site (site_host) of the file (qualityprobe.yml downloads) and how they ended. Each turn draws its site at random, so a site that fails or refuses more than the others is at fault itself",
}, []string{"site_host", "outcome"})

var urlProbeDownloadBytesPerSecond = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "urnetwork_url_probe_download_bytes_per_second",
	Help:    "The measured downloads' speed from the body's first byte to its last, by the site (site_host) of the file. Each turn draws its site at random, so a site whose middle is under the others' is slow itself",
	Buckets: []float64{125_000, 250_000, 500_000, 1_000_000, 2_000_000, 4_000_000, 8_000_000},
}, []string{"site_host"})

var urlProbeDownloadRoundTrips = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "urnetwork_url_probe_download_round_trips",
	Help:    "How many round trips of the same turn the measured downloads' whole part takes at their speed, by the length of a round trip, where it comes from (source: speed_test, the connect the provider answers itself; url, its URL's, which also holds the provider's own connect to the site) and the prober's download method. The part is small, so a fast path takes a few round trips whatever its speed, and only a longer one is slow",
	Buckets: []float64{1, 2, 3, 4, 5, 6, 7, 8, 10, 12, 15, 20, 30, 50, 100},
}, []string{"round_trip", "source", "method"})

var urlProbeDownloadBytesTotal = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_url_probe_download_bytes_total",
	Help: "Bytes of the full tests' downloads that were read, whatever their outcome",
})

func init() {
	prometheus.MustRegister(urlProbeFullTestsTotal, urlProbeFullTestsNotTestedTotal, urlProbeDownloadsBySiteTotal, urlProbeDownloadBytesPerSecond, urlProbeDownloadRoundTrips, urlProbeDownloadBytesTotal)
}

// Counts an acknowledged turn's full test, under country(), which is asked only
// when there is one.
func observeUrlProbeFullTest(result *egresshealth.Result, country func() string) {
	if result == nil || !result.UrlProbeEvidence.HasFullTest() {
		return
	}
	fullTest := result.UrlProbeEvidence.FullTest
	countryCode := country()
	urlProbeFullTestsTotal.WithLabelValues("download", countryCode, string(fullTest.Download.Outcome)).Inc()
	urlProbeFullTestsTotal.WithLabelValues("speed_test", countryCode, string(fullTest.SpeedTest.Outcome)).Inc()
	for test, reason := range map[string]string{"download": fullTest.Download.Reason, "speed_test": fullTest.SpeedTest.Reason} {
		if reason != "" {
			urlProbeFullTestsNotTestedTotal.WithLabelValues(test, reason).Inc()
		}
	}
	urlProbeDownloadBytesTotal.Add(float64(fullTest.Download.ByteCount))
	if fullTest.Download.Host != "" {
		urlProbeDownloadsBySiteTotal.WithLabelValues(fullTest.Download.Host, string(fullTest.Download.Outcome)).Inc()
	}
	if fullTest.Download.Outcome == download.OutcomeMeasured {
		urlProbeDownloadBytesPerSecond.WithLabelValues(fullTest.Download.Host).Observe(fullTest.Download.BitsPerSecond / 8)
		if roundTripMillis, source := result.UrlProbeEvidence.RoundTripMillis(); 1 <= roundTripMillis {
			urlProbeDownloadRoundTrips.WithLabelValues(urlProbeRoundTripLabel(roundTripMillis), source, strconv.Itoa(fullTest.Download.DownloadMethod())).
				Observe(fullTest.Download.PartMillis() / roundTripMillis)
		}
	}
}

func urlProbeRoundTripLabel(roundTripMillis float64) string {
	for _, limit := range []int{50, 100, 200, 300, 400} {
		if roundTripMillis < float64(limit) {
			return fmt.Sprintf("under_%d_ms", limit)
		}
	}
	return "from_400_ms"
}
