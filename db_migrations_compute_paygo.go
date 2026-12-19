// Locate the metered billing steps in the linked compute ledger for the migration monitor.
package server

import "github.com/urnetwork/sidecar/model"

// The version of a metered billing step follows its position in MG-C1. A
// release without that group has no such version. Match the exact registered
// SQL so an insertion earlier in the ledger moves the monitor with the step.
func ComputePaygoMigrationVersion(id string) int {
	if !SidecarMgC1Linked() {
		return 0
	}
	switch id {
	case "compute_paygo", "compute_paygo_setup", "compute_paygo_usage", "compute_paygo_usage_period", "compute_paygo_sub":
	default:
		return 0
	}
	for _, step := range model.ComputeMigrationPart(model.ComputeMigrationGroupC1, model.ComputeMigrationOwnerBal) {
		if step.Id == id {
			return sqlMigrationVersion(step.Sql)
		}
	}
	return 0
}
