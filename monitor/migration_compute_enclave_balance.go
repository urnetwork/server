// Check the private columns using catalog evidence, without reading
// any network's deadline, balance, room identity, month choice or the
// member and price a charge names.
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
		migrationCurrentSuffix(server.ComputeEnclaveMonthOffMigrationVersion(), "enclave month reserve choice",
			snMainnetMigrationColumns("compute_enclave",
				snMainnetMigrationColumn{name: "month_off", kind: "boolean", notNull: true, defaultExpression: "false"})),
		migrationCurrentSuffix(server.ComputeEnclaveChargeMigrationVersion(), "enclave charge terms",
			snMainnetMigrationColumns("compute_enclave",
				snMainnetMigrationColumn{name: "charge_member_id", kind: "uuid"},
				snMainnetMigrationColumn{name: "charge_catalog_version", kind: "bigint"},
				snMainnetMigrationColumn{name: "charge_price_read", kind: "bigint"},
				snMainnetMigrationColumn{name: "charge_cost_per_hour_nano_usd", kind: "bigint"})),
		migrationCurrentSuffix(server.ComputeEnclaveTermsMigrationVersion(), "enclave chip",
			snMainnetMigrationColumns("compute_enclave",
				snMainnetMigrationColumn{name: "chip_id", kind: "text"})),
		migrationCurrentSuffix(server.ComputeEnclaveIndexerMigrationVersion(), "indexer enclave start, stop and enrollment key",
			snMainnetMigrationColumns("compute_enclave",
				snMainnetMigrationColumn{name: "keeper_start", kind: "boolean", notNull: true, defaultExpression: "false"},
				snMainnetMigrationColumn{name: "stop_asked", kind: "boolean", notNull: true, defaultExpression: "false"},
				snMainnetMigrationColumn{name: "auth_key_id", kind: "uuid"})),
	}
}
