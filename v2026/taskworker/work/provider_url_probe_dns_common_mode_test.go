// A fault on the platform's DNS path fails most networks' URL turns at the
// DNS step at once while some turns still get through. The DNS window holds
// those DNS failures back from provider history once at least three quarters
// of the pass's sixteen latest networks last failed at DNS; one network's
// failures, connect failures and a normal mix of outcomes are published as
// before. These tests drive the production-shaped URL pass and use nothing
// the DNS window added, so they read the same against code without it.
package work

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// A URL turn that failed resolving its URL's name through the provider: its
// DNS phase timed out (request_dns_timeout) or its dial failed in that phase
// (dial_dns), alternately by index.
func testUrlDnsFailure(index int) *egresshealth.Result {
	if index%2 == 0 {
		return testUrlPreResponseFailure("dial_dns")
	}
	return testUrlPreResponseFailure("request_dns_timeout")
}

// count turns, each the one provider of its own network, measuring
// run(index).
func testUrlDnsCommonModeTurns(count int, run func(index int) *egresshealth.Result) []testUrlCommonModeTurn {
	turns := make([]testUrlCommonModeTurn, 0, count)
	for i := range count {
		turns = append(turns, testUrlCommonModeTurn{
			providerClientId: fmt.Sprintf("synthetic-provider-%02d", i),
			networkId:        fmt.Sprintf("synthetic-network-%02d", i),
			run:              run(i),
		})
	}
	return turns
}

// The root cause. From 2026-12-02 14:00Z the DNS step failed for most turns
// of every network while one turn in seven still passed. The window of the
// pre-response guard admits no pass, so it never judged, and every DNS
// failure was published as its provider's measured failure. Here every
// network's turn times out at DNS but one network's in eight, which passes:
// once the window holds sixteen networks, every DNS failure is held back.
// The fourteen failures that fill the window, and every pass, are published.
func TestUrlProbeDnsCommonModeHoldsBackADnsFaultAcrossNetworks(t *testing.T) {
	turns := testUrlDnsCommonModeTurns(64, func(index int) *egresshealth.Result {
		if index%8 == 7 {
			return testUrlPass()
		}
		return testUrlDnsFailure(index)
	})
	trips := testutil.ToFloat64(egressProbeBatchGuardTripsTotal.WithLabelValues("full"))
	result, releases := testRunUrlCommonModeTurns(t, 1, turns)
	publishedCount, heldCount, unexpected := testUrlCommonModeCount(releases, func(index int) bool { return 16 <= index && index%8 != 7 })
	if publishedCount != 22 || heldCount != 42 || len(unexpected) != 0 {
		t.Fatalf("a DNS fault across networks: published %d held %d (unexpected turns %v), want the 22 turns that fill the window or pass published and the 42 DNS failures after them held",
			publishedCount, heldCount, unexpected)
	}
	if result.Attempted != 64 || result.Submitted != 22 || result.Failed != 42 || result.UrlNotMeasured != 0 {
		t.Fatalf("held turns were counted as accepted outcomes: %+v", result)
	}
	if tripped := testutil.ToFloat64(egressProbeBatchGuardTripsTotal.WithLabelValues("full")) - trips; tripped != 42 {
		t.Fatalf("batch guard trips = %v, want one per held turn", tripped)
	}
}

// The same fault where the turns that get through fail at their site instead
// of passing (a 503 for one network in eight). An answered failure keeps the
// pre-response window from judging just as a pass does; the DNS failures are
// held from the turn that fills the window.
func TestUrlProbeDnsCommonModeHoldsBackADnsFaultBesideAnsweredFailures(t *testing.T) {
	turns := testUrlDnsCommonModeTurns(64, func(index int) *egresshealth.Result {
		if index%8 == 3 {
			return testUrlAnsweredFailure(http.StatusServiceUnavailable)
		}
		return testUrlDnsFailure(index)
	})
	result, releases := testRunUrlCommonModeTurns(t, 1, turns)
	publishedCount, heldCount, unexpected := testUrlCommonModeCount(releases, func(index int) bool { return 15 <= index && index%8 != 3 })
	if publishedCount != 21 || heldCount != 43 || len(unexpected) != 0 || result.Submitted != 21 || result.Failed != 43 {
		t.Fatalf("a DNS fault beside answered failures: published %d held %d (unexpected turns %v) result %+v, want 21 published and 43 held",
			publishedCount, heldCount, unexpected, result)
	}
}

// The episode ends once fewer than twelve of the sixteen latest networks last
// failed at DNS. From turn 32 every other network passes again: the two DNS
// failures judged while twelve of the latest sixteen still failed at DNS (33
// and 35) are held, and every one after them is published.
func TestUrlProbeDnsCommonModeEndsWhenFewerThanThreeQuartersFailAtDns(t *testing.T) {
	turns := testUrlDnsCommonModeTurns(64, func(index int) *egresshealth.Result {
		if (index < 32 && index%8 == 7) || (32 <= index && index%2 == 0) {
			return testUrlPass()
		}
		return testUrlDnsFailure(index)
	})
	_, releases := testRunUrlCommonModeTurns(t, 1, turns)
	publishedCount, heldCount, unexpected := testUrlCommonModeCount(releases, func(index int) bool {
		return (16 <= index && index < 32 && index%8 != 7) || index == 33 || index == 35
	})
	if publishedCount != 48 || heldCount != 16 || len(unexpected) != 0 {
		t.Fatalf("a DNS fault that ends: published %d held %d (unexpected turns %v), want the 16 DNS failures of the episode held and the other 48 turns published",
			publishedCount, heldCount, unexpected)
	}
}

// One network's providers failing at DNS are that network's failures however
// many of them fail: the network is one of the window's sixteen. Here its
// providers' turns alternate with fifteen other networks', ten of which fail
// at DNS: eleven of the sixteen networks, one short of three quarters, even
// though the failing network's turns are half the pass.
func TestUrlProbeDnsCommonModePublishesOneNetworksDnsFailures(t *testing.T) {
	turns := []testUrlCommonModeTurn{}
	for i := range 64 {
		if i%2 == 0 {
			turns = append(turns, testUrlCommonModeTurn{
				providerClientId: fmt.Sprintf("synthetic-failing-provider-%02d", i),
				networkId:        "synthetic-network-failing",
				run:              testUrlDnsFailure(i / 2),
			})
			continue
		}
		other := (i / 2) % 15
		run := testUrlDnsFailure(other)
		if other%3 == 2 {
			run = testUrlPass()
		}
		turns = append(turns, testUrlCommonModeTurn{
			providerClientId: fmt.Sprintf("synthetic-provider-%02d", i),
			networkId:        fmt.Sprintf("synthetic-network-%02d", other),
			run:              run,
		})
	}
	trips := testutil.ToFloat64(egressProbeBatchGuardTripsTotal.WithLabelValues("full"))
	result, releases := testRunUrlCommonModeTurns(t, 1, turns)
	publishedCount, heldCount, unexpected := testUrlCommonModeCount(releases, testUrlCommonModeNoneHeld)
	if publishedCount != 64 || len(unexpected) != 0 || result.Submitted != 64 || result.Failed != 0 {
		t.Fatalf("one network's DNS failures: published %d held %d (unexpected turns %v) result %+v, want all 64 published",
			publishedCount, heldCount, unexpected, result)
	}
	if tripped := testutil.ToFloat64(egressProbeBatchGuardTripsTotal.WithLabelValues("full")) - trips; tripped != 0 {
		t.Fatalf("batch guard trips = %v, want none", tripped)
	}
}

// Normal mixes are published as before: an hour with three turns in eight
// failing at DNS beside passes, answered and connect failures, and one where
// eleven of every sixteen networks fail at DNS, one short of three quarters.
func TestUrlProbeDnsCommonModePublishesNormalMixedPasses(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(index int) *egresshealth.Result
	}{
		{name: "three in eight at DNS", run: func(index int) *egresshealth.Result {
			switch index % 8 {
			case 1, 4, 7:
				return testUrlDnsFailure(index)
			case 3:
				return testUrlAnsweredFailure(http.StatusForbidden)
			case 6:
				return testUrlPreResponseFailure("dial_tcp")
			}
			return testUrlPass()
		}},
		{name: "eleven in sixteen at DNS", run: func(index int) *egresshealth.Result {
			switch index % 16 {
			case 0, 3, 6, 9, 12:
				return testUrlPass()
			}
			return testUrlDnsFailure(index)
		}},
	} {
		result, releases := testRunUrlCommonModeTurns(t, 1, testUrlDnsCommonModeTurns(64, c.run))
		publishedCount, heldCount, unexpected := testUrlCommonModeCount(releases, testUrlCommonModeNoneHeld)
		if publishedCount != 64 || len(unexpected) != 0 || result.Submitted != 64 || result.Failed != 0 {
			t.Errorf("%s: published %d held %d (unexpected turns %v) result %+v, want all 64 published",
				c.name, publishedCount, heldCount, unexpected, result)
		}
	}
}

// Only the DNS step is the DNS window's. A fleet whose turns resolve their
// names and then cannot connect, or whose dials fail before their DNS phase
// begins, is left to the pre-response window, which a pass in the window
// keeps from judging: every outcome is published.
func TestUrlProbeDnsCommonModeJudgesOnlyTheDnsStep(t *testing.T) {
	for _, stage := range []string{"dial_tcp", "request_dial_timeout", "dial_dns_or_socket"} {
		turns := testUrlDnsCommonModeTurns(64, func(index int) *egresshealth.Result {
			if index%8 == 7 {
				return testUrlPass()
			}
			return testUrlPreResponseFailure(stage)
		})
		result, releases := testRunUrlCommonModeTurns(t, 1, turns)
		publishedCount, heldCount, unexpected := testUrlCommonModeCount(releases, testUrlCommonModeNoneHeld)
		if publishedCount != 64 || len(unexpected) != 0 || result.Submitted != 64 || result.Failed != 0 {
			t.Errorf("%s failures across networks: published %d held %d (unexpected turns %v) result %+v, want all 64 published",
				stage, publishedCount, heldCount, unexpected, result)
		}
	}
}
