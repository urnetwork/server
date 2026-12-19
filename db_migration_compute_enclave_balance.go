// Match the monitor to the exact pending statement even if earlier
// migration groups grow before promotion.
package server

import "github.com/urnetwork/sidecar/model"

// The version carrying the private funded deadline and restart eligibility.
func ComputeEnclaveBalanceMigrationVersion() int {
	if SidecarMgC3Linked() {
		for _, step := range model.ComputeMigrationPart(model.ComputeMigrationGroupC3, model.ComputeMigrationOwnerEnc) {
			if step.Id == "compute_enclave_balance_stop" {
				return sqlMigrationVersion(step.Sql)
			}
		}
	}
	return 0
}
