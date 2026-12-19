// Resolve the pending payment tables and indexes against this binary's migration list.
package server

import "github.com/urnetwork/sidecar/model"

// Each statement is its own migration. A pending build can see a table before
// the group marker or a following index. A release without the group sees none.
func ComputePaymentMigrationVersion(id string) int {
	for _, owner := range []string{model.ComputeMigrationOwnerInfer, model.ComputeMigrationOwnerGamma} {
		for _, step := range model.ComputeMigrationPart(model.ComputeMigrationGroupC2, owner) {
			if step.Id == id {
				return sqlMigrationVersion(step.Sql)
			}
		}
	}
	return 0
}
