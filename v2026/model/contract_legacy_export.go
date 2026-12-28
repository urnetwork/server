// The contract horizon reaper's payment and block rules, for the legacy export
// (server/db_contract_legacy_export.go): what its keep set must agree with.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// What the reaper keeps contracts by at now: the completion time that discharges
// a payment's sweeps, and the operator blocks whose points can still be awarded.
// A run of the reaper reads the same (RemoveContractsPastHorizon).
func ContractLegacyExportPolicyAt(ctx context.Context, now time.Time) (policy *server.ContractLegacyExportPolicy, returnErr error) {
	policy = &server.ContractLegacyExportPolicy{
		Now:                     now.UTC(),
		PaymentDischargeTime:    now.UTC().Add(-CompletedContractExpiration),
		BlockPointsWindowStarts: []time.Time{},
		BlockPointsWindowEnds:   []time.Time{},
	}
	transition, err := server.LoadProviderPayoutEarningPolicy(ctx)
	if err != nil {
		return nil, err
	}
	if transition != nil {
		policy.BlockPointsWindowStarts, policy.BlockPointsWindowEnds, err = OperatorBlockPointsPendingWindows(ctx, transition.Cutoff, now.UTC())
		if err != nil {
			return nil, err
		}
	}
	return policy, nil
}
