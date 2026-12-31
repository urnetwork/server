// How a backup takes the users of open contracts out of its own copy (server
// backup_contract_user_schema.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server"

// The unlink's switch, since when it has been on, the function that returns the
// statements and the one that says whether a sender is left. Versioned by its position in the migration list.
var backupContractUserMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.BackupContractUserSchemaMigrationVersion(),
		"how a backup takes the users of open contracts out of its copy",
		snMainnetMigrationColumns("contract_user_cut",
			snMainnetMigrationColumn{name: "unlink_at_close", kind: "boolean"},
			snMainnetMigrationColumn{name: "unlink_at_close_time", kind: "timestamp without time zone"}),
		`EXISTS (SELECT 1 FROM pg_proc WHERE oid=to_regprocedure('public.backup_contract_user_statements()') AND proretset AND provolatile='s')`,
		`EXISTS (SELECT 1 FROM pg_proc WHERE oid=to_regprocedure('public.backup_contracts_destination_only()') AND NOT proretset AND provolatile='s')`)
})
