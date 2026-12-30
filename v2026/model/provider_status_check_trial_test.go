package model

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// What each record tells of the trial, as the status answer carries it.
func TestProviderCheckTrial(t *testing.T) {
	settings := DefaultProviderIntentSettings()
	attemptTime := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, testCase := range []struct {
		name  string
		state *ProviderIntentState
		json  string
	}{
		{name: "no record", state: nil, json: `null`},
		{name: "running", state: &ProviderIntentState{Status: ProviderIntentStatusPending, AttemptTime: attemptTime}, json: `{"status":"running"}`},
		{name: "passed", state: &ProviderIntentState{Status: ProviderIntentStatusQualified, AttemptTime: attemptTime}, json: `{"status":"passed"}`},
		{name: "failed with a place", state: &ProviderIntentState{Status: ProviderIntentStatusNormal, AttemptTime: attemptTime}, json: `{"status":"failed","next_trial_time":"2030-01-02T11:04:05Z"}`},
		{name: "failed and exempt", state: &ProviderIntentState{Status: ProviderIntentStatusNormal, AttemptTime: attemptTime, GroupExempt: true}, json: `{"status":"failed","next_trial_time":"2030-01-02T11:04:05Z"}`},
		{name: "failed without a place", state: &ProviderIntentState{Status: ProviderIntentStatusOverLimit, AttemptTime: attemptTime}, json: `{"status":"failed","next_trial_time":"2030-01-02T11:04:05Z"}`},
		{name: "failed on the network checks", state: &ProviderIntentState{Status: ProviderIntentStatusOverLimit, AttemptTime: attemptTime, FailCause: ProviderIntentFailCauseNetworkChecks}, json: `{"status":"failed","next_trial_time":"2030-01-02T11:04:05Z","cause":"network_checks"}`},
		{name: "failed on the steadiness", state: &ProviderIntentState{Status: ProviderIntentStatusNormal, AttemptTime: attemptTime, FailCause: ProviderIntentFailCauseReliability}, json: `{"status":"failed","next_trial_time":"2030-01-02T11:04:05Z","cause":"reliability"}`},
		{name: "failed on a cause of a later release", state: &ProviderIntentState{Status: ProviderIntentStatusNormal, AttemptTime: attemptTime, FailCause: "other"}, json: `{"status":"failed","next_trial_time":"2030-01-02T11:04:05Z"}`},
		{name: "a status of a later release", state: &ProviderIntentState{Status: "other", AttemptTime: attemptTime}, json: `null`},
	} {
		trialJson, err := json.Marshal(newProviderCheckTrial(testCase.state, settings))
		if err != nil || string(trialJson) != testCase.json {
			t.Errorf("%s: %s, not %s (%v)", testCase.name, trialJson, testCase.json, err)
		}
	}
	// the wait after repeated DNS failures is the one the next trial really has
	state := &ProviderIntentState{Status: ProviderIntentStatusNormal, AttemptTime: attemptTime, DnsFailureCount: 3}
	nextTrialTime := *newProviderCheckTrial(state, settings).NextTrialTime
	if state.attemptAllowed(nextTrialTime.Add(-time.Second), settings) || !state.attemptAllowed(nextTrialTime, settings) {
		t.Errorf("the next trial doesn't start at %s", nextTrialTime)
	}
}

// A client limit close is told at once: while its hold lasts, a connected fact
// from before the close doesn't count. Without a hold, or while the limit is
// only counted, the connected fact stands.
func TestProviderStatusClientLimitCloseIsToldAtOnce(t *testing.T) {
	settings := DefaultProviderIntentSettings()
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	holds := providerIntentLimitHoldsTurnedAway(nil, now)
	for _, testCase := range []struct {
		name          string
		status        ProviderIntentStatus
		now           time.Time
		enforce       bool
		connected     bool
		clientLimited bool
	}{
		{name: "just closed", status: ProviderIntentStatusOverLimit, now: now, enforce: true, clientLimited: true},
		{name: "at the end of the hold", status: ProviderIntentStatusOverLimit, now: now.Add(providerIntentLimitHoldTimeout - time.Second), enforce: true, clientLimited: true},
		{name: "after the hold", status: ProviderIntentStatusOverLimit, now: now.Add(providerIntentLimitHoldTimeout), enforce: true, connected: true, clientLimited: true},
		{name: "limit only counted", status: ProviderIntentStatusOverLimit, now: now, connected: true},
		{name: "let in again", status: ProviderIntentStatusPending, now: now, enforce: true, connected: true},
	} {
		func() {
			defer Testing_SetEnforceConcurrentClients(testCase.enforce)()
			facts := &providerStatusFacts{hasRollup: true, connected: true}
			facts.setIntentState(&ProviderIntentState{Status: testCase.status, AttemptTime: now, LimitHolds: holds}, testCase.now, settings)
			if facts.connected != testCase.connected || facts.clientLimited != testCase.clientLimited {
				t.Errorf("%s: connected %t, client limited %t", testCase.name, facts.connected, facts.clientLimited)
			}
		}()
	}
	facts := &providerStatusFacts{hasRollup: true, connected: true}
	facts.setIntentState(nil, now, settings)
	if !facts.connected || facts.clientLimited || facts.checkTrial != nil {
		t.Errorf("a client without a record: %+v", facts)
	}
}

// Both forms of the status carry the trial, and neither an absent one.
func TestProviderCheckTrialInBothForms(t *testing.T) {
	trial := &ProviderCheckTrial{Status: ProviderCheckTrialPassed}
	status := &ProviderStatus{CheckTrial: trial}
	connect.AssertEqual(t, NewProviderStatusCompact(status).CheckTrial, trial)
	for _, form := range []any{&ProviderStatus{}, NewProviderStatusCompact(&ProviderStatus{})} {
		formJson, err := json.Marshal(form)
		if err != nil {
			t.Fatal(err)
		}
		fields := map[string]any{}
		if err := json.Unmarshal(formJson, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["check_trial"]; ok {
			t.Fatalf("%T carries an absent trial", form)
		}
	}
}

// The states come from live records alone, across more clients than one read
// asks for. A record over the limit is a reason only while the limit is
// enforced: while it is only counted, it turned nobody away.
func TestGetProviderIntentStates(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		settings := DefaultProviderIntentSettings()
		clientIds := []server.Id{}
		statuses := map[server.Id]ProviderIntentStatus{}
		for _, status := range []ProviderIntentStatus{ProviderIntentStatusPending, ProviderIntentStatusQualified, ProviderIntentStatusNormal, ProviderIntentStatusOverLimit} {
			clientId := server.NewId()
			testingSetProviderIntentState(t, ctx, networkId, clientId, &ProviderIntentState{Status: status, AttemptTime: now, CheckTime: now.Add(settings.AttemptAllowance)}, 0, now)
			clientIds = append(clientIds, clientId)
			statuses[clientId] = status
		}
		for range providerIntentStateReadCount {
			clientIds = append(clientIds, server.NewId())
		}
		states := getProviderIntentStates(ctx, networkId, clientIds)
		connect.AssertEqual(t, len(states), len(statuses))
		for clientId, status := range statuses {
			connect.AssertEqual(t, states[clientId].Status, status)
			for _, enforce := range []bool{true, false} {
				restore := Testing_SetEnforceConcurrentClients(enforce)
				connect.AssertEqual(t, providerIntentTurnedAway(states[clientId]), enforce && status == ProviderIntentStatusOverLimit)
				restore()
			}
		}
		connect.AssertEqual(t, len(getProviderIntentStates(ctx, networkId, nil)), 0)
		connect.AssertEqual(t, providerIntentTurnedAway(nil), false)
	})
}

// A provider the limit just closed: the finished status gives the limit as the
// reason and the failed trial, while the rollup still says connected.
func TestProviderStatusTellsAClientLimitClose(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetEnforceConcurrentClients(true)()
		ctx := t.Context()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")
		provider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestPasses(ctx, t)

		status := GetClientProviderStatus(ctx, provider.networkId, provider.clientId)
		if status == nil || !status.Admission.Connected || status.Reason == ProviderStatusReasonClientLimit || status.CheckTrial != nil {
			t.Fatalf("before the close: %+v", status)
		}

		now := server.NowUtc()
		settings := DefaultProviderIntentSettings()
		testingSetProviderIntentState(t, ctx, provider.networkId, provider.clientId, &ProviderIntentState{
			Status:      ProviderIntentStatusOverLimit,
			AttemptTime: now,
			CheckTime:   now.Add(settings.AttemptAllowance),
			LimitHolds:  providerIntentLimitHoldsTurnedAway(nil, now),
		}, 0, now)
		status = GetClientProviderStatus(ctx, provider.networkId, provider.clientId)
		if status == nil || status.Admission.Connected || status.Reason != ProviderStatusReasonClientLimit {
			t.Fatalf("after the close: %+v", status)
		}
		if status.CheckTrial == nil || status.CheckTrial.Status != ProviderCheckTrialFailed || !status.CheckTrial.NextTrialTime.Equal(now.Add(settings.AttemptAllowance)) {
			t.Fatalf("the trial after the close: %+v", status.CheckTrial)
		}
	})
}
