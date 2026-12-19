// The monitor follows the ledger's registered statements through pending
// migration reordering. Release builds have no pending versions.
package server

import "github.com/urnetwork/sidecar/model"

// Look up a direct overrun step by the exact statement registered in mg-c1.
func ComputeOverrunMigrationVersion(id string) int {
	if !SidecarMgC1Linked() {
		return 0
	}
	for _, step := range model.ComputeMigrationPart(model.ComputeMigrationGroupC1, model.ComputeMigrationOwnerBal) {
		if step.Id == id {
			return sqlMigrationVersion(step.Sql)
		}
	}
	return 0
}
