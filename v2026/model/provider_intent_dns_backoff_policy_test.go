// The policy of the provider intent DNS back-off (the root-cause tests are in
// provider_intent_dns_backoff_test.go): its steps and their spread from the
// settings, the end of a run on a new app version, the record's lifetime, the
// evidence read back from stored URL outcomes, and its events.
package model

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A trial whose every measured URL probe failed at the DNS step, none passing.
func testingProviderIntentDnsOnlyEvidence() *providerIntentEvidence {
	return &providerIntentEvidence{PublicProvider: true, ProbeAttemptCount: 2, ProbeDnsFailureOnly: true}
}

// Without the spread the waits are the settings' steps exactly: the allowance
// after any failure and after the first DNS-only trial of a run, then each
// step, the last repeating. The state machine counts the run, and the client's
// connections and its check agree on the wait. The first look at a failed
// client stays one allowance after its attempt.
func TestProviderIntentDnsBackoffStepsWithoutSpread(t *testing.T) {
	settings := DefaultProviderIntentSettings()
	settings.DnsFailureBackoffSpread = 0
	for dnsFailureCount, wait := range []time.Duration{8 * time.Hour, 8 * time.Hour, 24 * time.Hour, 72 * time.Hour, 72 * time.Hour, 72 * time.Hour} {
		connect.AssertEqual(t, settings.retryWait(dnsFailureCount, providerIntentTestStart), wait)
	}

	var state *ProviderIntentState
	start := providerIntentTestStart
	for i, wait := range []time.Duration{8 * time.Hour, 24 * time.Hour, 72 * time.Hour, 72 * time.Hour} {
		pending, started, _ := nextProviderIntentConnectState(state, "", "", "", false, start, settings)
		connect.AssertEqual(t, started, true)
		connect.AssertEqual(t, pending.DnsFailureCount, i)
		pending, _, _ = nextProviderIntentCheckState(pending, &providerIntentEvidence{ProbeCycleReady: true}, start, settings)
		failed, event, decideSlot := nextProviderIntentCheckState(pending, testingProviderIntentDnsOnlyEvidence(), pending.GraceEndTime, settings)
		connect.AssertEqual(t, event, providerIntentEventFailed)
		connect.AssertEqual(t, decideSlot, true)
		connect.AssertEqual(t, failed.DnsFailureCount, i+1)
		connect.AssertEqual(t, failed.retryTime(settings), start.Add(wait))
		connect.AssertEqual(t, failed.CheckTime, start.Add(8*time.Hour))
		connect.AssertEqual(t, failed.attemptAllowed(start.Add(wait-time.Nanosecond), settings), false)
		connect.AssertEqual(t, failed.attemptAllowed(start.Add(wait), settings), true)
		_, started, _ = nextProviderIntentConnectState(failed, "", "", "", false, start.Add(wait-time.Nanosecond), settings)
		connect.AssertEqual(t, started, false)
		state, start = failed, start.Add(wait)
	}

	// no steps: every wait is the allowance; a step under the allowance is the
	// allowance
	settings.DnsFailureBackoffs = nil
	connect.AssertEqual(t, settings.retryWait(5, providerIntentTestStart), 8*time.Hour)
	settings.DnsFailureBackoffs = []time.Duration{time.Hour}
	connect.AssertEqual(t, settings.retryWait(2, providerIntentTestStart), 8*time.Hour)
}

// The default spread takes up to a quarter off the day and the three days, by
// a fraction stable for an attempt and spread evenly over attempts, and never
// touches the allowance. A spread above 1 counts as 1 and still never takes a
// wait under the allowance; zero or less keeps every wait whole.
func TestProviderIntentDnsBackoffSpreadsOverTheLastQuarter(t *testing.T) {
	settings := DefaultProviderIntentSettings()
	const attemptCount = 10000
	tenthCounts := make([]int, 10)
	for i := range attemptCount {
		attemptTime := providerIntentTestStart.Add(time.Duration(i) * 123457 * time.Microsecond)
		connect.AssertEqual(t, settings.retryWait(1, attemptTime), 8*time.Hour)
		day := settings.retryWait(2, attemptTime)
		if day < 18*time.Hour || 24*time.Hour < day {
			t.Fatalf("the day's wait %s is outside 18h to 24h", day)
		}
		threeDays := settings.retryWait(3, attemptTime)
		if threeDays < 54*time.Hour || 72*time.Hour < threeDays {
			t.Fatalf("the three days' wait %s is outside 54h to 72h", threeDays)
		}
		connect.AssertEqual(t, settings.retryWait(9, attemptTime), threeDays)
		connect.AssertEqual(t, settings.retryWait(3, attemptTime), threeDays)
		fraction := providerIntentDnsBackoffFraction(attemptTime)
		tenthCounts[min(int(fraction*10), 9)]++
	}
	for tenth, count := range tenthCounts {
		if count < attemptCount*7/100 || attemptCount*13/100 < count {
			t.Errorf("tenth %d of the spread holds %d of %d attempts (%v)", tenth, count, attemptCount, tenthCounts)
		}
	}

	settings.DnsFailureBackoffs = []time.Duration{9 * time.Hour}
	settings.DnsFailureBackoffSpread = 4
	for i := range 1000 {
		wait := settings.retryWait(2, providerIntentTestStart.Add(time.Duration(i)*time.Millisecond))
		if wait < 8*time.Hour || 9*time.Hour < wait {
			t.Fatalf("wait %s with a spread above 1 is outside 8h to 9h", wait)
		}
	}
	settings = DefaultProviderIntentSettings()
	settings.DnsFailureBackoffSpread = -1
	connect.AssertEqual(t, settings.retryWait(3, providerIntentTestStart), 72*time.Hour)
}

// A failed client in a run of DNS-only trials that connects with another app
// version ends its run: the host changed. It then waits only the allowance
// from its attempt, so a fixed release reaches its next trial within eight
// hours. The same version, a connection that reports none, and a record
// written before versions were kept end nothing. A pending or qualified
// client records its version and keeps everything else.
func TestProviderIntentNewAppVersionEndsDnsBackoff(t *testing.T) {
	settings := DefaultProviderIntentSettings()
	attemptTime := providerIntentTestStart
	failed := &ProviderIntentState{
		Status:          ProviderIntentStatusOverLimit,
		AttemptTime:     attemptTime,
		GraceEndTime:    attemptTime.Add(time.Hour),
		CheckTime:       attemptTime.Add(8 * time.Hour),
		DnsFailureCount: 3,
		AppVersion:      "2026.1.1-synthetic",
	}
	allowanceTime := attemptTime.Add(8 * time.Hour)

	for _, appVersion := range []string{"2026.1.1-synthetic", ""} {
		next, started, versionReset := nextProviderIntentConnectState(failed, appVersion, "", "", false, allowanceTime, settings)
		connect.AssertEqual(t, started, false)
		connect.AssertEqual(t, versionReset, false)
		connect.AssertEqual(t, next.DnsFailureCount, 3)
		connect.AssertEqual(t, next.AppVersion, "2026.1.1-synthetic")
	}

	next, started, versionReset := nextProviderIntentConnectState(failed, "2026.1.2-synthetic", "", "", false, allowanceTime, settings)
	connect.AssertEqual(t, started, true)
	connect.AssertEqual(t, versionReset, true)
	connect.AssertEqual(t, next.Status, ProviderIntentStatusPending)
	connect.AssertEqual(t, next.AttemptTime, allowanceTime)
	connect.AssertEqual(t, next.DnsFailureCount, 0)
	connect.AssertEqual(t, next.AppVersion, "2026.1.2-synthetic")
	// the run ended on a copy: the given state is unchanged
	connect.AssertEqual(t, failed.DnsFailureCount, 3)

	// within the allowance the run ends as well, and the client waits only the
	// allowance; a later connection of that version finds the run ended
	next, started, versionReset = nextProviderIntentConnectState(failed, "2026.1.2-synthetic", "", "", false, attemptTime.Add(time.Hour), settings)
	connect.AssertEqual(t, started, false)
	connect.AssertEqual(t, versionReset, true)
	connect.AssertEqual(t, next.DnsFailureCount, 0)
	connect.AssertEqual(t, next.AppVersion, "2026.1.2-synthetic")
	connect.AssertEqual(t, next.retryTime(settings), allowanceTime)
	_, started, versionReset = nextProviderIntentConnectState(next, "2026.1.2-synthetic", "", "", false, allowanceTime, settings)
	connect.AssertEqual(t, started, true)
	connect.AssertEqual(t, versionReset, false)

	unknown := *failed
	unknown.AppVersion = ""
	next, started, versionReset = nextProviderIntentConnectState(&unknown, "2026.1.2-synthetic", "", "", false, allowanceTime, settings)
	connect.AssertEqual(t, started, false)
	connect.AssertEqual(t, versionReset, false)
	connect.AssertEqual(t, next.DnsFailureCount, 3)
	connect.AssertEqual(t, next.AppVersion, "2026.1.2-synthetic")

	for _, status := range []ProviderIntentStatus{ProviderIntentStatusPending, ProviderIntentStatusQualified} {
		live := *failed
		live.Status = status
		next, started, versionReset = nextProviderIntentConnectState(&live, "2026.1.2-synthetic", "", "", false, attemptTime.Add(time.Minute), settings)
		connect.AssertEqual(t, started, false)
		connect.AssertEqual(t, versionReset, false)
		connect.AssertEqual(t, next.Status, status)
		connect.AssertEqual(t, next.DnsFailureCount, 3)
		connect.AssertEqual(t, next.AppVersion, "2026.1.2-synthetic")
	}

	// a client with no record starts with the connection's version
	next, started, _ = nextProviderIntentConnectState(nil, "2026.1.2-synthetic", "", "", false, attemptTime, settings)
	connect.AssertEqual(t, started, true)
	connect.AssertEqual(t, next.AppVersion, "2026.1.2-synthetic")
}

// A backed-off failed record is kept through its wait, not one allowance, so
// a client that stays away cannot shed its back-off by outliving its record. A
// record rewritten later is kept one allowance past the write. A pending trial
// in a run keeps the allowance rule.
func TestProviderIntentBackedOffRecordOutlivesItsWait(t *testing.T) {
	settings := DefaultProviderIntentSettings()
	attemptTime := providerIntentTestStart
	failed := &ProviderIntentState{
		Status:          ProviderIntentStatusNormal,
		AttemptTime:     attemptTime,
		DnsFailureCount: 3,
	}
	retryTime := failed.retryTime(settings)
	if wait := retryTime.Sub(attemptTime); wait < 54*time.Hour || 72*time.Hour < wait {
		t.Fatalf("wait %s outside 54h to 72h", wait)
	}
	connect.AssertEqual(t, failed.expireTime(attemptTime.Add(time.Hour), settings), retryTime)
	lateWrite := retryTime.Add(-time.Hour)
	connect.AssertEqual(t, failed.expireTime(lateWrite, settings), lateWrite.Add(8*time.Hour))

	pending := newProviderIntentAttempt(attemptTime)
	pending.DnsFailureCount = 3
	connect.AssertEqual(t, pending.expireTime(attemptTime, settings), attemptTime.Add(8*time.Hour))
}

// The evidence reads back whether every stored URL outcome in the window
// failed at the DNS step: its one load's final stage is dial_dns or
// request_dns_timeout and nothing answered through the tunnel first. No
// outcome, a turn that measured nothing, a pass, a failure at another step
// (dial_tcp, tls, or a dial that failed before its DNS phase), a DNS stage
// after the site answered, and an outcome without URL evidence are each no
// DNS-only window; outcomes outside the window are not read.
func TestProviderIntentEvidenceReadsDnsStepFailures(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := testingProviderIntentNetwork(ctx)
		since := server.NowUtc().Truncate(time.Microsecond)
		now := since.Add(time.Hour)
		newClient := func() server.Id {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
			return clientId
		}
		dnsFailureOnly := func(clientId server.Id) bool {
			return getProviderIntentEvidence(ctx, clientId, since, now).ProbeDnsFailureOnly
		}

		none := newClient()
		connect.AssertEqual(t, dnsFailureOnly(none), false)
		testingProviderIntentCompletedRun(ctx, none, since.Add(time.Minute))
		connect.AssertEqual(t, getProviderIntentEvidence(ctx, none, since, now).ProbeAttemptCount, 1)
		connect.AssertEqual(t, dnsFailureOnly(none), false)

		dns := newClient()
		testingProviderIntentFailedUrlProbe(t, ctx, dns, since.Add(time.Minute), "dial_dns", 0)
		connect.AssertEqual(t, dnsFailureOnly(dns), true)
		testingProviderIntentFailedUrlProbe(t, ctx, dns, since.Add(2*time.Minute), "request_dns_timeout", 0)
		connect.AssertEqual(t, dnsFailureOnly(dns), true)
		// a turn with no tunnel measured nothing, and breaks nothing
		testingProviderIntentCompletedRun(ctx, dns, since.Add(3*time.Minute))
		connect.AssertEqual(t, dnsFailureOnly(dns), true)
		// outside the window
		testingProviderIntentFailedUrlProbe(t, ctx, dns, since.Add(-time.Second), "tls", 0)
		testingProviderIntentFailedUrlProbe(t, ctx, dns, now.Add(time.Second), "dial_tcp", 0)
		testingProviderIntentUrlProbe(ctx, dns, now.Add(time.Second), true)
		connect.AssertEqual(t, dnsFailureOnly(dns), true)

		for _, other := range []func(clientId server.Id){
			func(clientId server.Id) { testingProviderIntentUrlProbe(ctx, clientId, since.Add(2*time.Minute), true) },
			func(clientId server.Id) {
				testingProviderIntentUrlProbe(ctx, clientId, since.Add(2*time.Minute), false)
			},
			func(clientId server.Id) {
				testingProviderIntentFailedUrlProbe(t, ctx, clientId, since.Add(2*time.Minute), "dial_tcp", 0)
			},
			func(clientId server.Id) {
				testingProviderIntentFailedUrlProbe(t, ctx, clientId, since.Add(2*time.Minute), "dial_dns_or_socket", 0)
			},
			func(clientId server.Id) {
				testingProviderIntentFailedUrlProbe(t, ctx, clientId, since.Add(2*time.Minute), "tls", 0)
			},
			func(clientId server.Id) {
				testingProviderIntentFailedUrlProbe(t, ctx, clientId, since.Add(2*time.Minute), "dial_dns", 403)
			},
		} {
			clientId := newClient()
			testingProviderIntentFailedUrlProbe(t, ctx, clientId, since.Add(time.Minute), "dial_dns", 0)
			other(clientId)
			connect.AssertEqual(t, dnsFailureOnly(clientId), false)
		}
	})
}

// Through the stores and the check chain, with the events: each DNS-only
// trial counts failed_dns, and the second in a row dns_backed_off. A client
// that stays connected is looked at once per allowance while it waits, and a
// stored pass ends its run at the next look, which starts its next trial at
// once (dns_backoff_passed). A connection with another app version ends the
// run of another client (dns_backoff_app_version).
func TestProviderIntentDnsBackoffEventsThroughTheStores(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		settings := DefaultProviderIntentSettings()
		networkId := testingProviderIntentNetwork(ctx)
		clientId := testingProviderIntentConnectedClient(ctx, networkId)
		versionClientId := testingProviderIntentConnectedClient(ctx, networkId)
		for _, id := range []server.Id{clientId, versionClientId} {
			SetProvide(ctx, id, map[ProvideMode][]byte{ProvideModePublic: make([]byte, 32)})
		}
		start := server.NowUtc().Truncate(time.Microsecond)
		dnsStages := []string{"dial_dns", "request_dns_timeout"}
		event := func(name string) float64 {
			return testutil.ToFloat64(providerIntentAttemptsCounter.WithLabelValues(name))
		}
		failedDnsBefore := event(providerIntentEventFailedDns)
		backedOffBefore := event(providerIntentEventDnsBackedOff)
		passedBefore := event(providerIntentEventDnsBackoffPassed)
		appVersionBefore := event(providerIntentEventDnsBackoffAppVersion)

		testingProviderIntentStoredTrial(t, ctx, networkId, clientId, start, dnsStages)
		connect.AssertEqual(t, event(providerIntentEventFailedDns), failedDnsBefore+1)
		connect.AssertEqual(t, event(providerIntentEventDnsBackedOff), backedOffBefore)
		second := start.Add(8 * time.Hour)
		testingProviderIntentStoredTrial(t, ctx, networkId, clientId, second, dnsStages)
		connect.AssertEqual(t, event(providerIntentEventFailedDns), failedDnsBefore+2)
		connect.AssertEqual(t, event(providerIntentEventDnsBackedOff), backedOffBefore+1)
		state := getProviderIntentStateAt(ctx, networkId, clientId, second.Add(2*time.Hour))
		connect.AssertEqual(t, state.DnsFailureCount, 2)
		connect.AssertEqual(t, state.CheckTime, second.Add(8*time.Hour))
		retryTime := state.retryTime(settings)

		// the look one allowance after the attempt finds no pass: it waits on,
		// looked at again one allowance later
		look := second.Add(8 * time.Hour)
		nextLook := checkProviderIntentAt(ctx, networkId, clientId, look)
		connect.AssertEqual(t, nextLook.Equal(look.Add(8*time.Hour)) && look.Add(8*time.Hour).Before(retryTime), true)
		connect.AssertEqual(t, getProviderIntentStateAt(ctx, networkId, clientId, look).DnsFailureCount, 2)

		// a pass is stored: the next look ends the run and starts a trial
		testingProviderIntentUrlProbe(ctx, clientId, look.Add(time.Hour), true)
		checkProviderIntentAt(ctx, networkId, clientId, *nextLook)
		restarted := getProviderIntentStateAt(ctx, networkId, clientId, *nextLook)
		connect.AssertEqual(t, restarted.Status, ProviderIntentStatusPending)
		connect.AssertEqual(t, restarted.AttemptTime, *nextLook)
		connect.AssertEqual(t, restarted.DnsFailureCount, 0)
		connect.AssertEqual(t, event(providerIntentEventDnsBackoffPassed), passedBefore+1)

		// another client backs off, and connects with another app version
		testingProviderIntentStoredTrial(t, ctx, networkId, versionClientId, start, dnsStages)
		testingProviderIntentStoredTrial(t, ctx, networkId, versionClientId, second, dnsStages)
		result := connectProviderIntent(ctx, networkId, versionClientId, "2026.1.1-synthetic", "", "", 30*time.Hour, look, settings)
		connect.AssertEqual(t, result.AttemptStarted, false)
		connect.AssertEqual(t, result.State.DnsFailureCount, 2)
		connect.AssertEqual(t, result.State.AppVersion, "2026.1.1-synthetic")
		result = connectProviderIntent(ctx, networkId, versionClientId, "2026.1.2-synthetic", "", "", 30*time.Hour, look, settings)
		connect.AssertEqual(t, result.AttemptStarted, true)
		connect.AssertEqual(t, result.State.DnsFailureCount, 0)
		connect.AssertEqual(t, result.State.AppVersion, "2026.1.2-synthetic")
		connect.AssertEqual(t, event(providerIntentEventDnsBackoffAppVersion), appVersionBefore+1)
	})
}
