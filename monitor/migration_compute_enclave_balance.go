// Check both private columns using catalog evidence, without reading
// any network's deadline, balance or room identity.
package monitor

import "github.com/urnetwork/server"

func computeEnclaveBalanceMigrationContracts() []snMainnetMigrationContract {
	if !server.SidecarMgC3Linked() {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(server.ComputeEnclaveBalanceMigrationVersion(), "enclave funded deadline and restart eligibility",
			snMainnetMigrationColumns("compute_enclave",
				snMainnetMigrationColumn{name: "balance_stop_time", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "balance_restart", kind: "boolean", notNull: true, defaultExpression: "false"})),
	}
}
