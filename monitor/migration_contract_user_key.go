// The keys of the contracts' user side and the switches that leave the user
// out of a contract's record (server contract_user_key_schema.go) belong to the
// migration catalog: an unlogged table and a one-row table, a migration each.
package monitor

import "github.com/urnetwork/server"

// Follow the migrations' positions after merges instead of pinning numbers.
var contractUserKeyMigrationContracts = migrationCatalogValue(func() []snMainnetMigrationContract {
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(
			server.ContractUserKeySchemaMigrationVersion(),
			"the keys of the contracts' user side",
			// a logged table would put the keys into the WAL, every standby and
			// every backup
			`EXISTS (SELECT 1 FROM pg_class WHERE oid=to_regclass('public.contract_user_key')
		AND relkind='r' AND relpersistence='u')`,
			snMainnetMigrationColumns("contract_user_key",
				snMainnetMigrationColumn{name: "key_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "purpose", kind: "smallint", notNull: true},
				snMainnetMigrationColumn{name: "user_key", kind: "bytea", notNull: true},
				snMainnetMigrationColumn{name: "seal_start_time", kind: "timestamp without time zone", notNull: true},
				snMainnetMigrationColumn{name: "seal_end_time", kind: "timestamp without time zone", notNull: true},
				snMainnetMigrationColumn{name: "open_end_time", kind: "timestamp without time zone", notNull: true}),
			snMainnetMigrationConstraints("contract_user_key", "PRIMARY KEY (key_id)")),
		migrationCurrentSuffix(
			server.ContractUserCutSchemaMigrationVersion(),
			"the switches of a contract's user side",
			migrationFp2Table("contract_user_cut"),
			snMainnetMigrationColumns("contract_user_cut",
				snMainnetMigrationColumn{name: "singleton_id", kind: "integer", notNull: true},
				snMainnetMigrationColumn{name: "side_records", kind: "boolean"},
				snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
			snMainnetMigrationConstraints("contract_user_cut",
				"PRIMARY KEY (singleton_id)",
				"CHECK ((singleton_id = 1))")),
	}
})
