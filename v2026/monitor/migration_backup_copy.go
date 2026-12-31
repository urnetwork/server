// What a backup takes out of its own copy before it writes any file (server
// backup_copy_schema.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// The function that returns the statements. Versioned by its position in the
// migration list.
var backupCopyMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.BackupCopySchemaMigrationVersion(),
		"what a backup takes out of its copy before any file",
		`EXISTS (SELECT 1 FROM pg_proc WHERE oid=to_regprocedure('public.backup_copy_statements()') AND proretset AND provolatile='s')`)
})
