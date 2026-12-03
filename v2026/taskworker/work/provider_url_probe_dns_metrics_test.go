package work

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/qualityprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// An acknowledged turn of one load whose legs are check's.
func dnsMetricsTestRun(check egresshealth.CheckResult) *egresshealth.Result {
	return &egresshealth.Result{Total: 1, CycleStartedAt: time.Now(), Checks: []egresshealth.CheckResult{check}}
}

// Submits run as the taskworker does, its provider claimed in country, and
// returns the attempts counted, by country, resolver and outcome.
func dnsMetricsTestSubmit(t *testing.T, inner egressProbeIngest, country string, run *egresshealth.Result) map[[3]string]float64 {
	t.Helper()
	urlProbeDnsAttempts.Reset()
	reporter := newEgressProbeMetricsReporter(inner, func(context.Context, string) string {
		t.Error("a URL turn's label was looked up")
		return ""
	})
	ctx := withProviderEgressClaimCountry(t.Context(), "synthetic-provider", country)
	_ = reporter.submitEgressHealthScored(ctx, "synthetic-provider", run, run)
	metrics := make(chan prometheus.Metric, 1024)
	urlProbeDnsAttempts.Collect(metrics)
	close(metrics)
	counts := map[[3]string]float64{}
	for metric := range metrics {
		var written dto.Metric
		if err := metric.Write(&written); err != nil {
			t.Fatal(err)
		}
		labels := map[string]string{}
		for _, label := range written.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		if len(labels) != 3 {
			t.Fatalf("a series is labeled %v", labels)
		}
		counts[[3]string{labels["country"], labels["resolver"], labels["outcome"]}] = written.GetCounter().GetValue()
	}
	return counts
}

// The resolver servers of every measured leg's DNS phase are counted by the
// claim's country, the server and how its attempt ended: the failure share of
// each resolver where one fails and the others do not.
func TestUrlProbeDnsAttemptsCountByCountryResolverAndOutcome(t *testing.T) {
	defaults := connect.DefaultDnsResolverSettings()
	if len(defaults.RemoteDohUrlsIpv4) < 2 {
		t.Fatal("the fixture needs two default resolvers")
	}
	servers := []string{}
	for server := range urlProbeDnsResolvers() {
		servers = append(servers, server)
	}
	if len(servers) != len(defaults.RemoteDohUrlsIpv4)+len(defaults.RemoteDohUrlsIpv6) {
		t.Fatalf("%d default resolver labels, want each default server's", len(servers))
	}
	failed, answered := servers[0], servers[1]
	leg := egresshealth.CheckResult{Name: "synthetic", Dns: &qualityprobe.UrlDnsPhase{
		Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: answered, Waves: 1,
		Attempts: []qualityprobe.UrlDnsAttempt{
			{Server: failed, Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect},
			{Server: answered, Outcome: qualityprobe.UrlDnsAttemptAnswer},
			// beaten once connected: not listed in the evidence, still counted
			{Server: failed, Outcome: qualityprobe.UrlDnsAttemptBeaten, Stage: qualityprobe.UrlDnsStageAnswer},
			{Server: failed, Plain: true, Outcome: qualityprobe.UrlDnsAttemptReset, Stage: qualityprobe.UrlDnsStageConnect},
			{Server: "192.0.2.53", Outcome: qualityprobe.UrlDnsAttemptUnsent},
			{Server: failed, Outcome: "synthetic outcome"},
		},
	}}
	cached := egresshealth.CheckResult{Name: "synthetic", Dns: &qualityprobe.UrlDnsPhase{
		Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: qualityprobe.UrlDnsResolverUnattributed, Waves: 1,
	}}
	unrouted := egresshealth.CheckResult{Name: "synthetic", Dns: &qualityprobe.UrlDnsPhase{Outcome: qualityprobe.UrlDnsOutcomeTimeout, Waves: 1}}
	unmeasured := leg
	unmeasured.NotMeasured = true
	run := dnsMetricsTestRun(leg)
	run.Checks[0].H3 = &cached
	run.Checks[0].Ipv6 = &egresshealth.CheckResult{Name: "synthetic", Dns: unrouted.Dns, H3: &unmeasured}
	// a leg whose transport recorded none
	run.Checks = append(run.Checks, egresshealth.CheckResult{Name: "synthetic"})

	got := dnsMetricsTestSubmit(t, &testH3AckIngest{}, " DE ", run)
	want := map[[3]string]float64{
		{"de", failed, "timeout"}:  1,
		{"de", answered, "answer"}: 1,
		{"de", failed, "beaten"}:   1,
		{"de", "plain", "reset"}:   1,
		{"de", "other", "unsent"}:  1,
		{"de", failed, "other"}:    1,
		{"de", "none", "answer"}:   1,
		{"de", "none", "timeout"}:  1,
	}
	if len(got) != len(want) {
		t.Fatalf("counted %v, want %v", got, want)
	}
	for labels, value := range want {
		if got[labels] != value {
			t.Errorf("%v counted %v, want %v", labels, got[labels], value)
		}
	}
	// a claim with no country is unknown, never a provider's own
	if got := dnsMetricsTestSubmit(t, &testH3AckIngest{}, "", dnsMetricsTestRun(cached)); len(got) != 1 || got[[3]string{egressProbeUnknownCountry, "none", "answer"}] != 1 {
		t.Fatalf("a claim without a country counted %v", got)
	}
}

// A turn the ingest did not acknowledge, and one with no DNS phase, count
// nothing.
func TestUrlProbeDnsAttemptsCountOnlyAcknowledgedTurns(t *testing.T) {
	leg := egresshealth.CheckResult{Name: "synthetic", Dns: &qualityprobe.UrlDnsPhase{Outcome: qualityprobe.UrlDnsOutcomeTimeout, Waves: 1}}
	if got := dnsMetricsTestSubmit(t, &udpCountryTestRefusingIngest{}, "de", dnsMetricsTestRun(leg)); len(got) != 0 {
		t.Fatalf("a refused turn counted %v", got)
	}
	if got := dnsMetricsTestSubmit(t, &testH3AckIngest{}, "de", dnsMetricsTestRun(egresshealth.CheckResult{Name: "synthetic"})); len(got) != 0 {
		t.Fatalf("a turn without a DNS phase counted %v", got)
	}
	observeUrlProbeDnsAttempts(nil, func() string {
		t.Error("a country was asked for no turn")
		return ""
	})
}

// Every outcome the DNS phase can end with has its own label, so none is
// counted as another.
func TestUrlProbeDnsOutcomeLabels(t *testing.T) {
	for _, outcome := range []string{
		qualityprobe.UrlDnsAttemptAnswer, qualityprobe.UrlDnsAttemptEmpty, qualityprobe.UrlDnsAttemptTimeout, qualityprobe.UrlDnsAttemptBeaten,
		qualityprobe.UrlDnsAttemptReset, qualityprobe.UrlDnsAttemptUnsent, qualityprobe.UrlDnsAttemptError, qualityprobe.UrlDnsAttemptCanceled,
		qualityprobe.UrlDnsOutcomeAnswer, qualityprobe.UrlDnsOutcomeAuthoritativeEmpty, qualityprobe.UrlDnsOutcomeTimeout,
		qualityprobe.UrlDnsOutcomeUnanswered, qualityprobe.UrlDnsOutcomeCanceled,
	} {
		if label := urlProbeDnsOutcomeLabel(outcome); label != outcome {
			t.Errorf("%q is counted as %q", outcome, label)
		}
	}
	for _, outcome := range []string{"", "synthetic-provider", errors.New("dial tcp 192.0.2.53:443").Error()} {
		if label := urlProbeDnsOutcomeLabel(outcome); label != urlProbeDnsOutcomeOther {
			t.Errorf("%q is a label", label)
		}
	}
}
