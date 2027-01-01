// The settlement's answers about a contract's user (server
// contract_usage_answer_schema.go) belong to the migration catalog: a nullable
// column and a one-row table, a migration each.
package monitor

import "github.com/urnetwork/server"

// Follow the migrations' positions after merges instead of pinning numbers.
var contractUsageAnswerMigrationContracts = migrationCatalogValue(func() []snMainnetMigrationContract {
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(
			server.ContractUsageAnswerSchemaMigrationVersion(),
			"the settlement's answers about a contract's user",
			snMainnetMigrationColumns("transfer_contract",
				snMainnetMigrationColumn{name: "usage_answer", kind: "bigint"})),
		migrationCurrentSuffix(
			server.StMeasurementNetworksSchemaMigrationVersion(),
			"the payer networks a close leaves out of the pool",
			migrationFp2Table("st_measurement_networks"),
			snMainnetMigrationColumns("st_measurement_networks",
				snMainnetMigrationColumn{name: "singleton_id", kind: "integer", notNull: true},
				snMainnetMigrationColumn{name: "network_ids", kind: "uuid[]", notNull: true},
				snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
			snMainnetMigrationConstraints("st_measurement_networks",
				"PRIMARY KEY (singleton_id)",
				"CHECK ((singleton_id = 1))")),
	}
})
