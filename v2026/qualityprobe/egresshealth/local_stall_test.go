// A URL load that failed while the probing process itself stalled timed the
// prober, not the provider: it is not measured. A pass, and a failure proven
// by what came back, stand. These drive Check, the URL turn's entry point.
package egresshealth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A stall source that answers stalled for every span and counts the spans it
// was asked about, each checked to be a span.
type localStallTestSource struct {
	stalled bool
	asked   atomic.Int32
	invalid atomic.Int32
}

func (self *localStallTestSource) localStall(from time.Time, to time.Time) bool {
	self.asked.Add(1)
	if to.Before(from) {
		self.invalid.Add(1)
	}
	return self.stalled
}

// One URL turn over transport, with the stall source, its evidence validated
// as the ingest validates it.
func localStallTestCheck(t *testing.T, transport http.RoundTripper, destinations []Destination, stall *localStallTestSource) *Result {
	t.Helper()
	opts := Options{UrlProbe: true, Destinations: destinations, Rand: rand.New(rand.NewPCG(3, 0))}
	if stall != nil {
		opts.LocalStall = stall.localStall
	}
	result, err := Check(context.Background(), &http.Client{Transport: transport}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.UrlProbeEvidence == nil || len(result.Checks) != 1 {
		t.Fatalf("URL turn lost its evidence: %+v", result)
	}
	if err := result.UrlProbeEvidence.ValidateOutcome(result.OkCount, result.Total, result.TlsAuthenticationFailure); err != nil {
		t.Fatalf("evidence fails ingest validation: %v", err)
	}
	if stall != nil && stall.invalid.Load() != 0 {
		t.Fatal("the stall source was asked about a span that ends before it starts")
	}
	return result
}

func localStallTestFailing(stage string) http.RoundTripper {
	return roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, syntheticLoadStageError{stage: stage}
	})
}

// The 2026-12-06 case: the turn's DNS phase ran out while its process ran
// nothing. Without the stall it is the provider's measured dial_dns failure;
// across one it is not measured, stage local_stall, and no total remains.
func TestUrlProbeDnsFailureAcrossALocalStallIsNotMeasured(t *testing.T) {
	destinations := h3TestDestinations(t, h3TestCatalogWithoutH3)

	for _, stall := range []*localStallTestSource{nil, {stalled: false}} {
		result := localStallTestCheck(t, localStallTestFailing("dial_dns"), destinations, stall)
		check := result.Checks[0]
		if result.Total != 1 || result.OkCount != 0 || result.NotMeasured != 0 || check.NotMeasured || check.FailureStage != "dial_dns" {
			t.Fatalf("without a stall the failure is the provider's: total=%d ok=%d not_measured=%d stage=%q", result.Total, result.OkCount, result.NotMeasured, check.FailureStage)
		}
	}

	stall := &localStallTestSource{stalled: true}
	result := localStallTestCheck(t, localStallTestFailing("dial_dns"), destinations, stall)
	check := result.Checks[0]
	if result.Total != 0 || result.OkCount != 0 || result.NotMeasured != 1 || !check.NotMeasured || check.FailureStage != FailureStageLocalStall {
		t.Fatalf("a failure across a local stall was scored: total=%d ok=%d not_measured=%d stage=%q", result.Total, result.OkCount, result.NotMeasured, check.FailureStage)
	}
	if stall.asked.Load() != 1 || result.FailureStageSummary() != "local_stall:1" || len(result.FailedNames()) != 0 {
		t.Fatalf("asked=%d stages=%q failed=%v", stall.asked.Load(), result.FailureStageSummary(), result.FailedNames())
	}
	if result.UrlProbeEvidence.FailureStage != FailureStageLocalStall {
		t.Fatalf("evidence stage = %q", result.UrlProbeEvidence.FailureStage)
	}
}

// Every timed transport failure a stall can make is not measured across one.
func TestUrlProbeTimedFailuresAcrossALocalStallAreNotMeasured(t *testing.T) {
	destinations := h3TestDestinations(t, h3TestCatalogWithoutH3)
	for _, stage := range []string{"dial_tcp", "dial_dns_or_socket", "tls"} {
		result := localStallTestCheck(t, localStallTestFailing(stage), destinations, &localStallTestSource{stalled: true})
		if result.Total != 0 || !result.Checks[0].NotMeasured || result.Checks[0].FailureStage != FailureStageLocalStall {
			t.Errorf("%s across a stall: total=%d stage=%q", stage, result.Total, result.Checks[0].FailureStage)
		}
	}
	slow := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})
	result := localStallTestCheck(t, slow, destinations, &localStallTestSource{stalled: true})
	if result.Total != 0 || !result.Checks[0].NotMeasured || result.Checks[0].FailureStage != FailureStageLocalStall {
		t.Fatalf("a request timeout across a stall: total=%d stage=%q", result.Total, result.Checks[0].FailureStage)
	}
}

// A provider that drops UDP fails an HTTP/3 URL; across a stall its silent leg
// heard nothing back in time because the prober was not running, so the load
// is not measured. Its stage stays h3, which the evidence of its legs needs.
func TestUrlProbeSilentH3LegAcrossALocalStallIsNotMeasured(t *testing.T) {
	var udpRequests atomic.Int32
	destinations := h3TestDestinations(t, h3TestCatalog)
	scored := localStallTestCheck(t, &h3TestTransport{https: h3TestContent(nil), h3: h3TestDropsUdp(&udpRequests)}, destinations, &localStallTestSource{stalled: false})
	if scored.Total != 1 || scored.OkCount != 0 || scored.Checks[0].FailureStage != FailureStageH3 {
		t.Fatalf("without a stall the silent leg is the provider's: total=%d ok=%d stage=%q", scored.Total, scored.OkCount, scored.Checks[0].FailureStage)
	}

	result := localStallTestCheck(t, &h3TestTransport{https: h3TestContent(nil), h3: h3TestDropsUdp(&udpRequests)}, destinations, &localStallTestSource{stalled: true})
	check := result.Checks[0]
	if result.Total != 0 || !check.NotMeasured || check.FailureStage != FailureStageH3 {
		t.Fatalf("a silent HTTP/3 leg across a stall: total=%d not_measured=%t stage=%q", result.Total, check.NotMeasured, check.FailureStage)
	}
	if len(result.UrlProbeEvidence.Security) == 0 {
		t.Fatal("the HTTPS leg's authenticated security evidence was lost")
	}
}

// A failure proven by what came back stands through a stall: a judged
// response, an address the policy refused, a TLS identity that did not
// authenticate. A pass stands too. None of them asks the stall source.
func TestUrlProbeVerdictsStandThroughALocalStall(t *testing.T) {
	destinations := h3TestDestinations(t, h3TestCatalogWithoutH3)

	challenge := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/html"}},
			Body: io.NopCloser(strings.NewReader(`<html><title>Verify you are human</title><form><div class="g-recaptcha"></div></form></html>`))}, nil
	})
	stall := &localStallTestSource{stalled: true}
	result := localStallTestCheck(t, challenge, destinations, stall)
	if result.Total != 1 || result.OkCount != 0 || result.Checks[0].NotMeasured || result.Checks[0].FailureStage != "response_content" || stall.asked.Load() != 0 {
		t.Fatalf("a judged response across a stall: total=%d stage=%q asked=%d", result.Total, result.Checks[0].FailureStage, stall.asked.Load())
	}

	stall = &localStallTestSource{stalled: true}
	result = localStallTestCheck(t, localStallTestFailing("policy"), destinations, stall)
	if result.Total != 1 || result.Checks[0].NotMeasured || result.Checks[0].FailureStage != "policy" || stall.asked.Load() != 0 {
		t.Fatalf("an address policy refusal across a stall: total=%d stage=%q asked=%d", result.Total, result.Checks[0].FailureStage, stall.asked.Load())
	}

	forged := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	})
	stall = &localStallTestSource{stalled: true}
	result = localStallTestCheck(t, forged, destinations, stall)
	if result.Total != 1 || !result.TlsAuthenticationFailure || result.Checks[0].NotMeasured || stall.asked.Load() != 0 {
		t.Fatalf("a TLS authentication failure across a stall: total=%d tls=%t asked=%d", result.Total, result.TlsAuthenticationFailure, stall.asked.Load())
	}

	stall = &localStallTestSource{stalled: true}
	result = localStallTestCheck(t, h3TestContent(nil), destinations, stall)
	if result.Total != 1 || result.OkCount != 1 || stall.asked.Load() != 0 {
		t.Fatalf("a pass across a stall: ok=%d/%d asked=%d", result.OkCount, result.Total, stall.asked.Load())
	}
}

// Only URL turns judge stalls: a legacy sampled run keeps every failure.
func TestLocalStallIsJudgedForUrlTurnsOnly(t *testing.T) {
	stall := &localStallTestSource{stalled: true}
	result, err := check(context.Background(), &http.Client{Transport: localStallTestFailing("dial_dns")},
		stubDests("https://stall.example", 1), Options{Rand: rand.New(rand.NewPCG(1, 0)), Sleep: noSleep, LoadAttempts: 1, LocalStall: stall.localStall})
	if err != nil || result.Total == 0 || result.NotMeasured != 0 || stall.asked.Load() != 0 {
		t.Fatalf("a sampled run judged a stall: result=%+v err=%v asked=%d", result, err, stall.asked.Load())
	}
}
