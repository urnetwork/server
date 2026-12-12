package work

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// The failed loads the process exports by step, and its error outcomes, read
// as a scrape reads them. The counters are cumulative, so a test compares two
// reads.
func urlProbeFailureStepTestRead(t *testing.T) (map[string]float64, float64) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	steps := map[string]float64{}
	errorCount := 0.0
	for _, family := range families {
		switch family.GetName() {
		case "urnetwork_url_probe_failure_steps_total":
			for _, metric := range family.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "step" {
						steps[label.GetValue()] = metric.GetCounter().GetValue()
					}
				}
			}
		case "urnetwork_url_probe_outcomes_total":
			for _, metric := range family.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "outcome" && label.GetValue() == "error" {
						errorCount = metric.GetCounter().GetValue()
					}
				}
			}
		}
	}
	return steps, errorCount
}

// Submits one URL turn of one load through the metrics reporter, as a pass
// does, its provider claimed in a synthetic country.
func urlProbeFailureStepTestSubmit(t *testing.T, inner egressProbeIngest, check egresshealth.CheckResult) {
	t.Helper()
	run := &egresshealth.Result{CycleStartedAt: time.Now(), Checks: []egresshealth.CheckResult{check}}
	if !check.Canary && !check.NotMeasured {
		run.Total = 1
		if check.Ok {
			run.OkCount = 1
		}
	}
	reporter := newEgressProbeMetricsReporter(inner, func(context.Context, string) string {
		t.Error("a URL turn's label was looked up")
		return ""
	})
	ctx := withProviderEgressClaimCountry(t.Context(), "synthetic-provider", "zz")
	_ = reporter.SubmitEgressHealth(ctx, "synthetic-provider", run)
}

// Every failed load of an acknowledged URL turn is counted under the step it
// failed at, so a fleet-wide break of one step (the 2026-12-02 DNS phase) is
// visible as that step's share of the loads. Before, the stage was only in the
// stored evidence and no metric could show which step broke. The steps sum to
// the error outcomes; a pass, a canary and a load that was not measured count
// nothing.
func TestUrlProbeFailureStepsCountEachFailedLoadByStep(t *testing.T) {
	before, errorsBefore := urlProbeFailureStepTestRead(t)
	for _, step := range []string{"dns", "connect", "tls", "first_byte", "response", "h3", "ipv6", "other"} {
		if _, ok := before[step]; !ok {
			t.Fatalf("no urnetwork_url_probe_failure_steps_total{step=%q} series: an idle taskworker must export every step at zero", step)
		}
	}

	stageSteps := []struct {
		stage string
		step  string
	}{
		{stage: "dial_dns", step: "dns"},
		{stage: "request_dns_timeout", step: "dns"},
		{stage: "dial_tcp", step: "connect"},
		{stage: "request_dial_timeout", step: "connect"},
		{stage: "request_connect_timeout", step: "connect"},
		{stage: "tls", step: "tls"},
		{stage: "request_tls_timeout", step: "tls"},
		{stage: "request_write_timeout", step: "first_byte"},
		{stage: "request_response_timeout", step: "first_byte"},
		{stage: "request_eof", step: "first_byte"},
		{stage: "response_body", step: "response"},
		{stage: "response_content", step: "response"},
		{stage: "response_performance", step: "response"},
		{stage: "redirect_limit", step: "response"},
		{stage: egresshealth.FailureStageH3, step: "h3"},
		{stage: egresshealth.FailureStageIpv6, step: "ipv6"},
		// a dial that failed before the tunnel began its DNS phase or its
		// connection: the prober's own socket or admission
		{stage: "dial_dns_or_socket", step: "other"},
		{stage: "request_canceled", step: "other"},
		{stage: "", step: "other"},
		{stage: "synthetic-later-stage", step: "other"},
	}
	want := map[string]float64{}
	for _, c := range stageSteps {
		urlProbeFailureStepTestSubmit(t, &testH3AckIngest{}, egresshealth.CheckResult{Name: "synthetic", Class: egresshealth.ClassSite, FailureStage: c.stage})
		want[c.step] += 1
	}
	// neither a pass nor a load outside the scored sample is a failed step
	urlProbeFailureStepTestSubmit(t, &testH3AckIngest{}, egresshealth.CheckResult{Name: "synthetic", Class: egresshealth.ClassSite, Ok: true})
	urlProbeFailureStepTestSubmit(t, &testH3AckIngest{}, egresshealth.CheckResult{Name: "synthetic", Class: egresshealth.ClassSite, Canary: true, FailureStage: "dial_dns"})
	urlProbeFailureStepTestSubmit(t, &testH3AckIngest{}, egresshealth.CheckResult{Name: "synthetic", Class: egresshealth.ClassSite, NotMeasured: true, FailureStage: "dial_dns"})

	after, errorsAfter := urlProbeFailureStepTestRead(t)
	counted := 0.0
	for step, value := range after {
		delta := value - before[step]
		counted += delta
		if delta != want[step] {
			t.Errorf("step %s counted %v failed loads, want %v", step, delta, want[step])
		}
	}
	if errorDelta := errorsAfter - errorsBefore; counted != errorDelta || errorDelta != float64(len(stageSteps)) {
		t.Errorf("the steps counted %v failed loads and the error outcomes %v, want %d of each", counted, errorDelta, len(stageSteps))
	}
}

// A turn the ingest did not acknowledge, and a run that is no URL turn, count
// no step, as they count no outcome.
func TestUrlProbeFailureStepsCountOnlyAcknowledgedTurns(t *testing.T) {
	before, _ := urlProbeFailureStepTestRead(t)
	if len(before) == 0 {
		t.Fatal("no urnetwork_url_probe_failure_steps_total series")
	}
	urlProbeFailureStepTestSubmit(t, &udpCountryTestRefusingIngest{}, egresshealth.CheckResult{Name: "synthetic", Class: egresshealth.ClassSite, FailureStage: "dial_dns"})
	reporter := newEgressProbeMetricsReporter(&testH3AckIngest{}, func(context.Context, string) string { return "zz" })
	_ = reporter.SubmitEgressHealth(t.Context(), "synthetic-provider", &egresshealth.Result{
		Total:  1,
		Checks: []egresshealth.CheckResult{{Name: "synthetic", Class: egresshealth.ClassSite, FailureStage: "dial_dns"}},
	})
	after, _ := urlProbeFailureStepTestRead(t)
	for step, value := range after {
		if value != before[step] {
			t.Errorf("step %s counted %v failed loads of no acknowledged URL turn", step, value-before[step])
		}
	}
}
