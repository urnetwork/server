package controller

import (
	"errors"
	"fmt"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026/model"
)

// A companion request that found no origin is Setup from a window, a derived
// client, and keeps every other answer: Reliability from a top-level client,
// such as a provider returning traffic to a window, or for a non-companion
// request's Stream fallback, and contractResultError's answer to every other
// failure.
func TestContractRequestResultErrorAnswersAWindowCompanionMissWithSetup(t *testing.T) {
	for _, c := range []struct {
		err             error
		companion       bool
		sourceLifecycle model.NetworkClientLifecycle
		want            protocol.ContractError
	}{
		{err: model.ErrMissingCompanionOrigin, companion: true, sourceLifecycle: model.NetworkClientLifecycleActiveDerived, want: protocol.ContractError_Setup},
		{err: fmt.Errorf("wrapped: %w", model.ErrMissingCompanionOrigin), companion: true, sourceLifecycle: model.NetworkClientLifecycleActiveDerived, want: protocol.ContractError_Setup},
		{err: model.ErrMissingCompanionOrigin, companion: true, sourceLifecycle: model.NetworkClientLifecycleInactiveDerived, want: protocol.ContractError_Setup},
		{err: model.ErrMissingCompanionOrigin, companion: true, sourceLifecycle: model.NetworkClientLifecycleActiveTop, want: protocol.ContractError_Reliability},
		{err: model.ErrMissingCompanionOrigin, companion: true, sourceLifecycle: model.NetworkClientLifecycleMissing, want: protocol.ContractError_Reliability},
		{err: model.ErrMissingCompanionOrigin, companion: true, sourceLifecycle: model.NetworkClientLifecycle("control"), want: protocol.ContractError_Reliability},
		{err: model.ErrMissingCompanionOrigin, companion: false, sourceLifecycle: model.NetworkClientLifecycleActiveDerived, want: protocol.ContractError_Reliability},
		{err: errContractDestinationInactive, companion: true, sourceLifecycle: model.NetworkClientLifecycleActiveDerived, want: protocol.ContractError_Reliability},
		{err: model.ErrActiveClientNotFound, companion: true, sourceLifecycle: model.NetworkClientLifecycleActiveDerived, want: protocol.ContractError_NoPermission},
		{err: errors.New("Insufficient balance (0)."), companion: true, sourceLifecycle: model.NetworkClientLifecycleActiveDerived, want: protocol.ContractError_InsufficientBalance},
		{err: errors.New("postgres unavailable"), companion: true, sourceLifecycle: model.NetworkClientLifecycleActiveDerived, want: protocol.ContractError_Setup},
	} {
		if got := contractRequestResultError(c.err, c.companion, c.sourceLifecycle); got != c.want {
			t.Errorf("contractRequestResultError(%v, companion=%t, %s) = %s, want %s", c.err, c.companion, c.sourceLifecycle, got, c.want)
		}
	}
}
