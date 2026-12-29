package work

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// How a country check ended.
const (
	urlProbeCountryCheckOk          = "ok"
	urlProbeCountryCheckLaterLeg    = "later_leg"
	urlProbeCountryCheckFail        = "fail"
	urlProbeCountryCheckCertificate = "certificate"
)

var urlProbeCountryChecksTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "url_probe",
	Name:      "country_checks_total",
	Help:      "Country sites on probation that acknowledged URL turns loaded beside their own general load, by result (ok; later_leg, the site's IPv4 HTTPS leg passed and an HTTP/3 or IPv6 leg did not; certificate, a certificate on the way to the site did not authenticate; fail). None is a turn's outcome, a history row or a part of the rolling quota",
}, []string{"result"})

func init() {
	for _, result := range []string{urlProbeCountryCheckOk, urlProbeCountryCheckLaterLeg, urlProbeCountryCheckCertificate, urlProbeCountryCheckFail} {
		urlProbeCountryChecksTotal.WithLabelValues(result)
	}
	prometheus.MustRegister(urlProbeCountryChecksTotal)
}

// Counts an acknowledged turn's country check, and its site among the
// destinations' checks, where the site's own share of failures is read. It is
// left out of the checks by country, which count what providers are measured by.
func observeUrlProbeCountryCheck(result *egresshealth.Result) {
	if result == nil || !result.UrlProbeEvidence.HasCountryCheck() {
		return
	}
	check := result.UrlProbeEvidence.CountryCheck
	outcome, siteResult := urlProbeCountryCheckFail, "fail"
	switch {
	case check.TlsFailure:
		outcome = urlProbeCountryCheckCertificate
	case 0 < check.OkCount:
		outcome, siteResult = urlProbeCountryCheckOk, "ok"
	case check.HttpsOk():
		outcome = urlProbeCountryCheckLaterLeg
	}
	urlProbeCountryChecksTotal.WithLabelValues(outcome).Inc()
	destination := check.Evidence.Destination
	egressProbeHealthChecksTotal.WithLabelValues(destination.Name, string(destination.Class), siteResult).Inc()
}
