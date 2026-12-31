// Which tables hold contracts, for the database backups (server
// backup_contract_table_schema.go), belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// The view as the backup reads it, with the contracts' own table in it.
// Versioned by its position in the migration list.
var backupContractTableMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.BackupContractTableSchemaMigrationVersion(),
		"which tables hold contracts, for the backups",
		`EXISTS (SELECT 1 FROM pg_class WHERE oid=to_regclass('public.backup_contract_table') AND relkind='v')`,
		`(SELECT count(*) = 2 FROM information_schema.columns
			WHERE table_schema='public' AND table_name='backup_contract_table' AND column_name IN ('schema_name','table_name'))`,
	)
})
