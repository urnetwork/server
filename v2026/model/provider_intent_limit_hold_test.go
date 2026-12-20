// Provider intent limit holds: the spans in which the client limit of an
// earlier release turned a client away, and the reliability floor that judges
// the rest of the window. No release records a hold any more; the holds
// recorded are kept and judged until they age out. The pure tests use explicit
// clocks; the redis test runs a connection.
package model

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A connection let in within a hold ends the hold there, a hold that starts at
// or after the admission (another service's clock) is dropped, and a client
// never held has none.
func TestProviderIntentLimitHoldsEndWhenAConnectionIsAdmitted(t *testing.T) {
	start := providerIntentTestStart
	returnTime := start.Add(3 * time.Hour)
	holds := []ProviderIntentLimitHold{
		{StartTime: start, EndTime: start.Add(time.Hour)},
		{StartTime: returnTime, EndTime: returnTime.Add(25 * time.Minute)},
	}

	admitTime := returnTime.Add(10 * time.Minute)
	admitted := providerIntentLimitHoldsAdmitted(holds, admitTime)
	connect.AssertEqual(t, admitted, []ProviderIntentLimitHold{
		{StartTime: start, EndTime: start.Add(time.Hour)},
		{StartTime: returnTime, EndTime: admitTime},
	})
	// the given holds are not changed
	connect.AssertEqual(t, holds[1].EndTime, returnTime.Add(25*time.Minute))

	connect.AssertEqual(t, len(providerIntentLimitHoldsAdmitted(holds, returnTime)), 1)
	if providerIntentLimitHoldsAdmitted(nil, admitTime) != nil {
		t.Fatal("a client never held has holds")
	}
}

// Holds are kept while a reliability window can reach them, and at most
// providerIntentLimitHoldMaxCount of them, the newest.
func TestProviderIntentLimitHoldsKeptWhileAWindowReachesThem(t *testing.T) {
	start := providerIntentTestStart
	end := start.Add(25 * time.Minute)
	holds := []ProviderIntentLimitHold{{StartTime: start, EndTime: end}}

	connect.AssertEqual(t, len(pruneProviderIntentLimitHolds(holds, end.Add(providerIntentLimitHoldRetention-time.Second))), 1)
	if pruneProviderIntentLimitHolds(holds, end.Add(providerIntentLimitHoldRetention)) != nil {
		t.Fatal("a hold outlived its retention")
	}
	// the retention covers the 12 hour window with margin for the score's lag
	if providerIntentLimitHoldRetention <= ClientLookbacks[providerIntentReliabilityLookbackIndex] {
		t.Fatalf("retention %s does not outlast the reliability window", providerIntentLimitHoldRetention)
	}

	// separate holds, one every half hour: the newest are kept
	var many []ProviderIntentLimitHold
	holdTime := start
	for range providerIntentLimitHoldMaxCount + 5 {
		many = append(many, ProviderIntentLimitHold{StartTime: holdTime, EndTime: holdTime.Add(10 * time.Minute)})
		holdTime = holdTime.Add(30 * time.Minute)
	}
	kept := pruneProviderIntentLimitHolds(many, holdTime)
	connect.AssertEqual(t, len(kept), providerIntentLimitHoldMaxCount)
	connect.AssertEqual(t, kept[len(kept)-1], many[len(many)-1])
	connect.AssertEqual(t, kept[0], many[5])
}

// A hold counts the reliability blocks of the window it covers whole.
func TestProviderIntentLimitHeldBlockCount(t *testing.T) {
	blockStart := providerIntentTestStart.Truncate(ReliabilityBlockDuration)
	blockNumber := reliabilityBlockNumber(blockStart)
	hold := func(start time.Duration, end time.Duration) ProviderIntentLimitHold {
		return ProviderIntentLimitHold{StartTime: blockStart.Add(start), EndTime: blockStart.Add(end)}
	}

	// ten whole blocks
	holds := []ProviderIntentLimitHold{hold(0, 10*time.Minute)}
	connect.AssertEqual(t, providerIntentLimitHeldBlockCount(holds, blockNumber-100, blockNumber+100), int64(10))
	// blocks the client was let in for part of are not held
	holds = []ProviderIntentLimitHold{hold(time.Second, 10*time.Minute-time.Second)}
	connect.AssertEqual(t, providerIntentLimitHeldBlockCount(holds, blockNumber-100, blockNumber+100), int64(8))
	// only the window's blocks count
	holds = []ProviderIntentLimitHold{hold(0, 10*time.Minute)}
	connect.AssertEqual(t, providerIntentLimitHeldBlockCount(holds, blockNumber+2, blockNumber+5), int64(3))
	connect.AssertEqual(t, providerIntentLimitHeldBlockCount(holds, blockNumber+10, blockNumber+20), int64(0))
	// several holds add up
	holds = []ProviderIntentLimitHold{hold(0, 10*time.Minute), hold(time.Hour, 2*time.Hour)}
	connect.AssertEqual(t, providerIntentLimitHeldBlockCount(holds, blockNumber, blockNumber+720), int64(70))
	connect.AssertEqual(t, providerIntentLimitHeldBlockCount(nil, blockNumber, blockNumber+720), int64(0))
}

// The reliability floor judges the score over the blocks in which the limit
// did not hold the client off: a provider valid whenever it was let in passes
// whatever the hold, one that is unreliable when let in still fails, and a
// window held whole has no history to judge.
func TestProviderIntentReliabilityFloorTakesOutLimitHolds(t *testing.T) {
	now := providerIntentTestStart
	// a 12 hour window of 721 blocks; 7 hours (420 blocks) of it held
	const windowBlockCount = 721
	const heldBlockCount = 420
	maxBlockNumber := reliabilityBlockNumber(now) + 1
	minBlockNumber := maxBlockNumber - windowBlockCount
	evidence := func(validBlockCount float64, heldBlockCount int64) *providerIntentEvidence {
		weight := validBlockCount / windowBlockCount
		return &providerIntentEvidence{
			PublicProvider:             true,
			ProbeAttempted:             true,
			ProbePassed:                true,
			ClientCreateTime:           now.Add(-30 * 24 * time.Hour),
			ReliabilityWeight:          &weight,
			ReliabilityMinimum:         0.7,
			ReliabilityValidBlockCount: validBlockCount,
			ReliabilityMinBlockNumber:  minBlockNumber,
			ReliabilityMaxBlockNumber:  maxBlockNumber,
			ReliabilityHeldBlockCount:  heldBlockCount,
		}
	}
	cases := []struct {
		evidence     *providerIntentEvidence
		qualifies    bool
		holdExcused  bool
		reasonText   string
		unheldWeight float64
	}{
		{evidence(301, heldBlockCount), true, true, "valid whenever let in", 1},
		{evidence(301, 0), false, false, "the same score with no holds", 301.0 / windowBlockCount},
		{evidence(211, heldBlockCount), true, true, "70% of the time let in", 211.0 / 301},
		{evidence(210, heldBlockCount), false, false, "under 70% of the time let in", 210.0 / 301},
		{evidence(120, heldBlockCount), false, false, "unreliable when let in", 120.0 / 301},
		{evidence(0, heldBlockCount), false, false, "never valid when let in", 0},
		{evidence(650, 0), true, false, "reliable with no holds", 650.0 / windowBlockCount},
		{evidence(650, 30), true, false, "reliable on its own score", 650.0 / 691},
	}
	for _, c := range cases {
		if c.evidence.qualifies(now) != c.qualifies {
			t.Fatalf("%s: qualifies=%t", c.reasonText, !c.qualifies)
		}
		if c.evidence.requalifies(now) != c.qualifies {
			t.Fatalf("%s: requalifies=%t", c.reasonText, !c.qualifies)
		}
		if c.evidence.reliabilityHoldExcused(now) != c.holdExcused {
			t.Fatalf("%s: hold excused=%t", c.reasonText, !c.holdExcused)
		}
		weight, judged := c.evidence.unheldReliabilityWeight()
		connect.AssertEqual(t, judged, true)
		if diff := weight - c.unheldWeight; diff < -1e-9 || 1e-9 < diff {
			t.Fatalf("%s: unheld weight %g, want %g", c.reasonText, weight, c.unheldWeight)
		}
	}

	// held for every usable block: nothing to judge, like a missing score
	whole := evidence(0, windowBlockCount)
	_, judged := whole.unheldReliabilityWeight()
	connect.AssertEqual(t, judged, false)
	connect.AssertEqual(t, whole.qualifies(now), true)
	// with platform-excused blocks the usable blocks come from the score (200
	// here, not the window's 721), so a hold over all of them leaves nothing
	excused := evidence(100, 200)
	excusedWeight := 100.0 / 200
	excused.ReliabilityWeight = &excusedWeight
	_, judged = excused.unheldReliabilityWeight()
	connect.AssertEqual(t, judged, false)
	connect.AssertEqual(t, excused.qualifies(now), true)

	// a client counted valid in a block it was also held (a hold decided while
	// its connection was still open) is never more than whole
	overlap := evidence(400, heldBlockCount)
	weight, _ := overlap.unheldReliabilityWeight()
	connect.AssertEqual(t, weight, 1.0)

	// the floor still applies only with 12 hours of history
	young := evidence(10, 0)
	young.ClientCreateTime = now.Add(-time.Hour)
	connect.AssertEqual(t, young.qualifies(now), true)
	// and a client without a score is not judged
	missing := evidence(0, heldBlockCount)
	missing.ReliabilityWeight = nil
	connect.AssertEqual(t, missing.qualifies(now), true)
	connect.AssertEqual(t, missing.reliabilityHoldExcused(now), false)

	// the probe judgment is unchanged: a held provider without a passing probe fails
	untested := evidence(301, heldBlockCount)
	untested.ProbePassed = false
	connect.AssertEqual(t, untested.qualifies(now), false)
	connect.AssertEqual(t, untested.requalifies(now), false)
}

// Every state a check or a connection moves a client to keeps its holds, so a
// re-check of a recovered provider still judges the window without them.
func TestProviderIntentStatesKeepLimitHolds(t *testing.T) {
	start := providerIntentTestStart
	holds := []ProviderIntentLimitHold{{StartTime: start.Add(-7 * time.Hour), EndTime: start.Add(-6 * time.Hour)}}
	qualifying := &providerIntentEvidence{PublicProvider: true, ProbeAttempted: true, ProbePassed: true}
	failing := &providerIntentEvidence{PublicProvider: true, ProbeAttempted: true, ProbePassed: false}

	pending := newProviderIntentAttempt(start)
	pending.LimitHolds = holds
	graceEndTime := pending.GraceEndTime
	inGrace, _ := providerIntentCheckState(pending, &providerIntentEvidence{}, start)
	connect.AssertEqual(t, inGrace.LimitHolds, holds)
	extended, _ := providerIntentCheckState(pending, &providerIntentEvidence{PublicProvider: true}, graceEndTime)
	connect.AssertEqual(t, extended.LimitHolds, holds)
	qualified, event := providerIntentCheckState(pending, qualifying, graceEndTime)
	connect.AssertEqual(t, event, providerIntentEventQualified)
	connect.AssertEqual(t, qualified.LimitHolds, holds)
	failed, event := providerIntentCheckState(pending, failing, graceEndTime)
	connect.AssertEqual(t, event, providerIntentEventFailed)
	connect.AssertEqual(t, failed.LimitHolds, holds)

	recheckTime := qualified.CheckTime
	requalified, event := providerIntentCheckState(qualified, qualifying, recheckTime)
	connect.AssertEqual(t, event, providerIntentEventRecheckPassed)
	connect.AssertEqual(t, requalified.LimitHolds, holds)
	unqualified, event := providerIntentCheckState(qualified, failing, recheckTime)
	connect.AssertEqual(t, event, providerIntentEventRecheckFailed)
	connect.AssertEqual(t, unqualified.LimitHolds, holds)

	waiting, _ := providerIntentCheckState(unqualified, &providerIntentEvidence{}, recheckTime)
	connect.AssertEqual(t, waiting.LimitHolds, holds)
	restarted, event := providerIntentCheckState(unqualified, &providerIntentEvidence{}, unqualified.CheckTime)
	connect.AssertEqual(t, event, providerIntentEventStarted)
	connect.AssertEqual(t, restarted.LimitHolds, holds)

	// a connection that starts a new attempt keeps them too
	connected, started := providerIntentConnectState(unqualified, unqualified.CheckTime)
	connect.AssertEqual(t, started, true)
	connect.AssertEqual(t, connected.LimitHolds, holds)
}

// Records carry the holds; a record from a release without them reads as none.
func TestProviderIntentRecordKeepsLimitHolds(t *testing.T) {
	state := &ProviderIntentState{
		Status:      ProviderIntentStatusOverLimit,
		AttemptTime: providerIntentTestStart,
		CheckTime:   providerIntentTestStart.Add(DefaultProviderIntentSettings().AttemptAllowance),
		LimitHolds: []ProviderIntentLimitHold{
			{StartTime: providerIntentTestStart.Add(time.Hour), EndTime: providerIntentTestStart.Add(time.Hour + 25*time.Minute)},
		},
	}
	record := state.record()
	if record[:len("over_limit ")] != "over_limit " {
		t.Fatalf("record does not lead with its status: %s", record)
	}
	parsed, err := parseProviderIntentRecord(record)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, *parsed, *state)

	// written by a release without holds
	oldRecord := `over_limit {"status":"over_limit","attempt_time":"2026-01-02T03:04:05Z","grace_end_time":"0001-01-01T00:00:00Z","check_time":"2026-01-02T11:04:05Z"}`
	old, err := parseProviderIntentRecord(oldRecord)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, old.Status, ProviderIntentStatusOverLimit)
	if old.LimitHolds != nil {
		t.Fatal("a record without holds has holds")
	}
	// a state without holds writes the same record as that release
	connect.AssertEqual(t, old.record(), oldRecord)
}

// A connection never records a hold, and one let in ends a hold an earlier
// release recorded there. The hold survives the client's new attempt, so its
// next judgment still takes it out of the window.
func TestProviderIntentConnectionEndsARecordedLimitHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		// the network's one normal slot is taken
		testingProviderIntentConnectedClient(ctx, networkId)
		clientId := testingProviderIntentConnectedClient(ctx, networkId)
		start := server.NowUtc().Truncate(time.Millisecond)
		presenceTimeout := 5 * time.Minute
		turnAwayTime := start.Add(-10 * time.Minute)
		testingSetProviderIntentState(t, ctx, networkId, clientId, &ProviderIntentState{
			Status:      ProviderIntentStatusOverLimit,
			AttemptTime: start.Add(-time.Hour),
			CheckTime:   start.Add(-time.Hour).Add(DefaultProviderIntentSettings().AttemptAllowance),
			LimitHolds: []ProviderIntentLimitHold{
				{StartTime: turnAwayTime, EndTime: turnAwayTime.Add(25 * time.Minute)},
			},
		}, 0, start)

		result := connectProviderIntentAt(ctx, networkId, clientId, presenceTimeout, start)
		connect.AssertEqual(t, result.State.LimitHolds, []ProviderIntentLimitHold{
			{StartTime: turnAwayTime, EndTime: start},
		})
		// at the limit, a later connection records nothing new
		result = connectProviderIntentAt(ctx, networkId, clientId, presenceTimeout, start.Add(20*time.Minute))
		connect.AssertEqual(t, result.State.LimitHolds, []ProviderIntentLimitHold{
			{StartTime: turnAwayTime, EndTime: start},
		})

		// the client's next attempt keeps the hold
		attemptTime := start.Add(-time.Hour).Add(DefaultProviderIntentSettings().AttemptAllowance)
		result = connectProviderIntentAt(ctx, networkId, clientId, presenceTimeout, attemptTime)
		connect.AssertEqual(t, result.AttemptStarted, true)
		connect.AssertEqual(t, result.State.Status, ProviderIntentStatusPending)
		connect.AssertEqual(t, result.State.LimitHolds, []ProviderIntentLimitHold{
			{StartTime: turnAwayTime, EndTime: start},
		})
	})
}
