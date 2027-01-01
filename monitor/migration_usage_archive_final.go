// The usage archive's capture that leaves no copy of final usage (server
// db_provider_usage_final.go) belongs to the migration catalog.
package monitor

import (
	"strings"

	"github.com/urnetwork/server"
)

// One function replacement, versioned by its position in the migration list.
// The function keeps its name, signature and triggers
// (providerUsageArchiveArtifactQuery pins those); the migration publishes its
// body.
var providerUsageFinalSkipMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProviderUsageFinalSkipMigrationVersion(),
		"the usage archive's capture leaves no copy of final usage",
		`EXISTS (
	SELECT 1 FROM pg_proc AS actual
	WHERE actual.oid=to_regprocedure('public.transfer_contract_usage_archive_capture()')
		AND actual.prorettype='trigger'::regtype AND actual.pronargs=0
		AND actual.prolang=(SELECT oid FROM pg_language WHERE lanname='plpgsql')
		AND actual.prosrc='`+strings.ReplaceAll(server.ProviderUsageArchiveCaptureFunctionBodySql, "'", "''")+`'
)`,
	)
})
