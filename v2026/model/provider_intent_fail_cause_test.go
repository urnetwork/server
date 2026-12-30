package model

import (
	"testing"
	"time"
)

// A failed trial and a failed re-check record what they failed on, the network
// checks first. The cause stays while the client waits and goes with its next
// trial and with a pass.
func TestProviderIntentFailCause(t *testing.T) {
	settings := DefaultProviderIntentSettings()
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	created := now.Add(-2 * providerIntentReliabilityHistory)
	weight := func(value float64) *float64 { return &value }
	attemptTime := now.Add(-providerIntentGraceTimeout)
	pending := &ProviderIntentState{Status: ProviderIntentStatusPending, AttemptTime: attemptTime, GraceEndTime: now, CheckTime: now}
	qualified := &ProviderIntentState{Status: ProviderIntentStatusQualified, AttemptTime: attemptTime, GraceEndTime: now, CheckTime: now}
	extended := &ProviderIntentState{Status: ProviderIntentStatusQualified, AttemptTime: attemptTime, GraceEndTime: now, CheckTime: now, RecheckTime: now.Add(-settings.RecheckExtendTimeout)}
	for _, testCase := range []struct {
		name     string
		state    *ProviderIntentState
		evidence *providerIntentEvidence
		status   ProviderIntentStatus
		cause    string
	}{
		{
			name: "trial without a passed check", state: pending, status: ProviderIntentStatusNormal, cause: ProviderIntentFailCauseNetworkChecks,
			evidence: &providerIntentEvidence{PublicProvider: true, ProbeAttemptCount: 2, ClientCreateTime: created, ReliabilityWeight: weight(1), ReliabilityMinimum: 0.5},
		},
		{
			name: "trial of an unsteady client", state: pending, status: ProviderIntentStatusNormal, cause: ProviderIntentFailCauseReliability,
			evidence: &providerIntentEvidence{PublicProvider: true, ProbeAttemptCount: 2, ProbePassed: true, ClientCreateTime: created, ReliabilityWeight: weight(0.1), ReliabilityMinimum: 0.5},
		},
		{
			name: "trial that fails on both", state: pending, status: ProviderIntentStatusNormal, cause: ProviderIntentFailCauseNetworkChecks,
			evidence: &providerIntentEvidence{PublicProvider: true, ProbeAttemptCount: 2, ClientCreateTime: created, ReliabilityWeight: weight(0.1), ReliabilityMinimum: 0.5},
		},
		{
			name: "trial of a client that provides to nobody", state: pending, status: ProviderIntentStatusNormal,
			evidence: &providerIntentEvidence{ProbeAttemptCount: 2, ClientCreateTime: created},
		},
		{
			name: "passed trial", state: pending, status: ProviderIntentStatusQualified,
			evidence: &providerIntentEvidence{PublicProvider: true, ProbeAttemptCount: 2, ProbePassed: true, ClientCreateTime: created, ReliabilityWeight: weight(1), ReliabilityMinimum: 0.5},
		},
		{
			name: "re-check without a passed check", state: qualified, status: ProviderIntentStatusNormal, cause: ProviderIntentFailCauseNetworkChecks,
			evidence: &providerIntentEvidence{PublicProvider: true, ProbeAttemptCount: 2, ClientCreateTime: created, ReliabilityWeight: weight(1), ReliabilityMinimum: 0.5},
		},
		{
			name: "extended re-check without a second check", state: extended, status: ProviderIntentStatusNormal, cause: ProviderIntentFailCauseNetworkChecks,
			evidence: &providerIntentEvidence{PublicProvider: true, ProbeAttemptCount: 1, ClientCreateTime: created, ReliabilityWeight: weight(1), ReliabilityMinimum: 0.5},
		},
		{
			name: "re-check without a check, of an unsteady client", state: qualified, status: ProviderIntentStatusNormal, cause: ProviderIntentFailCauseReliability,
			evidence: &providerIntentEvidence{PublicProvider: true, ClientCreateTime: created, ReliabilityWeight: weight(0.1), ReliabilityMinimum: 0.5},
		},
	} {
		next, _, _ := nextProviderIntentCheckState(testCase.state, testCase.evidence, now, settings)
		if next.Status != testCase.status || next.FailCause != testCase.cause {
			t.Errorf("%s: %s on %q", testCase.name, next.Status, next.FailCause)
		}
		if !next.Status.Failed() {
			continue
		}
		recorded, err := parseProviderIntentRecord(next.record())
		if err != nil || recorded.FailCause != testCase.cause {
			t.Errorf("%s: recorded %+v (%v)", testCase.name, recorded, err)
		}
		waiting, started, _ := nextProviderIntentConnectState(recorded, "", "", "", false, now.Add(time.Minute), settings)
		if started || waiting.FailCause != testCase.cause {
			t.Errorf("%s: a connection in the wait: started %t on %q", testCase.name, started, waiting.FailCause)
		}
		again, started, _ := nextProviderIntentConnectState(recorded, "", "", "", false, recorded.retryTime(settings), settings)
		if !started || again.FailCause != "" {
			t.Errorf("%s: the next trial: started %t on %q", testCase.name, started, again.FailCause)
		}
	}
}
