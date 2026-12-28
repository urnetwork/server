package providertunnel

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// One URL turn through resolver with production's minute for a cold load: its
// one check without its total latency, and its evidence as json.
func dnsLongLimitTestTurn(t *testing.T, resolver *providerUrlResolver) (egresshealth.CheckResult, string) {
	t.Helper()
	client := httpClientOverDialerWithResolver(nil, resolver, map[string][]string{dnsTestHost: {"synthetic-pin"}}, nil, time.Minute)
	defer client.CloseIdleConnections()
	result, err := egresshealth.Check(t.Context(), client, egresshealth.Options{
		UrlProbe: true, LoadAttempts: 1, Concurrency: 1, PerRequestTimeout: 10 * time.Second,
		ColdStartTimeout: time.Minute, Budget: 2 * time.Minute,
		Destinations: []egresshealth.Destination{{Name: "synthetic", Class: egresshealth.ClassSite, Url: "https://" + dnsTestHost + "/"}},
	})
	if err != nil || result == nil || len(result.Checks) != 1 || result.UrlProbeEvidence == nil {
		t.Fatalf("no URL turn: result=%+v err=%v", result, err)
	}
	result.UrlProbeEvidence.MeasuredAt = time.Time{}
	encoded, err := json.Marshal(result.UrlProbeEvidence)
	if err != nil {
		t.Fatal(err)
	}
	check := result.Checks[0]
	check.Latency = 0
	return check, string(encoded)
}

// A resolver whose lookups answer once answers[i] passed since the i-th
// began, the last repeated; zero fails the lookup after a second, as a reset.
func dnsLongLimitTestResolver(longLimit *UrlDnsLongLimit, answers ...time.Duration) *providerUrlResolver {
	lookupCount := 0
	return &providerUrlResolver{
		query: func(ctx context.Context, _ string, _ string) ([]netip.Addr, bool) {
			answer := answers[min(lookupCount, len(answers)-1)]
			lookupCount++
			if answer == 0 {
				waitUrlPhase(ctx, time.Second)
				return nil, false
			}
			if waitUrlPhase(ctx, answer) != nil {
				return nil, false
			}
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, true
		},
		dial: func(context.Context, string, string, []netip.Addr) (net.Conn, error) {
			return nil, errors.New("synthetic connect failure")
		},
		dnsLongLimit: longLimit,
	}
}

// The observation of a longer limit says what 10 seconds would have changed,
// and the turn's failure, latency and evidence are those of the same turn
// without it: an answer after 5 seconds stays a failed lookup.
func TestUrlDnsLongLimitObservesWithoutChangingTheTurn(t *testing.T) {
	for _, c := range []struct {
		name    string
		answers []time.Duration
		// the turn's DNS phase failed at its own limit or before it
		stage   string
		outcome UrlDnsLongLimitOutcome
		elapsed time.Duration
		// how much longer the observed turn takes
		extra time.Duration
	}{
		{name: "an answer in time", answers: []time.Duration{2 * time.Second}, stage: "dial_dns_or_socket", outcome: UrlDnsLongLimitInTime, elapsed: 2 * time.Second},
		{name: "an answer just in time", answers: []time.Duration{4990 * time.Millisecond}, stage: "dial_dns_or_socket", outcome: UrlDnsLongLimitInTime, elapsed: 4990 * time.Millisecond},
		{name: "a late answer", answers: []time.Duration{6500 * time.Millisecond}, stage: "dial_dns", outcome: UrlDnsLongLimitLate, elapsed: 6500 * time.Millisecond, extra: 1500 * time.Millisecond},
		{name: "no answer", answers: []time.Duration{time.Hour}, stage: "dial_dns", outcome: UrlDnsLongLimitUnanswered, extra: 5 * time.Second},
		{name: "every wave reset", answers: []time.Duration{0}, stage: "dial_dns", outcome: UrlDnsLongLimitFailedEarly},
	} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			wantCheck, wantEvidence := dnsLongLimitTestTurn(t, dnsLongLimitTestResolver(nil, c.answers...))
			ordinaryDuration := time.Since(start)

			results := []UrlDnsLongLimitResult{}
			longLimit := &UrlDnsLongLimit{Limit: 10 * time.Second, Observe: func(result UrlDnsLongLimitResult) { results = append(results, result) }}
			start = time.Now()
			check, evidence := dnsLongLimitTestTurn(t, dnsLongLimitTestResolver(longLimit, c.answers...))
			extra := time.Since(start) - ordinaryDuration

			if check.FailureStage != c.stage || wantCheck.FailureStage != c.stage {
				t.Errorf("%s: failed at %q, without the observation at %q, want %q", c.name, check.FailureStage, wantCheck.FailureStage, c.stage)
			}
			// the retry pauses of reset waves are random
			if !slices.Contains(c.answers, 0) {
				if check.DnsLookupLatency != wantCheck.DnsLookupLatency {
					t.Errorf("%s: dns latency %s, without the observation %s", c.name, check.DnsLookupLatency, wantCheck.DnsLookupLatency)
				}
				if evidence != wantEvidence {
					t.Errorf("%s: evidence\n%s\nwithout the observation\n%s", c.name, evidence, wantEvidence)
				}
				if extra != c.extra {
					t.Errorf("%s: the observed turn took %s longer, want %s", c.name, extra, c.extra)
				}
			}
			if len(results) != 1 || results[0].Outcome != c.outcome || results[0].Elapsed != c.elapsed {
				t.Errorf("%s: observed %+v, want one %s after %s", c.name, results, c.outcome, c.elapsed)
			}
		})
	}
}

// Without the longer wait the late answer is never seen: a turn has one
// observation, its later phases run on the ordinary limit, and so does a phase
// whose request may end before the longer limit and its reserve.
func TestUrlDnsLongLimitObservesOnePhaseWithTimeLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		results := []UrlDnsLongLimitResult{}
		longLimit := &UrlDnsLongLimit{Limit: 10 * time.Second, Observe: func(result UrlDnsLongLimitResult) { results = append(results, result) }}
		resolver := dnsLongLimitTestResolver(longLimit, 6500*time.Millisecond)
		resolve := func(owner time.Duration) time.Duration {
			ctx, cancel := context.WithTimeout(t.Context(), owner)
			defer cancel()
			ctx = urlPhaseTestContext(t, ctx, "phase.example")
			ctx, trace := traceProviderHttpDial(ctx, "tcp", "phase.example:443")
			start := time.Now()
			_, err := resolver.dialContext(ctx, "tcp", "phase.example:443", trace)
			var timeout net.Error
			if stage := trace.finish(err); stage != "dial_dns" || !errors.As(err, &timeout) || !timeout.Timeout() {
				t.Errorf("a phase past its limit failed at %s: %v", stage, err)
			}
			return time.Since(start)
		}
		if elapsed := resolve(14 * time.Second); elapsed != 5*time.Second || len(results) != 0 {
			t.Errorf("14 s left: ended after %s with %+v, want 5s and no observation", elapsed, results)
		}
		if elapsed := resolve(time.Minute); elapsed != 6500*time.Millisecond || len(results) != 1 {
			t.Errorf("the first phase: ended after %s with %+v, want 6.5s and one observation", elapsed, results)
		}
		if elapsed := resolve(time.Minute); elapsed != 5*time.Second || len(results) != 1 {
			t.Errorf("a later phase: ended after %s with %+v, want 5s and no new observation", elapsed, results)
		}
	})
}

// A request canceled while its phase is observed past the limit keeps the
// phase's failure, and says nothing of the longer limit.
func TestUrlDnsLongLimitEndsWithItsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		results := []UrlDnsLongLimitResult{}
		longLimit := &UrlDnsLongLimit{Limit: 10 * time.Second, Observe: func(result UrlDnsLongLimitResult) { results = append(results, result) }}
		resolver := dnsLongLimitTestResolver(longLimit, time.Hour)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(7*time.Second, cancel)
		ctx = urlPhaseTestContext(t, ctx, "phase.example")
		ctx, trace := traceProviderHttpDial(ctx, "tcp", "phase.example:443")
		start := time.Now()
		_, err := resolver.dialContext(ctx, "tcp", "phase.example:443", trace)
		var timeout net.Error
		if stage := trace.finish(err); stage != "dial_dns" || !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Errorf("failed at %s: %v, want the phase's own timeout", stage, err)
		}
		if elapsed := time.Since(start); elapsed != 7*time.Second {
			t.Errorf("ended after %s, want with its request at 7s", elapsed)
		}
		if len(results) != 1 || results[0].Outcome != UrlDnsLongLimitCanceled {
			t.Errorf("observed %+v, want canceled", results)
		}
	})
}
