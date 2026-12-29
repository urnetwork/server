package work

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// Each country check counts once by how it ended, a certificate failure apart from
// any other, and once among its own site's checks, never as the turn's outcome. A
// turn without one counts nothing.
func TestCountryCheckIsCountedByHowItEnded(t *testing.T) {
	site := egresshealth.Destination{Name: "country-check-metric-site", Class: egresshealth.ClassSite, Url: "https://country-check-metric.example/"}
	all := []string{urlProbeCountryCheckOk, urlProbeCountryCheckLaterLeg, urlProbeCountryCheckCertificate, urlProbeCountryCheckFail}
	for _, c := range []struct {
		check      *egresshealth.UrlProbeCountryCheckEvidence
		result     string
		siteResult string
	}{
		{check: &egresshealth.UrlProbeCountryCheckEvidence{OkCount: 1, TotalCount: 1, Evidence: &egresshealth.UrlProbeEvidence{Destination: site}}, result: urlProbeCountryCheckOk, siteResult: "ok"},
		{check: &egresshealth.UrlProbeCountryCheckEvidence{TotalCount: 1, Evidence: &egresshealth.UrlProbeEvidence{Destination: site, FailureStage: "dial_tcp"}}, result: urlProbeCountryCheckFail, siteResult: "fail"},
		{check: &egresshealth.UrlProbeCountryCheckEvidence{TotalCount: 1, TlsFailure: true, Evidence: &egresshealth.UrlProbeEvidence{Destination: site, FailureStage: "tls"}}, result: urlProbeCountryCheckCertificate, siteResult: "fail"},
		{},
	} {
		count := func(result string) float64 {
			return testutil.ToFloat64(urlProbeCountryChecksTotal.WithLabelValues(result))
		}
		siteCount := func(result string) float64 {
			return testutil.ToFloat64(egressProbeHealthChecksTotal.WithLabelValues(site.Name, string(site.Class), result))
		}
		before, siteBefore := map[string]float64{}, map[string]float64{"ok": siteCount("ok"), "fail": siteCount("fail")}
		for _, result := range all {
			before[result] = count(result)
		}
		observeUrlProbeCountryCheck(&egresshealth.Result{UrlProbeEvidence: &egresshealth.UrlProbeEvidence{CountryCheck: c.check}})
		for _, result := range all {
			want := map[bool]float64{true: 1}[result == c.result]
			if got := count(result) - before[result]; got != want {
				t.Errorf("a check that ended %q counted %v as %s, want %v", c.result, got, result, want)
			}
		}
		for result, value := range siteBefore {
			want := map[bool]float64{true: 1}[result == c.siteResult]
			if got := siteCount(result) - value; got != want {
				t.Errorf("a check that ended %q counted %v among its site's %s, want %v", c.result, got, result, want)
			}
		}
	}
}
