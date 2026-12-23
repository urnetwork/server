// The contract horizon a task carries from the reaper's runtime control. Close
// evidence followed it from 2026-11-01 and keeps its own window since
// 2026-11-23 (server/db_contract_close_evidence_horizon.go); the contract days
// (S1) and the provider work session journal still follow it.
package model

import (
	"context"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// ctx carrying the contract horizon (server.WithContractHorizon), which the
// contract days' retirement and the provider work session journal follow: the
// horizon reaper's, as its runtime control sets it now
// (GetContractHorizonControl with the reaper task's settings), while the
// reaper's mode is on, held to the SN epochs' floor as the reaper holds it
// (contractHorizonHeldForSnEpochs), so a day waits for the reaper rather than
// for its own statistics gate. One bounded Redis read and one bounded read of
// the floor. With the mode off or in a dry run, or when the control or the
// floor cannot be read, ctx is returned as is, so they keep
// server.ContractRetention. Close evidence does not read it
// (server.WithCloseEvidenceRetentionControl). Call it once per task run,
// before any transaction.
func WithContractHorizonControl(ctx context.Context) context.Context {
	settings := DefaultContractHorizonSettings()
	control, err := GetContractHorizonControl(ctx, settings)
	if err != nil {
		glog.V(1).Infof("[cp]contract horizon control unread, the contract days keep %s: %s\n", server.ContractRetention, err)
		return ctx
	}
	if control.Mode != ContractHorizonModeOn {
		return ctx
	}
	snFloor, err := readContractHorizonSnFloor(ctx, settings.ControlTimeout)
	if err != nil {
		glog.V(1).Infof("[cp]SN epochs' floor unread, the contract days keep %s: %s\n", server.ContractRetention, err)
		return ctx
	}
	return server.WithContractHorizon(ctx, contractHorizonHeldForSnEpochs(server.NowUtc(), control.Horizon, snFloor))
}
