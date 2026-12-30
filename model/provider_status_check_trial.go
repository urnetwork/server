// A provider's network check trial in its status (provider_status_model.go).
//
// A device that comes to provide has a trial: its first network checks decide
// whether it passes (provider_intent_model.go). While the trial runs and once
// it passed, the device takes no place of the account's client limit; after a
// failed one it can, until a later trial passes. The status tells an operator
// where the device stands, from the device's own record alone. Of the checks
// themselves it says only whether they or the device's steadiness failed the
// trial.
package model

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// The states of a trial.
const (
	ProviderCheckTrialRunning = "running"
	ProviderCheckTrialPassed  = "passed"
	ProviderCheckTrialFailed  = "failed"
)

// The device's latest trial.
type ProviderCheckTrial struct {
	// one of the ProviderCheckTrial* states
	Status string `json:"status"`
	// after a failed trial only: from when on the next one may start. It
	// starts while the device is connected, or as it connects.
	NextTrialTime *time.Time `json:"next_trial_time,omitempty"`
	// after a failed trial only: what it failed on, one of the
	// ProviderIntentFailCause* values, absent when that is unknown
	Cause string `json:"cause,omitempty"`
}

// The trial a client's record tells, nil without a live record.
func newProviderCheckTrial(state *ProviderIntentState, settings *ProviderIntentSettings) *ProviderCheckTrial {
	if state == nil {
		return nil
	}
	switch state.Status {
	case ProviderIntentStatusPending:
		return &ProviderCheckTrial{Status: ProviderCheckTrialRunning}
	case ProviderIntentStatusQualified:
		return &ProviderCheckTrial{Status: ProviderCheckTrialPassed}
	case ProviderIntentStatusNormal, ProviderIntentStatusOverLimit:
		nextTrialTime := state.retryTime(settings).UTC()
		trial := &ProviderCheckTrial{Status: ProviderCheckTrialFailed, NextTrialTime: &nextTrialTime}
		switch state.FailCause {
		case ProviderIntentFailCauseNetworkChecks, ProviderIntentFailCauseReliability:
			trial.Cause = state.FailCause
		}
		return trial
	default:
		// a status of a later release
		return nil
	}
}

// Whether the client limit turned the client away, by its live record. While
// enforce_concurrent_clients is false, or the live switch plan_limits is
// closed, the limit is only counted and turns nobody away.
func providerIntentTurnedAway(state *ProviderIntentState) bool {
	return ConcurrentClientsEnforced() && state != nil && state.Status == ProviderIntentStatusOverLimit
}

// Adds what the live records of the network's clients tell to their facts. Every
// status and every count adds them here, before the facts decide anything. The
// records are in Redis: no caller holds a database connection for the read.
func addProviderIntentStates(ctx context.Context, networkId server.Id, allFacts []*providerStatusFacts) {
	clientIds := make([]server.Id, 0, len(allFacts))
	for _, facts := range allFacts {
		clientIds = append(clientIds, facts.clientId)
	}
	states := getProviderIntentStates(ctx, networkId, clientIds)
	settings := DefaultProviderIntentSettings()
	now := server.NowUtc()
	for _, facts := range allFacts {
		facts.setIntentState(states[facts.clientId], now, settings)
	}
}

// Adds what the client's record tells at `now`. The connected fact is refreshed
// a few times an hour, so for a while after a close it still says connected:
// the hold a client limit close begins (ProviderIntentState.LimitHolds) tells
// the close at once. Outside a hold the connected fact stands, since the client
// may be connected without provide intent, which leaves its record as it was.
func (self *providerStatusFacts) setIntentState(state *ProviderIntentState, now time.Time, settings *ProviderIntentSettings) {
	self.checkTrial = newProviderCheckTrial(state, settings)
	self.clientLimited = providerIntentTurnedAway(state)
	if self.clientLimited && slices.ContainsFunc(state.LimitHolds, func(hold ProviderIntentLimitHold) bool {
		return now.Before(hold.EndTime)
	}) {
		self.connected = false
	}
}
