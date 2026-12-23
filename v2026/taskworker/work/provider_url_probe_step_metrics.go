// The step each failed scored load of an acknowledged URL turn failed at. A
// URL load resolves its host through the provider (dns), connects (connect),
// shakes hands (tls), sends its request and waits for the answer's first byte
// (first_byte), and then reads and judges the answer (response); a load that
// passed its IPv4 HTTPS leg can still fail its HTTP/3 leg (h3) or an IPv6 leg
// (ipv6). Everything else -- a local socket, a request the prober itself
// refused or cut short, a stage a newer prober names -- is other.
//
// The loads are urnetwork_url_probe_outcomes_total's: the steps of one process
// sum to its error count. A fleet-wide break of one step shows as that step's
// share of the loads rising while the others hold. On 2026-12-02 from about
// 14:00Z the DNS step's share went from about half the loads to three
// quarters and the pass rate from about 0.45 to 0.14, and with no failure
// stage in any metric nothing alerted for three days; the stage was only in
// provider_egress_health_history.
//
// The label is folded from the load's failure stage, a bounded vocabulary,
// so it stays bounded whatever a prober reports. No provider, URL or country
// is in it.
package work

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// The step label's values.
const (
	urlProbeFailureStepDns       = "dns"
	urlProbeFailureStepConnect   = "connect"
	urlProbeFailureStepTls       = "tls"
	urlProbeFailureStepFirstByte = "first_byte"
	urlProbeFailureStepResponse  = "response"
	urlProbeFailureStepH3        = "h3"
	urlProbeFailureStepIpv6      = "ipv6"
	urlProbeFailureStepOther     = "other"
)

var urlProbeFailureStepLabels = []string{
	urlProbeFailureStepDns, urlProbeFailureStepConnect, urlProbeFailureStepTls, urlProbeFailureStepFirstByte,
	urlProbeFailureStepResponse, urlProbeFailureStepH3, urlProbeFailureStepIpv6, urlProbeFailureStepOther,
}

var urlProbeFailureSteps = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_url_probe_failure_steps_total",
	Help: "Failed scored loads of acknowledged URL turns by the step their IPv4 HTTPS leg failed at, the loads of urnetwork_url_probe_outcomes_total{outcome=\"error\"}: dns (the host did not resolve through the provider), connect (no TCP connection to the site), tls (the handshake failed or timed out), first_byte (the request was sent and no answer began), response (the answer failed its body, content, speed or redirect checks), h3 (the HTTPS leg passed and the HTTP/3 leg failed), ipv6 (an IPv6 leg failed), other (a local socket, a request the prober refused or cut short, or an unknown stage)",
}, []string{"step"})

func init() {
	for _, step := range urlProbeFailureStepLabels {
		urlProbeFailureSteps.WithLabelValues(step)
	}
	prometheus.MustRegister(urlProbeFailureSteps)
}

// The step of a load's failure stage. dial_dns_or_socket is a dial that
// failed before the tunnel began either its DNS phase or its connection (its
// admission, or its own socket), so it is neither step.
func urlProbeFailureStep(stage string) string {
	switch stage {
	case "dial_dns", "request_dns_timeout":
		return urlProbeFailureStepDns
	case "dial_tcp", "request_dial_timeout", "request_connect_timeout":
		return urlProbeFailureStepConnect
	case "tls", "request_tls_timeout":
		return urlProbeFailureStepTls
	case "request_write_timeout", "request_response_timeout", "request_eof":
		return urlProbeFailureStepFirstByte
	case "response_body", "response_judgment", "response_content", "response_encoding", "response_performance",
		"redirect_policy", "redirect_limit", "redirect_location":
		return urlProbeFailureStepResponse
	case egresshealth.FailureStageH3:
		return urlProbeFailureStepH3
	case egresshealth.FailureStageIpv6:
		return urlProbeFailureStepIpv6
	}
	return urlProbeFailureStepOther
}

// Counts each failed load the turn is scored on. A canary and a load that was
// not measured are in no count, as in the scored result's own.
func observeUrlProbeFailureSteps(scored *egresshealth.Result) {
	if scored == nil {
		return
	}
	for _, check := range scored.Checks {
		if check.Ok || check.Canary || check.NotMeasured {
			continue
		}
		urlProbeFailureSteps.WithLabelValues(urlProbeFailureStep(check.FailureStage)).Inc()
	}
}
