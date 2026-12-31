// The final usage of a deleted contract (server db_provider_usage_final.go).
// A pass that deletes contracts names the SN epochs' floor to its transaction,
// and the archive's capture then copies none that closed before it: every
// epoch that could read such a contract is recorded, its root finalized, so
// its dispute time over, and its amounts written. A contract that closed after
// the floor is copied as before, and its copy goes with its week.
//
// The floor is read before each batch of the horizon's pass, which holds its
// horizon by the same read, and once a run by the due reaper. It can move back
// when an operator asks for a recorded epoch again; contracts deleted before
// that request are gone from the rebuild, copy or not: an epoch under the
// extender amendment refuses an archived contract with bytes.
//
// `finalUsage` in the horizon's runtime control switches it: `keep` copies
// every credit-bearing contract as before.
package model

import (
	"context"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// ContractHorizonControlFieldFinalUsage's values.
const (
	// a contract whose epochs are all recorded leaves no copy of its usage
	ContractHorizonFinalUsageDrop = "drop"
	// every credit-bearing contract leaves a copy
	ContractHorizonFinalUsageKeep = "keep"
)

// Whether the control's fields keep copies of final usage: `drop` and `keep`
// say so, an absent field is the settings', and any other value keeps them.
// Pure.
func contractHorizonKeepsFinalUsage(fields map[string]string, settings *ContractHorizonSettings) bool {
	value, ok := fields[ContractHorizonControlFieldFinalUsage]
	if !ok {
		return settings.KeepFinalUsage
	}
	return strings.TrimSpace(value) != ContractHorizonFinalUsageDrop
}

// The time a deleting transaction names as final, or nil to copy every
// credit-bearing contract: when the control keeps copies, when the database
// holds no epoch, and when an epoch's window cannot be placed (the zero time).
// Pure.
func contractUsageFinalTime(control *ContractHorizonControl, snFloor *time.Time) *time.Time {
	if control.KeepFinalUsage || snFloor == nil || snFloor.IsZero() {
		return nil
	}
	return snFloor
}

// Names finalTime to tx; nil names nothing.
func setContractUsageFinalInTx(ctx context.Context, tx server.PgTx, finalTime *time.Time) {
	if finalTime != nil {
		server.SetProviderUsageFinalInTx(ctx, tx, *finalTime)
	}
}

// The final time for a run that reads neither the control nor the floor for
// itself. The caller holds no connection. When either cannot be read, nil:
// copies are kept, the direction that loses nothing.
func readContractUsageFinalTime(ctx context.Context, settings *ContractHorizonSettings) *time.Time {
	control, err := GetContractHorizonControl(ctx, settings)
	if err == nil {
		var snFloor *time.Time
		if snFloor, err = readContractHorizonSnFloor(ctx, settings.ControlTimeout); err == nil {
			return contractUsageFinalTime(control, snFloor)
		}
	}
	if glog.V(1) {
		glog.Infof("[contract_usage_final]unread, copies are kept: %s\n", err)
	}
	return nil
}
