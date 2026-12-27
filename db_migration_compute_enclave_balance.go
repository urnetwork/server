// Match the monitor to the exact pending statements even if earlier
// migration groups grow before promotion.
package server

import "github.com/urnetwork/sidecar/model"

// The version carrying the private funded deadline and restart eligibility.
func ComputeEnclaveBalanceMigrationVersion() int {
	return computeEnclaveMigrationVersion("compute_enclave_balance_stop")
}

// The version carrying the person's choice of no month reserve.
func ComputeEnclaveMonthOffMigrationVersion() int {
	return computeEnclaveMigrationVersion("compute_enclave_month_off")
}

// The version carrying what an incarnation's charges name.
func ComputeEnclaveChargeMigrationVersion() int {
	return computeEnclaveMigrationVersion("compute_enclave_charge")
}

// The version carrying the chip an incarnation was started on.
func ComputeEnclaveTermsMigrationVersion() int {
	return computeEnclaveMigrationVersion("compute_enclave_terms")
}

// The version carrying how an indexer's incarnation started and ended, and its one enrollment key.
func ComputeEnclaveIndexerMigrationVersion() int {
	return computeEnclaveMigrationVersion("compute_enclave_indexer")
}

// The version of the enclave's pending step named id, 0 where this binary links none.
func computeEnclaveMigrationVersion(id string) int {
	if SidecarMgC3Linked() {
		for _, step := range model.ComputeMigrationPart(model.ComputeMigrationGroupC3, model.ComputeMigrationOwnerEnc) {
			if step.Id == id {
				return sqlMigrationVersion(step.Sql)
			}
		}
	}
	return 0
}
