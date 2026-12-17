// The DNS window's own parts: which runs are DNS failures, the share it trips
// at, which batches it holds, and its counter, also under concurrent turns.
package work

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// A DNS failure ended resolving its URL's name, before any destination
// answered: dial_dns or request_dns_timeout. A connect failure, a dial that
// failed before its DNS phase, any answer and anything unmeasured is not one.
func TestUrlProbeDnsFailureIsTheDnsStepBeforeAnyAnswer(t *testing.T) {
	for _, stage := range []string{"dial_dns", "request_dns_timeout"} {
		if !providerUrlProbeDnsFailure(testUrlPreResponseFailure(stage)) {
			t.Errorf("a %s failure was not a DNS failure", stage)
		}
	}
	for _, stage := range []string{"dial_tcp", "request_dial_timeout", "dial_dns_or_socket", "tls", "request_tls_timeout", "request_timeout", "response_content", ""} {
		if providerUrlProbeDnsFailure(testUrlPreResponseFailure(stage)) {
			t.Errorf("a %q failure was a DNS failure", stage)
		}
	}
	answered := func(answer func(run *egresshealth.Result)) *egresshealth.Result {
		run := testUrlPreResponseFailure("dial_dns")
		answer(run)
		return run
	}
	secondLoad := testUrlPreResponseFailure("dial_dns")
	secondLoad.Checks = append(secondLoad.Checks, egresshealth.CheckResult{Name: "synthetic-second", Class: egresshealth.ClassSite, FailureStage: "dial_tcp"})
	secondLoad.Total = 2
	for _, c := range []struct {
		name string
		run  *egresshealth.Result
	}{
		{name: "an earlier redirect", run: answered(func(run *egresshealth.Result) { run.Checks[0].RedirectCount = 1 })},
		{name: "a status", run: answered(func(run *egresshealth.Result) { run.Checks[0].StatusCode = http.StatusBadGateway })},
		{name: "security evidence", run: answered(func(run *egresshealth.Result) {
			run.UrlProbeEvidence.Security = []egresshealth.UrlProbeSecurityEvent{{TlsAuthenticated: true}}
		})},
		{name: "a second load that resolved", run: secondLoad},
		{name: "nothing measured", run: answered(func(run *egresshealth.Result) {
			run.Checks[0].NotMeasured = true
			run.Total = 0
		})},
		{name: "a pass", run: testUrlPass()},
		{name: "no run", run: nil},
	} {
		if providerUrlProbeDnsFailure(c.run) {
			t.Errorf("a run with %s was a DNS failure", c.name)
		}
	}
}

// Judges one provider of its own network.
func testJudgeUrlDnsTurn(commonMode *providerUrlProbeCommonMode, providerClientId string, run *egresshealth.Result) bool {
	_, held := commonMode.judge(map[string]*egresshealth.Result{providerClientId: run}, nil)
	return held
}

// Twelve of sixteen networks failing at DNS trips the window, eleven do not,
// with passes beside them that keep the pre-response window from judging; and
// the share is read from the guard's settings.
func TestUrlProbeDnsCommonModeTripsAtThreeQuartersOfSixteenNetworks(t *testing.T) {
	for _, c := range []struct {
		name      string
		settings  func() *providerUrlProbeCommonModeSettings
		passCount int
		held      bool
	}{
		{name: "twelve of sixteen", settings: defaultProviderUrlProbeCommonModeSettings, passCount: 4, held: true},
		{name: "eleven of sixteen", settings: defaultProviderUrlProbeCommonModeSettings, passCount: 5, held: false},
		{name: "twelve of sixteen below a raised share", settings: func() *providerUrlProbeCommonModeSettings {
			settings := defaultProviderUrlProbeCommonModeSettings()
			settings.DnsFailureShare = 13.0 / 16.0
			return settings
		}, passCount: 4, held: false},
	} {
		settings := c.settings()
		commonMode := newProviderUrlProbeCommonMode(settings, 0, 1)
		for i := range c.passCount {
			if testJudgeUrlDnsTurn(commonMode, fmt.Sprintf("synthetic-a-pass-%02d", i), testUrlPass()) {
				t.Fatalf("%s: a pass was held", c.name)
			}
		}
		dnsCount := settings.NetworkCount - c.passCount
		for i := range dnsCount - 1 {
			if testJudgeUrlDnsTurn(commonMode, fmt.Sprintf("synthetic-b-dns-%02d", i), testUrlDnsFailure(i)) {
				t.Fatalf("%s: DNS failure %d was held before the window held sixteen networks", c.name, i)
			}
		}
		if held := testJudgeUrlDnsTurn(commonMode, "synthetic-c-dns", testUrlDnsFailure(0)); held != c.held {
			t.Errorf("%s: the DNS failure that fills the window held %t, want %t", c.name, held, c.held)
		}
	}
}

// The window's networks are judged with the probes behind them: every run
// measured since the oldest network's latest turn, each provider's once.
// Twelve small networks that fail at DNS and four large networks fill the
// window whatever the large networks' providers measured; the DNS failure that
// fills it is held only when at least the settings' DnsFailureProbeShare of
// those probes failed at DNS too, half by default, and zero judges the
// networks alone.
func TestUrlProbeDnsCommonModeNeedsTheProbesBehindItsNetworks(t *testing.T) {
	for _, c := range []struct {
		name       string
		probeShare float64
		passCount  int
		held       bool
	}{
		{name: "half of the probes", probeShare: defaultProviderUrlProbeCommonModeSettings().DnsFailureProbeShare, passCount: 12, held: true},
		{name: "fewer than half of the probes", probeShare: defaultProviderUrlProbeCommonModeSettings().DnsFailureProbeShare, passCount: 13, held: false},
		{name: "half of the probes below a raised share", probeShare: 0.6, passCount: 12, held: false},
		{name: "a tenth of the probes with no probe share", probeShare: 0, passCount: 108, held: true},
	} {
		settings := defaultProviderUrlProbeCommonModeSettings()
		settings.DnsFailureProbeShare = c.probeShare
		commonMode := newProviderUrlProbeCommonMode(settings, 0, 1)
		judge := func(providerClientId string, networkId string, run *egresshealth.Result) bool {
			_, held := commonMode.judge(map[string]*egresshealth.Result{providerClientId: run}, map[string]string{providerClientId: networkId})
			return held
		}
		failing := func(i int) bool {
			return judge(fmt.Sprintf("synthetic-failing-provider-%02d", i), fmt.Sprintf("synthetic-failing-network-%02d", i), testUrlDnsFailure(i))
		}
		// the oldest of the window's latest turns: every later probe is behind
		// the window
		if failing(0) {
			t.Fatalf("%s: a DNS failure was held before the window held sixteen networks", c.name)
		}
		for i := range c.passCount {
			large := i % 4
			if judge(fmt.Sprintf("synthetic-large-%d-provider-%03d", large, i), fmt.Sprintf("synthetic-large-network-%d", large), testUrlPass()) {
				t.Fatalf("%s: a pass was held", c.name)
			}
		}
		for i := 1; i < 11; i++ {
			if failing(i) {
				t.Fatalf("%s: DNS failure %d was held before the window held sixteen networks", c.name, i)
			}
		}
		if held := failing(11); held != c.held {
			t.Errorf("%s: the DNS failure that fills the window held %t, want %t", c.name, held, c.held)
		}
	}
}

// In a common-mode window only a batch of DNS failures alone is held: a batch
// with a connect failure or a pass beside its DNS failure is published, and a
// turn that measured nothing changes nothing, so the episode goes on.
func TestUrlProbeDnsCommonModeHoldsOnlyABatchOfDnsFailures(t *testing.T) {
	commonMode := newProviderUrlProbeCommonMode(defaultProviderUrlProbeCommonModeSettings(), 0, 1)
	for i := range 14 {
		testJudgeUrlDnsTurn(commonMode, fmt.Sprintf("synthetic-a-dns-%02d", i), testUrlDnsFailure(i))
	}
	// answered failures keep the pre-response window from judging
	for i := range 2 {
		if testJudgeUrlDnsTurn(commonMode, fmt.Sprintf("synthetic-b-answered-%02d", i), testUrlAnsweredFailure(http.StatusServiceUnavailable)) {
			t.Fatal("an answered failure was held")
		}
	}
	// 13 of 16 networks failed at DNS after this batch
	if _, held := commonMode.judge(map[string]*egresshealth.Result{
		"synthetic-x-dns": testUrlDnsFailure(0),
		"synthetic-y-tcp": testUrlPreResponseFailure("dial_tcp"),
	}, nil); held {
		t.Fatal("a batch with a connect failure beside its DNS failure was held")
	}
	// 12 of 16
	if share, held := commonMode.judge(map[string]*egresshealth.Result{
		"synthetic-w-pass": testUrlPass(),
		"synthetic-z-dns":  testUrlDnsFailure(1),
	}, nil); held || share != 15.0/16.0 {
		t.Fatalf("a batch with a pass beside its DNS failure: share %v held %t, want 15/16 and not held", share, held)
	}
	if _, held := commonMode.judge(map[string]*egresshealth.Result{"synthetic-v-unmeasured": {}}, nil); held {
		t.Fatal("a turn that measured nothing was held")
	}
	// still 12 of 16
	if !testJudgeUrlDnsTurn(commonMode, "synthetic-u-dns", testUrlDnsFailure(0)) {
		t.Fatal("the next DNS failure was published: the unmeasured turn ended the episode")
	}
}

// Each held DNS failure counts once in urnetwork_url_probe_dns_common_mode_held_total,
// and in no other guard's counter.
func TestUrlProbeDnsCommonModeCountsItsHolds(t *testing.T) {
	turns := testUrlDnsCommonModeTurns(64, func(index int) *egresshealth.Result {
		if index%8 == 7 {
			return testUrlPass()
		}
		return testUrlDnsFailure(index)
	})
	dnsHolds := testutil.ToFloat64(urlProbeDnsCommonModeHeld)
	h3Holds := testutil.ToFloat64(urlProbeH3CommonModeHeld)
	ipv6Holds := testutil.ToFloat64(urlProbeIpv6CommonModeHeld.WithLabelValues("tcp"))
	_, releases := testRunUrlCommonModeTurns(t, 1, turns)
	if _, heldCount, _ := testUrlCommonModeCount(releases, nil); heldCount != 42 {
		t.Fatalf("held %d turns, want 42", heldCount)
	}
	if held := testutil.ToFloat64(urlProbeDnsCommonModeHeld) - dnsHolds; held != 42 {
		t.Fatalf("DNS holds = %v, want one per held turn", held)
	}
	if testutil.ToFloat64(urlProbeH3CommonModeHeld) != h3Holds || testutil.ToFloat64(urlProbeIpv6CommonModeHeld.WithLabelValues("tcp")) != ipv6Holds {
		t.Fatal("a DNS hold was counted as another guard's")
	}
}

// Concurrent turns are recorded and judged atomically. Every network's turn
// times out at DNS under sixteen workers: whatever order they finish in,
// exactly the first fifteen judged are published, and each of the other 49 is
// held once and counted by the DNS window, though the pre-response window
// holds it too.
func TestUrlProbeDnsCommonModeHoldsBackConcurrentTurns(t *testing.T) {
	turns := testUrlDnsCommonModeTurns(64, func(int) *egresshealth.Result {
		return testUrlPreResponseFailure("request_dns_timeout")
	})
	dnsHolds := testutil.ToFloat64(urlProbeDnsCommonModeHeld)
	trips := testutil.ToFloat64(egressProbeBatchGuardTripsTotal.WithLabelValues("full"))
	result, releases := testRunUrlCommonModeTurns(t, 16, turns)
	publishedCount, heldCount, unexpected := testUrlCommonModeCount(releases, nil)
	if publishedCount != 15 || heldCount != 49 || len(unexpected) != 0 || result.Submitted != 15 || result.Failed != 49 {
		t.Fatalf("concurrent DNS timeouts: published %d held %d (unexpected turns %v) result %+v, want 15 and 49",
			publishedCount, heldCount, unexpected, result)
	}
	if held := testutil.ToFloat64(urlProbeDnsCommonModeHeld) - dnsHolds; held != 49 {
		t.Fatalf("DNS holds = %v, want 49", held)
	}
	if tripped := testutil.ToFloat64(egressProbeBatchGuardTripsTotal.WithLabelValues("full")) - trips; tripped != 49 {
		t.Fatalf("batch guard trips = %v, want one per held turn", tripped)
	}
}
