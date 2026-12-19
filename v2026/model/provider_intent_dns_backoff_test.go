// The provider intent back-off of clients whose trials keep failing at the DNS
// step (owner decision 2026-12-13): their re-trials move out from eight hours
// to a day and then three days, any pass ends that, a failure at another step
// keeps the allowance, and a fleet of them that failed together no longer
// re-trials together every eight hours. Before it every failed client tried
// again one allowance (eight hours) after its attempt, whatever it failed at,
// so a fleet of fourteen thousand clients that cannot resolve through their own
// resolvers came back as one wave three times a day and flooded the probes.
//
// These tests drive the state machine and its stores through the calls the
// connections and the check task make, with explicit clocks and no sleeps.
// The tests of the policy's settings are in
// provider_intent_dns_backoff_policy_test.go.
package model

import (
	"context"
	"encoding/json"
	mathrand "math/rand/v2"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// A trial that failed at another step than DNS: probes were attempted and none
// passed, and their failures were not all at the DNS step.
func testingProviderIntentOtherFailureEvidence() *providerIntentEvidence {
	return &providerIntentEvidence{PublicProvider: true, ProbeAttempted: true}
}

// One trial of a client as the stores run it: the intent connection at
// `start` starts the attempt, the check task runs its grace, and the check at
// the end of the grace judges it on `evidence`, which fails it. Returns the
// failed state.
func testingProviderIntentFailedTrial(t testing.TB, state *ProviderIntentState, start time.Time, evidence *providerIntentEvidence) *ProviderIntentState {
	t.Helper()
	pending, started := providerIntentConnectState(state, start)
	if !started {
		t.Fatalf("no trial started at %s", start)
	}
	// the first check requests probe priority and waits for the end of the grace
	pending, _, _ = providerIntentCheckState(pending, &providerIntentEvidence{ProbeCycleReady: true}, start)
	failed, event, _ := providerIntentCheckState(pending, evidence, pending.GraceEndTime)
	if event != providerIntentEventFailed || !failed.Status.Failed() {
		t.Fatalf("the trial at %s did not fail: %s %+v", start, event, failed)
	}
	return failed
}

// The earliest time at which an intent connection of a failed client starts
// its next trial: the client's wait, as its connections see it.
func testingProviderIntentEarliestRetry(t testing.TB, failed *ProviderIntentState) time.Time {
	t.Helper()
	low := failed.AttemptTime
	high := failed.AttemptTime.Add(30 * 24 * time.Hour)
	if _, started := providerIntentConnectState(failed, low); started {
		t.Fatalf("a retry at the failed attempt's start %s", failed.AttemptTime)
	}
	if _, started := providerIntentConnectState(failed, high); !started {
		t.Fatalf("no retry within thirty days of %s", failed.AttemptTime)
	}
	for time.Nanosecond < high.Sub(low) {
		middle := low.Add(high.Sub(low) / 2)
		if _, started := providerIntentConnectState(failed, middle); started {
			high = middle
		} else {
			low = middle
		}
	}
	return high
}

// A never-passing client whose every trial fails at the DNS step tries again
// eight hours after its first trial, as any failed client does, then a day
// after its second, then three days after each later one. A day and three
// days may come up to a quarter early, so clients that failed together come
// back apart, and never late: a client fixed in its wait passes at its next
// trial, at most three days away. Before the back-off every wait was eight
// hours.
func TestProviderIntentDnsOnlyRetrialsMoveOutToADayAndThreeDays(t *testing.T) {
	dnsOnly := testingProviderIntentDnsOnlyEvidence()
	var state *ProviderIntentState
	start := providerIntentTestStart
	waits := []time.Duration{}
	for range 6 {
		failed := testingProviderIntentFailedTrial(t, state, start, dnsOnly)
		retry := testingProviderIntentEarliestRetry(t, failed)
		waits = append(waits, retry.Sub(start))
		state, start = failed, retry
	}
	expectedRanges := [][2]time.Duration{
		{8 * time.Hour, 8 * time.Hour},
		{18 * time.Hour, 24 * time.Hour},
		{54 * time.Hour, 72 * time.Hour},
		{54 * time.Hour, 72 * time.Hour},
		{54 * time.Hour, 72 * time.Hour},
		{54 * time.Hour, 72 * time.Hour},
	}
	for i, wait := range waits {
		if wait < expectedRanges[i][0] || expectedRanges[i][1] < wait {
			t.Errorf("wait after DNS-only trial %d = %s, want %s to %s (waits %v)", i+1, wait, expectedRanges[i][0], expectedRanges[i][1], waits)
		}
	}
}

// Any pass ends a run of DNS-only trials. A client in a DNS back-off that
// passes a URL probe while it waits (a client holding a normal slot stays
// connected and is probed) starts its next trial at its next look, one
// allowance after its attempt, and a DNS-only failure of that trial waits only
// the allowance again: its run starts over. A trial that qualifies ends the
// run as well.
func TestProviderIntentPassEndsDnsBackoff(t *testing.T) {
	dnsOnly := testingProviderIntentDnsOnlyEvidence()
	start := providerIntentTestStart
	failed := testingProviderIntentFailedTrial(t, nil, start, dnsOnly)
	start = testingProviderIntentEarliestRetry(t, failed)
	failed = testingProviderIntentFailedTrial(t, failed, start, dnsOnly)

	// backed off: no trial one allowance after the second
	look := start.Add(8 * time.Hour)
	if _, started := providerIntentConnectState(failed, look); started {
		t.Fatalf("a client with two DNS-only trials in a row tried again eight hours later")
	}

	// a pass seen at the look starts the next trial at once
	passed := &providerIntentEvidence{PublicProvider: true, ProbeAttempted: true, ProbePassed: true}
	restarted, event, _ := providerIntentCheckState(failed, passed, look)
	connect.AssertEqual(t, event, providerIntentEventStarted)
	connect.AssertEqual(t, restarted.Status, ProviderIntentStatusPending)
	connect.AssertEqual(t, restarted.AttemptTime, look)

	// that trial fails at DNS again: one allowance, as the first of a run
	pending, _, _ := providerIntentCheckState(restarted, &providerIntentEvidence{ProbeCycleReady: true}, look)
	failedAgain, event, _ := providerIntentCheckState(pending, dnsOnly, pending.GraceEndTime)
	connect.AssertEqual(t, event, providerIntentEventFailed)
	connect.AssertEqual(t, testingProviderIntentEarliestRetry(t, failedAgain).Sub(look), 8*time.Hour)

	// a qualification is a pass too: a client that qualifies and later fails
	// its re-check, then fails a trial at DNS, waits the allowance after each
	start = testingProviderIntentEarliestRetry(t, failedAgain)
	failed = testingProviderIntentFailedTrial(t, failedAgain, start, dnsOnly)
	start = testingProviderIntentEarliestRetry(t, failed)
	pending, started := providerIntentConnectState(failed, start)
	connect.AssertEqual(t, started, true)
	pending, _, _ = providerIntentCheckState(pending, &providerIntentEvidence{ProbeCycleReady: true}, start)
	qualified, event, _ := providerIntentCheckState(pending, passed, pending.GraceEndTime)
	connect.AssertEqual(t, event, providerIntentEventQualified)
	recheckTime := qualified.CheckTime
	recheckFailed, event, _ := providerIntentCheckState(qualified, testingProviderIntentOtherFailureEvidence(), recheckTime)
	connect.AssertEqual(t, event, providerIntentEventRecheckFailed)
	retry := testingProviderIntentEarliestRetry(t, recheckFailed)
	connect.AssertEqual(t, retry.Sub(recheckTime), 8*time.Hour)
	failed = testingProviderIntentFailedTrial(t, recheckFailed, retry, dnsOnly)
	connect.AssertEqual(t, testingProviderIntentEarliestRetry(t, failed).Sub(retry), 8*time.Hour)
}

// A trial that fails at any other step than DNS waits the allowance, eight
// hours, however many such trials came before: only a run of DNS-only trials
// backs off. A failure at another step ends a run of DNS-only trials, so the
// DNS-only trial after it waits the allowance too.
func TestProviderIntentNonDnsFailureIsNotBackedOff(t *testing.T) {
	dnsOnly := testingProviderIntentDnsOnlyEvidence()
	otherFailure := testingProviderIntentOtherFailureEvidence()
	var state *ProviderIntentState
	start := providerIntentTestStart
	for i := range 6 {
		failed := testingProviderIntentFailedTrial(t, state, start, otherFailure)
		retry := testingProviderIntentEarliestRetry(t, failed)
		if wait := retry.Sub(start); wait != 8*time.Hour {
			t.Fatalf("wait after other failure %d = %s, want 8h", i+1, wait)
		}
		state, start = failed, retry
	}

	// DNS, DNS: backed off; then another step: the allowance; then DNS: the
	// allowance, as the first of a new run; then DNS: backed off again
	steps := []struct {
		evidence  *providerIntentEvidence
		backedOff bool
	}{
		{dnsOnly, false},
		{dnsOnly, true},
		{otherFailure, false},
		{dnsOnly, false},
		{dnsOnly, true},
	}
	for i, step := range steps {
		failed := testingProviderIntentFailedTrial(t, state, start, step.evidence)
		retry := testingProviderIntentEarliestRetry(t, failed)
		wait := retry.Sub(start)
		if backedOff := 8*time.Hour < wait; backedOff != step.backedOff {
			t.Fatalf("step %d waited %s, backed off = %t, want %t", i+1, wait, backedOff, step.backedOff)
		}
		state, start = failed, retry
	}
}

// A fleet of fourteen thousand clients that came online together and fail
// every trial at the DNS step (the wave of 2026-12-11) no longer re-trials
// together every eight hours. Over a week each client is tried at most five
// times instead of twenty-one, and once the waits grow the fleet's trials
// spread out: no hour after the first day holds a fifth of the fleet, and none
// after the second a tenth. Before the back-off the whole fleet came back
// within the same hour every eight hours.
//
// Each client is kicked at the end of a failed trial and dials again every 15
// to 20 minutes, so its next trial starts at its first dial at or after its
// wait. The fleet's first trials fall within twenty minutes.
func TestProviderIntentDnsOnlyWaveNoLongerRetrialsTogetherEveryEightHours(t *testing.T) {
	const clientCount = 14000
	const week = 7 * 24 * time.Hour
	// a fixed seed: the dial delays are a simulation that must reproduce
	random := mathrand.New(mathrand.NewPCG(20261213, 1))
	dnsOnly := testingProviderIntentDnsOnlyEvidence()
	fleetStart := providerIntentTestStart

	hourTrials := map[int]int{}
	maxClientTrialCount := 0
	for clientIndex := range clientCount {
		var state *ProviderIntentState
		start := fleetStart.Add(time.Duration(clientIndex) * 20 * time.Minute / clientCount)
		clientTrialCount := 0
		for start.Before(fleetStart.Add(week)) {
			clientTrialCount++
			hourTrials[int(start.Sub(fleetStart)/time.Hour)]++
			failed := testingProviderIntentFailedTrial(t, state, start, dnsOnly)
			retry := testingProviderIntentEarliestRetry(t, failed)
			// the first dial at or after the wait, within one dial cycle
			start = retry.Add(time.Duration(random.Int64N(int64(20 * time.Minute))))
			state = failed
		}
		maxClientTrialCount = max(maxClientTrialCount, clientTrialCount)
	}

	trialCount, maxAfterDayOne, maxAfterDayTwo := 0, 0, 0
	for hour, hourTrialCount := range hourTrials {
		trialCount += hourTrialCount
		if 24 <= hour {
			maxAfterDayOne = max(maxAfterDayOne, hourTrialCount)
		}
		if 48 <= hour {
			maxAfterDayTwo = max(maxAfterDayTwo, hourTrialCount)
		}
	}
	t.Logf("%d clients, %d trials in a week, at most %d per client; the busiest hour after the first day held %d trials, after the second %d",
		clientCount, trialCount, maxClientTrialCount, maxAfterDayOne, maxAfterDayTwo)

	if 5 < maxClientTrialCount {
		t.Errorf("a client was tried %d times in a week, want at most 5", maxClientTrialCount)
	}
	for hour, trialCount := range hourTrials {
		switch {
		case 48 <= hour && clientCount/10 < trialCount:
			t.Errorf("hour %d held %d trials, more than a tenth of the fleet", hour, trialCount)
		case 24 <= hour && clientCount/5 < trialCount:
			t.Errorf("hour %d held %d trials, more than a fifth of the fleet", hour, trialCount)
		}
	}
}

// Inserts one accepted URL probe outcome whose one load failed at `stage`
// before any destination answered (or, with a status, after the site
// answered), with the URL evidence the ingest stores for it.
func testingProviderIntentFailedUrlProbe(t testing.TB, ctx context.Context, clientId server.Id, measuredAt time.Time, stage string, statusCode int) {
	t.Helper()
	evidenceJson, err := json.Marshal(&egresshealth.UrlProbeEvidence{
		PolicyVersion: 1,
		MeasuredAt:    measuredAt.UTC(),
		FailureStage:  stage,
		StatusCode:    statusCode,
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO provider_egress_health_history (
					run_id,
					client_id,
					measured_at,
					ok_count,
					total_count,
					class_results,
					tls_authentication_failure,
					url_probe,
					url_probe_evidence
				)
				VALUES ($1, $2, $3, 0, 1, '{}', false, true, $4::jsonb)
			`,
			server.NewId(),
			clientId,
			measuredAt.UTC(),
			string(evidenceJson),
		))
	})
}

// Runs one trial of a connected client through the stores: its intent
// connection at `start` starts the attempt, the check chain runs the grace,
// the prober stores `stages` (one failed URL outcome each, before any
// destination answered) and the check at the end of the grace judges the
// trial. Returns the end of the grace.
func testingProviderIntentStoredTrial(t testing.TB, ctx context.Context, networkId server.Id, clientId server.Id, start time.Time, stages []string) time.Time {
	t.Helper()
	result := connectProviderIntentAt(ctx, networkId, clientId, 30*time.Hour, start)
	if !result.AttemptStarted {
		t.Fatalf("no trial started at %s: %+v", start, result.State)
	}
	checkTime := checkProviderIntentAt(ctx, networkId, clientId, start)
	graceEndTime := result.State.GraceEndTime
	for i, stage := range stages {
		testingProviderIntentFailedUrlProbe(t, ctx, clientId, start.Add(time.Duration(i+1)*10*time.Minute), stage, 0)
	}
	for checkTime != nil && checkTime.Before(graceEndTime) {
		checkTime = checkProviderIntentAt(ctx, networkId, clientId, *checkTime)
	}
	if checkTime == nil {
		t.Fatalf("the check chain of the trial at %s stopped in its grace", start)
	}
	checkProviderIntentAt(ctx, networkId, clientId, graceEndTime)
	if state := getProviderIntentStateAt(ctx, networkId, clientId, graceEndTime); state == nil || !state.Status.Failed() {
		t.Fatalf("the trial at %s did not fail: %+v", start, state)
	}
	return graceEndTime
}

// Through the stores: a connected public provider whose stored URL outcomes
// all fail at the DNS step (dial_dns, request_dns_timeout) is tried again
// eight hours after its first trial, then not eight hours after its second
// but within a day; one whose outcomes failed at another step (dial_tcp) is
// tried again every eight hours.
func TestProviderIntentDnsOnlyTrialsBackOffThroughTheStores(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		networkId := testingProviderIntentNetwork(ctx)
		dnsClientId := testingProviderIntentConnectedClient(ctx, networkId)
		otherClientId := testingProviderIntentConnectedClient(ctx, networkId)
		for _, clientId := range []server.Id{dnsClientId, otherClientId} {
			SetProvide(ctx, clientId, map[ProvideMode][]byte{ProvideModePublic: make([]byte, 32)})
		}
		start := server.NowUtc().Truncate(time.Microsecond)
		dnsStages := []string{"dial_dns", "request_dns_timeout", "dial_dns"}
		otherStages := []string{"dial_dns", "dial_tcp", "dial_dns"}

		testingProviderIntentStoredTrial(t, ctx, networkId, dnsClientId, start, dnsStages)
		testingProviderIntentStoredTrial(t, ctx, networkId, otherClientId, start, otherStages)

		second := start.Add(8 * time.Hour)
		testingProviderIntentStoredTrial(t, ctx, networkId, dnsClientId, second, dnsStages)
		testingProviderIntentStoredTrial(t, ctx, networkId, otherClientId, second, otherStages)

		third := second.Add(8 * time.Hour)
		if result := connectProviderIntentAt(ctx, networkId, dnsClientId, 30*time.Hour, third); result.AttemptStarted {
			t.Fatalf("a client whose stored outcomes all failed at DNS twice in a row was tried again eight hours later")
		}
		if result := connectProviderIntentAt(ctx, networkId, otherClientId, 30*time.Hour, third); !result.AttemptStarted {
			t.Fatalf("a client that failed at another step was not tried again after eight hours: %+v", result.State)
		}
		if result := connectProviderIntentAt(ctx, networkId, dnsClientId, 30*time.Hour, second.Add(24*time.Hour)); !result.AttemptStarted {
			t.Fatalf("a client backed off after two DNS-only trials was not tried again within a day: %+v", result.State)
		}
	})
}
