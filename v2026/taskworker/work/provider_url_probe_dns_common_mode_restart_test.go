// After a taskworker restart the URL scheduler re-probes first the networks
// whose turns failed most recently: a failed turn is due again about a minute
// after it (the failure interval) and a passed one twenty minutes after, and
// a turn a guard holds back is a local miss with no quota credit, retried
// after a minute, then two, four and on to thirty. Most of those networks are
// small, one provider each, and fail to resolve their URL's name on their own,
// while most probes go through a few large networks whose many providers
// pass. The DNS window counts networks, one latest turn each, so a dozen small
// failing networks outnumber the few large ones that carry most of the probes.
// After the restart of 2026-12-13 07:45Z the DNS window tripped in 483 short
// episodes, each at exactly twelve of sixteen networks, while 21-24% of the
// platform's probes failed at DNS. These tests replay that order through the
// production-shaped URL pass.
package work

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

const (
	// small networks whose every turn fails at DNS, re-probed every round
	testUrlDnsRestartFailingNetworkCount = 12
	// large networks, each with a new provider every turn
	testUrlDnsRestartLargeNetworkCount = 4
	// turns of one round, about a minute of the failure interval
	testUrlDnsRestartRoundTurnCount = 54
)

// One shard's turns after a restart, in rounds: the twelve small networks
// whose turns last failed at DNS lead each round, every third turn, between
// providers of the four large networks, whose providers fill the rest of it.
// Every turn of a small network fails at DNS. largeRun measures each large
// network provider's turn, by its index in the replay and its ordinal among
// the large networks' turns.
func testUrlDnsRestartTurns(rounds int, largeRun func(index int, ordinal int) *egresshealth.Result) []testUrlCommonModeTurn {
	turns := []testUrlCommonModeTurn{}
	ordinal := 0
	for range rounds {
		for position := range testUrlDnsRestartRoundTurnCount {
			index := len(turns)
			if position%3 == 0 && position/3 < testUrlDnsRestartFailingNetworkCount {
				failing := position / 3
				turns = append(turns, testUrlCommonModeTurn{
					providerClientId: fmt.Sprintf("synthetic-failing-provider-%02d", failing),
					networkId:        fmt.Sprintf("synthetic-failing-network-%02d", failing),
					run:              testUrlDnsFailure(index),
				})
				continue
			}
			large := ordinal % testUrlDnsRestartLargeNetworkCount
			turns = append(turns, testUrlCommonModeTurn{
				providerClientId: fmt.Sprintf("synthetic-large-%d-provider-%03d", large, ordinal),
				networkId:        fmt.Sprintf("synthetic-large-network-%d", large),
				run:              largeRun(index, ordinal),
			})
			ordinal++
		}
	}
	return turns
}

// The share of turns that failed at DNS.
func testUrlDnsRestartDnsShare(turns []testUrlCommonModeTurn) float64 {
	dnsFailureCount := 0
	for _, turn := range turns {
		if providerUrlProbeDnsFailure(turn.run) {
			dnsFailureCount++
		}
	}
	return float64(dnsFailureCount) / float64(len(turns))
}

// The root cause. Twelve small networks that keep failing at DNS and four
// large networks whose providers pass make the window's sixteen networks
// once every one has been measured: twelve of sixteen fail at DNS, though only
// twelve turns in 54, 22%, do. That is the share of the probes a platform DNS
// fault would raise, and it never moves, so every outcome is published.
func TestUrlProbeDnsCommonModePublishesARestartsSmallFailingNetworks(t *testing.T) {
	turns := testUrlDnsRestartTurns(4, func(int, int) *egresshealth.Result {
		return testUrlPass()
	})
	if share := testUrlDnsRestartDnsShare(turns); share < 0.21 || 0.24 < share {
		t.Fatalf("the replay fails %.3f of its turns at DNS, want the platform's 21-24%%", share)
	}
	dnsHolds := testutil.ToFloat64(urlProbeDnsCommonModeHeld)
	trips := testutil.ToFloat64(egressProbeBatchGuardTripsTotal.WithLabelValues("full"))
	result, releases := testRunUrlCommonModeTurns(t, 1, turns)
	publishedCount, heldCount, unexpected := testUrlCommonModeCount(releases, testUrlCommonModeNoneHeld)
	if publishedCount != len(turns) || len(unexpected) != 0 || result.Submitted != len(turns) || result.Failed != 0 {
		t.Fatalf("a restart's small failing networks: published %d held %d (unexpected turns %v) result %+v, want all %d published",
			publishedCount, heldCount, unexpected, result, len(turns))
	}
	if held := testutil.ToFloat64(urlProbeDnsCommonModeHeld) - dnsHolds; held != 0 {
		t.Fatalf("DNS holds = %v, want none", held)
	}
	if tripped := testutil.ToFloat64(egressProbeBatchGuardTripsTotal.WithLabelValues("full")) - trips; tripped != 0 {
		t.Fatalf("batch guard trips = %v, want none", tripped)
	}
}

// The guard's purpose survives a restart. Two rounds of the restart's order
// are published; then the platform's DNS path fails for two rounds, the
// 12-02 fault: the large networks' turns fail at DNS too but for one in six
// that passes and one in six that its site answers with a failure, so three
// quarters of all turns fail at DNS (40 in 54) and one in eight passes. Within
// the first round of the fault every DNS failure is held back, the small
// networks' with the rest, and passes and answered failures are published.
// When the large networks' providers pass again, the episode ends within the
// first round, though the twelve small networks still fail at DNS, and every
// turn after it is published.
func TestUrlProbeDnsCommonModeHoldsBackADnsFaultAfterARestart(t *testing.T) {
	faultStart := 2 * testUrlDnsRestartRoundTurnCount
	faultEnd := 4 * testUrlDnsRestartRoundTurnCount
	turns := testUrlDnsRestartTurns(6, func(index int, ordinal int) *egresshealth.Result {
		if index < faultStart || faultEnd <= index {
			return testUrlPass()
		}
		switch ordinal % 6 {
		case 0:
			return testUrlPass()
		case 3:
			return testUrlAnsweredFailure(http.StatusServiceUnavailable)
		}
		return testUrlDnsFailure(index)
	})
	if share := testUrlDnsRestartDnsShare(turns[faultStart:faultEnd]); share < 0.74 || 0.75 < share {
		t.Fatalf("the fault fails %.3f of its turns at DNS, want three quarters", share)
	}
	_, releases := testRunUrlCommonModeTurns(t, 1, turns)
	firstHeld, lastHeld := -1, -1
	for index, release := range releases {
		switch {
		case testUrlCommonModeHeld(release):
			if firstHeld < 0 {
				firstHeld = index
			}
			lastHeld = index
			if !providerUrlProbeDnsFailure(turns[index].run) {
				t.Fatalf("turn %d was held, though it did not fail at DNS", index)
			}
		case !testUrlCommonModePublished(release):
			t.Fatalf("turn %d was neither published nor held: %+v", index, release)
		}
	}
	if firstHeld < faultStart || faultStart+testUrlDnsRestartRoundTurnCount <= firstHeld {
		t.Fatalf("the first held turn is %d, want one in the fault's first round, turns %d to %d",
			firstHeld, faultStart, faultStart+testUrlDnsRestartRoundTurnCount-1)
	}
	if lastHeld < faultEnd || faultEnd+testUrlDnsRestartRoundTurnCount <= lastHeld {
		t.Fatalf("the last held turn is %d, want one in the first round after the fault, turns %d to %d",
			lastHeld, faultEnd, faultEnd+testUrlDnsRestartRoundTurnCount-1)
	}
	// one episode: every DNS failure from its first hold to its last is held
	for index := firstHeld; index <= lastHeld; index++ {
		if providerUrlProbeDnsFailure(turns[index].run) && !testUrlCommonModeHeld(releases[index]) {
			t.Fatalf("turn %d failed at DNS inside the episode, turns %d to %d, and was published", index, firstHeld, lastHeld)
		}
	}
}
