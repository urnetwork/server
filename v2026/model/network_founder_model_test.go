package model

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// Pure tests of Pro (Founder) (network_founder_model.go). The database tests
// are in network_founder_model_db_test.go.

// A row as the cutoff migration writes it, at the real cutoff.
func testNetworkFounderRow(state string) *NetworkFounder {
	cutoffTime := server.NetworkFounderCutoffTime()
	return &NetworkFounder{
		NetworkId:  server.NewId(),
		State:      state,
		Basis:      NetworkFounderBasisPaid,
		ProxyLimit: 1000,
		CutoffTime: cutoffTime,
	}
}

func testNoLookup(t *testing.T) (func() bool, func(time.Time) (time.Time, bool)) {
	return func() bool {
			t.Fatal("the trial conversion was looked up")
			return false
		}, func(time.Time) (time.Time, bool) {
			t.Fatal("the return to Pro was looked up")
			return time.Time{}, false
		}
}

// The plan names: a network without Pro is Free whatever its row, a Founder
// is Pro (Founder), and every other Pro network is Pro.
func TestPlanLabel(t *testing.T) {
	connect.AssertEqual(t, PlanLabel(false, false), "Free")
	connect.AssertEqual(t, PlanLabel(false, true), "Free")
	connect.AssertEqual(t, PlanLabel(true, false), "Pro")
	connect.AssertEqual(t, PlanLabel(true, true), "Pro (Founder)")
}

// An active row holds Pro (Founder) only while its network is Pro; a lost row
// and no row never do. Neither looks anything up.
func TestNetworkFounderNowActiveAndLost(t *testing.T) {
	settings := DefaultNetworkFounderSettings()
	trialConverted, proReturnTime := testNoLookup(t)
	active := testNetworkFounderRow(NetworkFounderStateActive)
	now := active.CutoffTime.Add(10 * 24 * time.Hour)
	connect.AssertEqual(t, networkFounderNow(active, true, now, settings, trialConverted, proReturnTime), true)
	connect.AssertEqual(t, networkFounderNow(active, false, now, settings, trialConverted, proReturnTime), false)
	lost := testNetworkFounderRow(NetworkFounderStateLost)
	connect.AssertEqual(t, networkFounderNow(lost, true, now, settings, trialConverted, proReturnTime), false)
	connect.AssertEqual(t, networkFounderNow(nil, true, now, settings, trialConverted, proReturnTime), false)
}

// A Founder without Pro for at most 30 days that is Pro again keeps Pro
// (Founder), whatever the sweep has recorded since: inside the grace with no
// lookup, past it when it was Pro again by the grace's end. One back after
// the grace is new Pro.
func TestNetworkFounderNowLapse(t *testing.T) {
	settings := DefaultNetworkFounderSettings()
	row := testNetworkFounderRow(NetworkFounderStateActive)
	lapseStartTime := row.CutoffTime.Add(40 * 24 * time.Hour)
	row.LapseStartTime = &lapseStartTime
	deadline := lapseStartTime.Add(30 * 24 * time.Hour)

	trialConverted, proReturnTime := testNoLookup(t)
	// Pro again 29 days into the lapse, read the same day
	connect.AssertEqual(t, networkFounderNow(row, true, lapseStartTime.Add(29*24*time.Hour), settings, trialConverted, proReturnTime), true)
	// exactly at the grace's end
	connect.AssertEqual(t, networkFounderNow(row, true, deadline, settings, trialConverted, proReturnTime), true)

	// read after the grace, before the sweep cleared the lapse: back on day 29
	backOnDay29 := func(after time.Time) (time.Time, bool) {
		connect.AssertEqual(t, after, lapseStartTime)
		return lapseStartTime.Add(29 * 24 * time.Hour), true
	}
	connect.AssertEqual(t, networkFounderNow(row, true, deadline.Add(time.Hour), settings, trialConverted, backOnDay29), true)

	// back on day 31: new Pro
	backOnDay31 := func(time.Time) (time.Time, bool) {
		return lapseStartTime.Add(31 * 24 * time.Hour), true
	}
	connect.AssertEqual(t, networkFounderNow(row, true, lapseStartTime.Add(31*24*time.Hour), settings, trialConverted, backOnDay31), false)
	// without Pro there is no plan to name, inside the grace or not
	connect.AssertEqual(t, networkFounderNow(row, false, lapseStartTime.Add(time.Hour), settings, trialConverted, proReturnTime), false)
}

// A trial at the cutoff is Pro (Founder) once its network has started a paid
// period, and not before: a trial's own Pro is not enough.
func TestNetworkFounderNowPendingTrial(t *testing.T) {
	settings := DefaultNetworkFounderSettings()
	row := testNetworkFounderRow(NetworkFounderStatePendingTrial)
	row.Basis = NetworkFounderBasisTrialConverted
	now := row.CutoffTime.Add(5 * 24 * time.Hour)
	_, proReturnTime := testNoLookup(t)
	connect.AssertEqual(t, networkFounderNow(row, true, now, settings, func() bool { return false }, proReturnTime), false)
	connect.AssertEqual(t, networkFounderNow(row, true, now, settings, func() bool { return true }, proReturnTime), true)
	connect.AssertEqual(t, networkFounderNow(row, false, now, settings, func() bool { return true }, proReturnTime), false)
}

// The sweep's decisions for a pending trial: it converts once a paid period
// started, is lost the first sweep after its deadline (the free period's end
// plus 30 days) without one, and waits until then.
func TestNetworkFounderSweepDecidePendingTrial(t *testing.T) {
	settings := DefaultNetworkFounderSettings()
	row := testNetworkFounderRow(NetworkFounderStatePendingTrial)
	trialEndTime := row.CutoffTime.Add(10 * 24 * time.Hour)
	row.TrialEndTime = &trialEndTime
	deadline := trialEndTime.Add(30 * 24 * time.Hour)

	change, at := networkFounderSweepDecide(row, networkFounderSweepFacts{trialConverted: true}, trialEndTime.Add(time.Hour), settings)
	connect.AssertEqual(t, change, networkFounderSweepConvert)
	connect.AssertEqual(t, at, trialEndTime.Add(time.Hour))

	change, _ = networkFounderSweepDecide(row, networkFounderSweepFacts{}, deadline, settings)
	connect.AssertEqual(t, change, networkFounderSweepNone)

	change, at = networkFounderSweepDecide(row, networkFounderSweepFacts{}, deadline.Add(time.Minute), settings)
	connect.AssertEqual(t, change, networkFounderSweepTrialLost)
	connect.AssertEqual(t, at, deadline)
}

// The sweep's decisions for a Founder: nothing while it is Pro; its lapse
// starts where its last Pro ended, moves when that end moves, ends when it is
// Pro again within 30 days, and it is lost once 30 days pass without Pro or
// it came back after them.
func TestNetworkFounderSweepDecideActive(t *testing.T) {
	settings := DefaultNetworkFounderSettings()
	row := testNetworkFounderRow(NetworkFounderStateActive)
	lastProEnd := row.CutoffTime.Add(20 * 24 * time.Hour)

	change, _ := networkFounderSweepDecide(row, networkFounderSweepFacts{pro: true}, lastProEnd, settings)
	connect.AssertEqual(t, change, networkFounderSweepNone)

	facts := networkFounderSweepFacts{lastProEnd: lastProEnd, lastProEndOk: true}
	change, at := networkFounderSweepDecide(row, facts, lastProEnd.Add(time.Hour), settings)
	connect.AssertEqual(t, change, networkFounderSweepLapseStart)
	connect.AssertEqual(t, at, lastProEnd)

	lapsed := *row
	lapsed.LapseStartTime = &lastProEnd
	change, _ = networkFounderSweepDecide(&lapsed, facts, lastProEnd.Add(2*time.Hour), settings)
	connect.AssertEqual(t, change, networkFounderSweepNone)

	// a refund cut the last Pro short by 5 days
	cutFacts := networkFounderSweepFacts{lastProEnd: lastProEnd.Add(-5 * 24 * time.Hour), lastProEndOk: true}
	change, at = networkFounderSweepDecide(&lapsed, cutFacts, lastProEnd.Add(3*time.Hour), settings)
	connect.AssertEqual(t, change, networkFounderSweepLapseMove)
	connect.AssertEqual(t, at, lastProEnd.Add(-5*24*time.Hour))

	deadline := lastProEnd.Add(30 * 24 * time.Hour)
	change, at = networkFounderSweepDecide(&lapsed, facts, deadline.Add(time.Minute), settings)
	connect.AssertEqual(t, change, networkFounderSweepLapsedLost)
	connect.AssertEqual(t, at, deadline)

	// Pro again on day 12, swept the same day
	change, _ = networkFounderSweepDecide(&lapsed, networkFounderSweepFacts{pro: true}, lastProEnd.Add(12*24*time.Hour), settings)
	connect.AssertEqual(t, change, networkFounderSweepLapseEnd)

	// Pro again on day 29, swept after the grace (the sweep was down)
	backFacts := networkFounderSweepFacts{pro: true, returnTime: lastProEnd.Add(29 * 24 * time.Hour), returnTimeOk: true}
	change, _ = networkFounderSweepDecide(&lapsed, backFacts, deadline.Add(24*time.Hour), settings)
	connect.AssertEqual(t, change, networkFounderSweepLapseEnd)

	// Pro again on day 31
	lateFacts := networkFounderSweepFacts{pro: true, returnTime: lastProEnd.Add(31 * 24 * time.Hour), returnTimeOk: true}
	change, at = networkFounderSweepDecide(&lapsed, lateFacts, lastProEnd.Add(31*24*time.Hour), settings)
	connect.AssertEqual(t, change, networkFounderSweepLapsedLost)
	connect.AssertEqual(t, at, deadline)

	// a lost row is left alone
	lost := testNetworkFounderRow(NetworkFounderStateLost)
	change, _ = networkFounderSweepDecide(lost, facts, deadline.Add(time.Hour), settings)
	connect.AssertEqual(t, change, networkFounderSweepNone)
}

// The markets the cutoff migration reads as paid on revenue alone are the
// ones the model's conversion check reads, so a trial converts on exactly the
// payments that made a network a Founder at the cutoff; and the cutoff's card
// gate is the dashboard's.
func TestNetworkFounderPaidMarketsMatchTheCutoff(t *testing.T) {
	match := regexp.MustCompile(`ELSE renewal\.market IN \(([^)]*)\)`).FindStringSubmatch(server.NetworkFounderCutoffSql)
	if match == nil {
		t.Fatal("the cutoff names no plain paid markets")
	}
	cutoffMarkets := []string{}
	for _, quoted := range strings.Split(match[1], ",") {
		cutoffMarkets = append(cutoffMarkets, strings.Trim(strings.TrimSpace(quoted), "'"))
	}
	modelMarkets := networkFounderPlainPaidMarkets()
	slices.Sort(cutoffMarkets)
	slices.Sort(modelMarkets)
	connect.AssertEqual(t, cutoffMarkets, modelMarkets)
	// the trials the cutoff leaves out as payment sheets with no card are the
	// dashboard's: credited by the reconcile before the card check deployed
	gate := subscriptionMetricsParseStripeTrialCardGate(SubscriptionMetricsStripeTrialCardGate)
	connect.AssertEqual(t, strings.Contains(server.NetworkFounderCutoffSql, "event.event_time < timestamp '"+gate.Format("2006-01-02 15:04:05")+"'"), true)
	// the cutoff reads the renewals as of 2026-12-06 00:00 UTC (owner,
	// 2026-12-03), never at the migration's run time
	connect.AssertEqual(t, strings.Contains(server.NetworkFounderCutoffSql, "SELECT timestamp '2026-12-06 00:00:00' AS cutoff_time"), true)
	connect.AssertEqual(t, strings.Contains(server.NetworkFounderCutoffSql, "SELECT now() AT TIME ZONE 'utc' AS cutoff_time"), false)
	connect.AssertEqual(t, server.NetworkFounderCutoffTime().Format(time.RFC3339), "2026-12-06T00:00:00Z")
	connect.AssertEqual(t, strings.Contains(server.NetworkFounderCutoffSql, "SELECT timestamp '"+server.NetworkFounderCutoffTime().Format("2006-01-02 15:04:05")+"' AS cutoff_time"), true)
	// the states and bases the cutoff writes are the model's
	for _, value := range []string{
		NetworkFounderStateActive,
		NetworkFounderStatePendingTrial,
		NetworkFounderBasisPaid,
		NetworkFounderBasisTrialConverted,
	} {
		connect.AssertEqual(t, strings.Contains(server.NetworkFounderCutoffSql, "'"+value+"'"), true)
	}
}

// A sales notice names a Founder's Pro payment Pro (Founder); data and other
// items stay as they are.
func TestSalesFounderItem(t *testing.T) {
	connect.AssertEqual(t, SalesFounderItem(SalesProItem(PlanMonthly)), "Pro (Founder) monthly")
	connect.AssertEqual(t, SalesFounderItem(SalesProItem(PlanYearly)), "Pro (Founder) yearly")
	connect.AssertEqual(t, SalesFounderItem(SalesProItem("")), "Pro (Founder)")
	connect.AssertEqual(t, SalesFounderItem("1 TiB data"), "1 TiB data")
	connect.AssertEqual(t, SalesFounderItem("Pro (Founder) monthly"), "Pro (Founder) monthly")
}

// The tools print the plan, the row's state, its cap, and its trial and lapse.
func TestFormatNetworkFounder(t *testing.T) {
	settings := DefaultNetworkFounderSettings()
	connect.AssertEqual(t, strings.Contains(FormatNetworkFounder(nil, NetworkFounderStatus{}, true, settings), "plan: Pro\n"), true)
	row := testNetworkFounderRow(NetworkFounderStatePendingTrial)
	trialEndTime := row.CutoffTime.Add(24 * time.Hour)
	row.TrialMarket = SubscriptionMarketStripe
	row.TrialEndTime = &trialEndTime
	text := FormatNetworkFounder(row, NetworkFounderStatus{Row: row}, true, settings)
	for _, line := range []string{
		"plan: Pro",
		"founder state: pending_trial",
		"founder proxy limit: 1000",
		"cutoff: 2026-12-06T00:00:00Z",
		"trial at the cutoff: stripe",
		// a free period ending the day after the cutoff, plus 30 days
		"converts by 2027-01-06T00:00:00Z",
	} {
		connect.AssertEqual(t, strings.Contains(text, line), true)
	}
	active := testNetworkFounderRow(NetworkFounderStateActive)
	connect.AssertEqual(t, strings.HasPrefix(FormatNetworkFounder(active, NetworkFounderStatus{Row: active, Founder: true, ProxyLimit: 1000}, true, settings), "plan: Pro (Founder)\n"), true)
}
