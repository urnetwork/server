// Provider intent outages (provider_intent_outage.go): which outages the rule
// leaves out, how the floor is judged without them, the trial after a return,
// and what redis tells of a client that went away.
package model

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// a use begins with the earliest outage of the window, covers those that begin
// within a day of its end, and is over seven days after it by the outage's own
// end
func TestProviderIntentExcusableOutages(t *testing.T) {
	end := providerIntentTestStart
	outage := func(start time.Duration, duration time.Duration) ProviderIntentOutage {
		return ProviderIntentOutage{StartTime: end.Add(start), EndTime: end.Add(start + duration)}
	}
	maxBlockNumber := reliabilityBlockNumber(end)
	minBlockNumber := maxBlockNumber - 720
	day := 24 * time.Hour
	earlier := outage(-20*time.Hour, 2*time.Hour)
	first := outage(-11*time.Hour, 3*time.Hour)
	second := outage(-4*time.Hour, 2*time.Hour)
	for _, c := range []struct {
		outages    []ProviderIntentOutage
		excuseTime time.Time
		excused    []ProviderIntentOutage
		use        time.Time
		reasonText string
	}{
		{nil, time.Time{}, nil, time.Time{}, "no outage"},
		{[]ProviderIntentOutage{first}, time.Time{}, []ProviderIntentOutage{first}, first.EndTime, "a first use"},
		{[]ProviderIntentOutage{first, second}, time.Time{}, []ProviderIntentOutage{first, second}, first.EndTime, "two in one window"},
		{[]ProviderIntentOutage{earlier, first}, time.Time{}, []ProviderIntentOutage{first}, first.EndTime, "one that the window does not reach dates nothing"},
		{[]ProviderIntentOutage{first, second}, first.EndTime, []ProviderIntentOutage{first, second}, first.EndTime, "a later judgment of the use"},
		{[]ProviderIntentOutage{second}, second.StartTime.Add(-day + time.Second), []ProviderIntentOutage{second}, second.StartTime.Add(-day + time.Second), "it begins within the day"},
		{[]ProviderIntentOutage{second}, second.StartTime.Add(-day), nil, time.Time{}, "it begins after the day"},
		{[]ProviderIntentOutage{first, second}, second.EndTime, []ProviderIntentOutage{second}, second.EndTime, "one that ended before the use stays refused"},
		{[]ProviderIntentOutage{second}, second.EndTime.Add(-7*day + time.Second), nil, time.Time{}, "it ends before the seven days are over"},
		{[]ProviderIntentOutage{second}, second.EndTime.Add(-7 * day), []ProviderIntentOutage{second}, second.EndTime, "it ends seven days after"},
	} {
		state := &ProviderIntentState{Status: ProviderIntentStatusQualified, Outages: c.outages, OutageExcuseTime: c.excuseTime}
		excused, use := state.excusableOutages(minBlockNumber, maxBlockNumber)
		if len(excused) != len(c.excused) || !use.Equal(c.use) {
			t.Fatalf("%s: %+v of the use %s", c.reasonText, excused, use)
		}
		for i := range excused {
			connect.AssertEqual(t, excused[i], c.excused[i])
		}
	}
}

// The floor without the outages counts the usable blocks that no span covers:
// an outage that overlaps a hold is taken out once, a block that a platform event
// took out is not taken out again, and too few blocks to judge are no pass.
func TestProviderIntentJudgeWithoutOutages(t *testing.T) {
	end := providerIntentTestStart.Truncate(ReliabilityBlockDuration)
	maxBlockNumber := reliabilityBlockNumber(end)
	minBlockNumber := maxBlockNumber - 720
	at := func(blocks int) time.Time {
		return reliabilityBlockTime(minBlockNumber + int64(blocks))
	}
	hold := func(start int, end int) ProviderIntentLimitHold {
		return ProviderIntentLimitHold{StartTime: at(start), EndTime: at(end)}
	}
	outage := func(start int, end int) ProviderIntentOutage {
		return ProviderIntentOutage{StartTime: at(start), EndTime: at(end)}
	}
	use := at(500)
	for _, c := range []struct {
		validBlockCount float64
		holds           []ProviderIntentLimitHold
		outages         []ProviderIntentOutage
		// blocks a platform event took out
		eventStart int
		eventEnd   int
		excused    bool
		unjudged   bool
		reasonText string
	}{
		{320, nil, []ProviderIntentOutage{outage(100, 500)}, 0, 0, true, false, "steady outside the outage"},
		{224, nil, []ProviderIntentOutage{outage(100, 500)}, 0, 0, true, false, "70% of the 320 blocks outside it"},
		{223, nil, []ProviderIntentOutage{outage(100, 500)}, 0, 0, false, false, "under 70% of them"},
		// 200 blocks are left; two counts added would leave 100
		{139, []ProviderIntentLimitHold{hold(100, 300)}, []ProviderIntentOutage{outage(200, 620)}, 0, 0, false, false, "a hold and an outage that overlap"},
		{140, []ProviderIntentLimitHold{hold(100, 300)}, []ProviderIntentOutage{outage(200, 620)}, 0, 0, true, false, "a hold and an outage that overlap, steady"},
		// 320 blocks are left; the event's 300 taken off again would leave 20
		{100, nil, []ProviderIntentOutage{outage(100, 500)}, 150, 450, false, false, "a platform event within the outage"},
		{0, nil, []ProviderIntentOutage{outage(0, 706)}, 0, 0, false, true, "14 blocks are left"},
		{14, nil, []ProviderIntentOutage{outage(0, 706)}, 0, 0, false, true, "14 steady blocks are left"},
		{15, nil, []ProviderIntentOutage{outage(0, 705)}, 0, 0, true, false, "15 steady blocks are left"},
	} {
		usableBlockNumbers := []int64{}
		for block := range 720 {
			if c.eventStart <= block && block < c.eventEnd {
				continue
			}
			usableBlockNumbers = append(usableBlockNumbers, minBlockNumber+int64(block))
		}
		weight := c.validBlockCount / float64(len(usableBlockNumbers))
		evidence := &providerIntentEvidence{
			ReliabilityWeight:          &weight,
			ReliabilityMinimum:         0.7,
			ReliabilityValidBlockCount: c.validBlockCount,
			ReliabilityMinBlockNumber:  minBlockNumber,
			ReliabilityMaxBlockNumber:  maxBlockNumber,
		}
		evidence.judgeWithoutOutages(c.holds, c.outages, use, usableBlockNumbers)
		if evidence.OutageExcused != c.excused || evidence.OutageUnjudged != c.unjudged {
			t.Fatalf("%s: excused=%t unjudged=%t", c.reasonText, evidence.OutageExcused, evidence.OutageUnjudged)
		}
		connect.AssertEqual(t, evidence.OutageExcuseTime.Equal(use), c.excused)
	}
}

// A qualified client that passes the floor only by the rule goes into a trial
// from its return until a network check passed since then and there is time to
// judge. A pass by the rule records the use, and a failure ends PassedBefore.
func TestProviderIntentOutageChecks(t *testing.T) {
	returnTime := providerIntentTestStart
	now := returnTime.Add(2 * time.Minute)
	low := 0.2
	use := returnTime
	evidence := func(change func(evidence *providerIntentEvidence)) *providerIntentEvidence {
		evidence := &providerIntentEvidence{
			PublicProvider:          true,
			ProbeAttemptCount:       3,
			ProbePassed:             true,
			ClientCreateTime:        now.Add(-30 * 24 * time.Hour),
			ReliabilityWeight:       &low,
			ReliabilityMinimum:      0.7,
			OutageExcused:           true,
			OutageExcuseTime:        use,
			OutageReturnTime:        returnTime,
			OutageReturnProbePassed: true,
		}
		change(evidence)
		return evidence
	}
	noPassSince := func(evidence *providerIntentEvidence) { evidence.OutageReturnProbePassed = false }
	unjudged := func(evidence *providerIntentEvidence) {
		evidence.OutageExcused = false
		evidence.OutageExcuseTime = time.Time{}
		evidence.OutageUnjudged = true
	}
	outages := []ProviderIntentOutage{{StartTime: returnTime.Add(-5 * time.Hour), EndTime: returnTime}}
	qualified := &ProviderIntentState{
		Status:       ProviderIntentStatusQualified,
		AttemptTime:  returnTime.Add(-9 * time.Hour),
		GraceEndTime: returnTime.Add(-8 * time.Hour),
		CheckTime:    returnTime.Add(-4 * time.Hour),
		RecheckTime:  returnTime.Add(-5 * time.Hour),
		Outages:      outages,
	}

	// the window's pass is from before the outage, or nothing is judged yet
	for _, change := range []func(evidence *providerIntentEvidence){noPassSince, unjudged} {
		trial, event, decideSlot := providerIntentCheckState(qualified, evidence(change), now)
		connect.AssertEqual(t, trial.Status, ProviderIntentStatusPending)
		connect.AssertEqual(t, event, providerIntentEventStarted)
		connect.AssertEqual(t, decideSlot, false)
		connect.AssertEqual(t, trial.AttemptTime, returnTime)
		connect.AssertEqual(t, trial.GraceEndTime, returnTime.Add(providerIntentGraceTimeout))
		connect.AssertEqual(t, trial.CheckTime, now)
		connect.AssertEqual(t, trial.PassedBefore, true)
		connect.AssertEqual(t, trial.RecheckTime.IsZero(), true)
		connect.AssertEqual(t, trial.OutageExcuseTime.IsZero(), true)
		connect.AssertEqual(t, len(trial.Outages), 1)
	}
	// a check that comes late starts the hour now
	late := returnTime.Add(3 * time.Hour)
	trial, _, _ := providerIntentCheckState(qualified, evidence(noPassSince), late)
	connect.AssertEqual(t, trial.AttemptTime, late)
	// who provides to nobody fails as before
	failed, event, _ := providerIntentCheckState(qualified, evidence(func(evidence *providerIntentEvidence) {
		evidence.PublicProvider = false
		evidence.OutageReturnProbePassed = false
	}), now)
	connect.AssertEqual(t, event, providerIntentEventRecheckFailed)
	connect.AssertEqual(t, failed.PassedBefore, false)

	// with a pass since the return the use is recorded
	passed, event, _ := providerIntentCheckState(qualified, evidence(func(evidence *providerIntentEvidence) {}), now)
	connect.AssertEqual(t, event, providerIntentEventRecheckPassed)
	connect.AssertEqual(t, passed.OutageExcuseTime, use)

	// the trial's end
	trial, _, _ = providerIntentCheckState(qualified, evidence(noPassSince), now)
	trial.CheckTime = trial.GraceEndTime
	end := trial.GraceEndTime
	next, event, _ := providerIntentCheckState(trial, evidence(func(evidence *providerIntentEvidence) {}), end)
	connect.AssertEqual(t, event, providerIntentEventQualified)
	connect.AssertEqual(t, next.OutageExcuseTime, use)
	connect.AssertEqual(t, len(next.Outages), 1)
	next, event, _ = providerIntentCheckState(trial, evidence(unjudged), end)
	connect.AssertEqual(t, event, providerIntentEventOutageAwaited)
	connect.AssertEqual(t, next.Status, ProviderIntentStatusPending)
	connect.AssertEqual(t, next.CheckTime, end.Add(ProviderIntentGraceExtendTimeout))
	next, event, _ = providerIntentCheckState(trial, evidence(func(evidence *providerIntentEvidence) {
		unjudged(evidence)
		evidence.ProbeAttemptCount = 1
		evidence.ProbePassed = false
	}), end)
	connect.AssertEqual(t, event, providerIntentEventProbeAwaited)
	next, event, decideSlot := providerIntentCheckState(trial, evidence(func(evidence *providerIntentEvidence) {
		evidence.ProbeAttemptCount = 2
		evidence.ProbePassed = false
	}), end)
	connect.AssertEqual(t, event, providerIntentEventFailed)
	connect.AssertEqual(t, decideSlot, true)
	connect.AssertEqual(t, next.PassedBefore, false)
	// failing uses nothing, and the outage stays noted for the next trial
	connect.AssertEqual(t, next.OutageExcuseTime.IsZero(), true)
	connect.AssertEqual(t, len(next.Outages), 1)
	connect.AssertEqual(t, len(next.nextAttempt(end).Outages), 1)
}

// Another outage in the trial after a return gives the client its hour again,
// at most a day from the trial's start and only when the rule covers it.
func TestProviderIntentOutageInATrial(t *testing.T) {
	start := providerIntentTestStart
	trial := func(excuseTime time.Time) *ProviderIntentState {
		state := newProviderIntentAttempt(start)
		state.PassedBefore = true
		state.OutageExcuseTime = excuseTime
		return state
	}
	returned := func(state *ProviderIntentState, seen time.Duration, back time.Duration) *ProviderIntentState {
		stored := &providerIntentStored{
			state:        state,
			passedBefore: state.passedBefore(),
			presentTime:  start.Add(seen).Add(testingProviderIntentOutagePresenceTimeout),
			excuseTime:   state.OutageExcuseTime,
		}
		return stored.returnState(state, testingProviderIntentOutagePresenceTimeout, start.Add(back))
	}
	next := returned(trial(time.Time{}), 20*time.Minute, 3*time.Hour)
	connect.AssertEqual(t, next.GraceEndTime, start.Add(4*time.Hour))
	connect.AssertEqual(t, next.CheckTime, start.Add(3*time.Hour))
	connect.AssertEqual(t, next.AttemptTime, start)
	connect.AssertEqual(t, next.Outages, []ProviderIntentOutage{{StartTime: start.Add(20 * time.Minute), EndTime: start.Add(3 * time.Hour)}})

	// the day bounds it, and after the day nothing is added
	connect.AssertEqual(t, returned(trial(time.Time{}), 22*time.Hour, 23*time.Hour+30*time.Minute).GraceEndTime, start.Add(24*time.Hour))
	connect.AssertEqual(t, returned(trial(time.Time{}), 24*time.Hour, 25*time.Hour).GraceEndTime, start.Add(24*time.Hour))
	past := trial(time.Time{})
	past.GraceEndTime = start.Add(24 * time.Hour)
	connect.AssertEqual(t, returned(past, 26*time.Hour, 27*time.Hour).CheckTime, start)

	// used up: the outage is noted and the hour stays as it was
	used := returned(trial(start.Add(-3*24*time.Hour)), 20*time.Minute, 3*time.Hour)
	connect.AssertEqual(t, used.GraceEndTime, start.Add(time.Hour))
	connect.AssertEqual(t, len(used.Outages), 1)

	// a client in its first trial, and a failed one, note nothing
	first := newProviderIntentAttempt(start)
	connect.AssertEqual(t, returned(first, 20*time.Minute, 3*time.Hour) == first, true)
	failed := &ProviderIntentState{Status: ProviderIntentStatusNormal, AttemptTime: start}
	connect.AssertEqual(t, returned(failed, 20*time.Minute, 3*time.Hour) == failed, true)
}

// The scripts read PassedBefore from the json, and no string of the client's can
// spell it. A record without the rule's fields is written as before.
func TestProviderIntentPassedBeforeMarker(t *testing.T) {
	state := newProviderIntentAttempt(providerIntentTestStart)
	for _, appVersion := range []string{
		`"passed_before":true`,
		`x","passed_before":true,"y":"`,
		`\"passed_before\":true`,
		`\","passed_before":true`,
	} {
		state.AppVersion = appVersion
		if strings.Contains(state.record(), providerIntentPassedBeforeMarker) {
			t.Fatalf("an app version spells the marker: %s", state.record())
		}
	}
	state.PassedBefore = true
	connect.AssertEqual(t, strings.Contains(state.record(), providerIntentPassedBeforeMarker), true)

	stateJson, err := json.Marshal(&ProviderIntentState{Status: ProviderIntentStatusQualified})
	connect.AssertEqual(t, err, nil)
	for _, field := range []string{"outage", "passed_before", "expire_time"} {
		connect.AssertEqual(t, strings.Contains(string(stateJson), field), false)
	}
}

// The outages kept are the newest that a window can reach.
func TestProviderIntentOutagesKept(t *testing.T) {
	now := providerIntentTestStart
	outages := []ProviderIntentOutage{}
	for i := range providerIntentOutageMaxCount + 5 {
		start := now.Add(time.Duration(i-60) * 10 * time.Minute)
		outages = append(outages, ProviderIntentOutage{StartTime: start, EndTime: start.Add(7 * time.Minute)})
	}
	kept := pruneProviderIntentOutages(outages, now)
	connect.AssertEqual(t, len(kept), providerIntentOutageMaxCount)
	connect.AssertEqual(t, kept[len(kept)-1], outages[len(outages)-1])
	last := kept[len(kept)-1].EndTime
	connect.AssertEqual(t, len(pruneProviderIntentOutages(kept, last.Add(providerIntentLimitHoldRetention-time.Second))), 1)
	connect.AssertEqual(t, len(pruneProviderIntentOutages(kept, last.Add(providerIntentLimitHoldRetention))), 0)
	// the state's keys outlive the longest outage, and a use its interval
	connect.AssertEqual(t, providerIntentOutageMaxDuration < providerIntentStateKeyTtl, true)
	connect.AssertEqual(t, providerIntentOutageInterval+providerIntentLimitHoldRetention < providerIntentOutageExcuseRetention, true)
}

// The away entry of a client, zero for none.
func testingProviderIntentAwayTime(ctx context.Context, networkId server.Id, clientId server.Id) (awayTime time.Time) {
	server.Redis(ctx, func(r server.RedisClient) {
		scoreMs, err := r.ZScore(ctx, providerIntentAwayKey(networkId), string(clientId.Bytes())).Result()
		if err == server.RedisNil {
			return
		}
		server.Raise(err)
		awayTime = time.UnixMilli(int64(scoreMs)).UTC()
	})
	return
}

// Runs one write for another client of the network, which drops what expired.
func testingProviderIntentOtherWrite(ctx context.Context, networkId server.Id, now time.Time) {
	connectProviderIntentAt(ctx, networkId, server.NewId(), testingProviderIntentOutagePresenceTimeout, now)
}

// Another client's write notes who went away: a client that had passed, also in
// the trial after an outage, and nobody that had failed or was in its first
// trial, or whose presence has not ended. The entry goes with the client's next
// presence, by a connection as by a refresh.
func TestProviderIntentAwayEntries(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		start := server.NowUtc().Truncate(time.Millisecond).Add(-24 * time.Hour)
		presenceTimeout := testingProviderIntentOutagePresenceTimeout
		presenceEnd := start.Add(presenceTimeout)
		attempt := func(status ProviderIntentStatus, passedBefore bool) *ProviderIntentState {
			state := newProviderIntentAttempt(start)
			state.Status = status
			state.PassedBefore = passedBefore
			// no string of the client's makes it one that had passed
			state.AppVersion = providerIntentPassedBeforeMarker
			return state
		}
		for _, c := range []struct {
			state      *ProviderIntentState
			away       bool
			reasonText string
		}{
			{attempt(ProviderIntentStatusQualified, false), true, "qualified"},
			{attempt(ProviderIntentStatusPending, true), true, "in the trial after an outage"},
			{attempt(ProviderIntentStatusPending, false), false, "in its first trial"},
			{attempt(ProviderIntentStatusNormal, false), false, "on a normal slot"},
			{attempt(ProviderIntentStatusOverLimit, false), false, "over the limit"},
		} {
			networkId := testingProviderIntentNetwork(ctx)
			clientId := server.NewId()
			testingSetProviderIntentState(t, ctx, networkId, clientId, c.state, presenceTimeout, start)
			testingProviderIntentOtherWrite(ctx, networkId, presenceEnd.Add(-time.Millisecond))
			if !testingProviderIntentAwayTime(ctx, networkId, clientId).IsZero() {
				t.Fatalf("%s: noted as away while there", c.reasonText)
			}
			testingProviderIntentOtherWrite(ctx, networkId, presenceEnd.Add(time.Minute))
			if awayTime := testingProviderIntentAwayTime(ctx, networkId, clientId); awayTime.Equal(presenceEnd) != c.away {
				t.Fatalf("%s: away since %s", c.reasonText, awayTime)
			}
			if !c.away {
				continue
			}
			// a refresh puts the presence back, and the entry goes
			observeProviderIntentAt(ctx, networkId, clientId, presenceTimeout, presenceEnd.Add(2*time.Minute))
			connect.AssertEqual(t, testingProviderIntentAwayTime(ctx, networkId, clientId).IsZero(), true)
			// it was there, so a later connection ends no outage since the first
			// presence
			result := connectProviderIntentAt(ctx, networkId, clientId, presenceTimeout, presenceEnd.Add(3*time.Minute))
			connect.AssertEqual(t, len(result.State.Outages), 0)

			// a connection drops its own ended presence and leaves no entry
			lastSeen := presenceEnd.Add(3 * time.Minute)
			result = connectProviderIntentAt(ctx, networkId, clientId, presenceTimeout, lastSeen.Add(4*time.Hour))
			connect.AssertEqual(t, result.State.Outages, []ProviderIntentOutage{{StartTime: lastSeen, EndTime: lastSeen.Add(4 * time.Hour)}})
			connect.AssertEqual(t, testingProviderIntentAwayTime(ctx, networkId, clientId).IsZero(), true)
		}

		// the record expired, the presence did not: nobody went away
		networkId := testingProviderIntentNetwork(ctx)
		clientId := server.NewId()
		testingSetProviderIntentState(t, ctx, networkId, clientId, attempt(ProviderIntentStatusQualified, false), 20*time.Hour, start)
		testingProviderIntentOtherWrite(ctx, networkId, start.Add(9*time.Hour))
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, start.Add(9*time.Hour)) == nil, true)
		connect.AssertEqual(t, testingProviderIntentAwayTime(ctx, networkId, clientId).IsZero(), true)
	})
}

// What a connection finds after an outage: one outage for two connections at
// once, also when another client's write dropped the record and the presence,
// when the whole network was away, and when only a connection without intent came
// between; none after more than three days.
func TestProviderIntentOutageIsNotedOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer Testing_SetEnforceConcurrentClients(true)()
		presenceTimeout := testingProviderIntentOutagePresenceTimeout
		start := server.NowUtc().Truncate(time.Millisecond).Add(-4 * 24 * time.Hour)
		for _, c := range []struct {
			away       time.Duration
			otherWrite bool
			// the client was connected in between without provide intent, which is
			// written to the peer registry alone
			withoutIntent bool
			noted         bool
		}{
			{5 * time.Hour, false, false, true},
			{5 * time.Hour, true, false, true},
			{5 * time.Hour, false, true, true},
			{5 * time.Hour, true, true, true},
			{30 * time.Hour, false, false, true},
			{30 * time.Hour, true, false, true},
			{72 * time.Hour, false, false, true},
			{72 * time.Hour, true, false, true},
			{72*time.Hour + time.Second, false, false, false},
			{72*time.Hour + time.Second, true, false, false},
		} {
			networkId := testingProviderIntentNetwork(ctx)
			clientId := server.NewId()
			state := newProviderIntentAttempt(start)
			state.Status = ProviderIntentStatusQualified
			testingSetProviderIntentState(t, ctx, networkId, clientId, state, presenceTimeout, start)
			if c.otherWrite {
				testingProviderIntentOtherWrite(ctx, networkId, start.Add(4*time.Hour))
				if 8*time.Hour < c.away {
					testingProviderIntentOtherWrite(ctx, networkId, start.Add(c.away-time.Hour))
				}
			}
			if c.withoutIntent {
				AddNetworkPeer(ctx, networkId, &NetworkPeer{ClientId: clientId}, server.NewId(), time.Hour)
			}
			returnTime := start.Add(c.away)
			first := connectProviderIntentAt(ctx, networkId, clientId, presenceTimeout, returnTime).State
			second := connectProviderIntentAt(ctx, networkId, clientId, presenceTimeout, returnTime).State
			for _, returned := range []*ProviderIntentState{first, second} {
				if !c.noted {
					connect.AssertEqual(t, len(returned.Outages), 0)
					continue
				}
				connect.AssertEqual(t, returned.Outages, []ProviderIntentOutage{{StartTime: start, EndTime: returnTime}})
				connect.AssertEqual(t, returned.passedBefore(), true)
			}
		}

		// a whole network that is away writes nothing: its keys last until the
		// longest outage is over
		networkId := testingProviderIntentNetwork(ctx)
		clientId := server.NewId()
		state := newProviderIntentAttempt(start)
		state.Status = ProviderIntentStatusQualified
		testingSetProviderIntentState(t, ctx, networkId, clientId, state, presenceTimeout, start)
		observeProviderIntentAt(ctx, networkId, clientId, presenceTimeout, start.Add(time.Minute))
		server.Redis(ctx, func(r server.RedisClient) {
			for _, key := range []string{providerIntentKey(networkId), providerIntentExpireKey(networkId), providerIntentPresentKey(networkId)} {
				ttl, err := r.TTL(ctx, key).Result()
				server.Raise(err)
				if ttl <= providerIntentOutageMaxDuration {
					t.Fatalf("a key lives for %s", ttl)
				}
			}
		})
	})
}

// A use is remembered apart from the record: after the record expired, and after
// a release without the rule dropped its fields. Then nothing is left out, and
// the use stays used.
func TestProviderIntentOutageUseOutlivesTheRecord(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		presenceTimeout := testingProviderIntentOutagePresenceTimeout
		start := server.NowUtc().Truncate(time.Millisecond).Add(-3 * 24 * time.Hour)
		// the day of the use is over, and its seven days are not
		use := start.Add(-30 * time.Hour)
		for _, oldRelease := range []bool{false, true} {
			networkId := testingProviderIntentNetwork(ctx)
			clientId := server.NewId()
			state := newProviderIntentAttempt(start)
			state.Status = ProviderIntentStatusQualified
			state.OutageExcuseTime = use
			state.Outages = []ProviderIntentOutage{{StartTime: use.Add(-5 * time.Hour), EndTime: use}}
			testingSetProviderIntentState(t, ctx, networkId, clientId, state, presenceTimeout, start)
			returnTime := start.Add(48 * time.Hour)
			if oldRelease {
				returnTime = start.Add(2 * time.Minute)
				server.Redis(ctx, func(r server.RedisClient) {
					server.Raise(r.HSet(ctx, providerIntentKey(networkId), string(clientId.Bytes()), (&ProviderIntentState{
						Status:       ProviderIntentStatusQualified,
						AttemptTime:  start,
						GraceEndTime: start.Add(time.Hour),
						CheckTime:    start.Add(4 * time.Hour),
					}).record()).Err())
				})
			}
			returned := connectProviderIntentAt(ctx, networkId, clientId, presenceTimeout, returnTime).State
			connect.AssertEqual(t, returned.OutageExcuseTime, use)
			if oldRelease {
				connect.AssertEqual(t, len(returned.Outages), 0)
			} else {
				// two days later: the outage is noted, and the rule is used up
				connect.AssertEqual(t, len(returned.Outages), 1)
				excused, _ := returned.excusableOutages(reliabilityBlockNumber(returnTime)-720, reliabilityBlockNumber(returnTime))
				connect.AssertEqual(t, len(excused), 0)
			}
		}
	})
}

// A record that noted an outage is stored while a window can reach it, but is in
// force no longer than any other: the client starts a new attempt after that, with
// its outages.
func TestProviderIntentOutagesOutlastTheRecord(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		presenceTimeout := testingProviderIntentOutagePresenceTimeout
		start := server.NowUtc().Truncate(time.Millisecond).Add(-24 * time.Hour)
		networkId := testingProviderIntentNetwork(ctx)
		clientId := server.NewId()
		firstOutage := ProviderIntentOutage{StartTime: start.Add(-11 * time.Hour), EndTime: start}
		state := newProviderIntentAttempt(start)
		state.PassedBefore = true
		state.Outages = []ProviderIntentOutage{firstOutage}
		testingSetProviderIntentState(t, ctx, networkId, clientId, state, presenceTimeout, start)
		expireTime := start.Add(DefaultProviderIntentSettings().AttemptAllowance)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, expireTime.Add(-time.Second)) != nil, true)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, expireTime) == nil, true)
		connect.AssertEqual(t, observeProviderIntentAt(ctx, networkId, clientId, 0, expireTime) == nil, true)

		testingProviderIntentOtherWrite(ctx, networkId, expireTime.Add(time.Minute))
		returnTime := expireTime.Add(10 * time.Minute)
		result := connectProviderIntentAt(ctx, networkId, clientId, presenceTimeout, returnTime)
		connect.AssertEqual(t, result.AttemptStarted, true)
		connect.AssertEqual(t, result.State.AttemptTime, returnTime)
		connect.AssertEqual(t, result.State.PassedBefore, true)
		connect.AssertEqual(t, len(result.State.Outages), 2)
		connect.AssertEqual(t, result.State.Outages[0], firstOutage)
		connect.AssertEqual(t, result.State.Outages[1].EndTime, returnTime)
	})
}
