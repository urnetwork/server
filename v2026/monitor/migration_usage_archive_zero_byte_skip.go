// The usage archive's capture that leaves no copy of a zero-byte snapshot
// (server db_provider_usage_archive.go; owner 2026-12-17, zero-usage contracts
// are dropped at close) belongs to the migration catalog.
package monitor

import (
	"strings"

	"github.com/urnetwork/server/v2026"
)

// One function replacement, versioned by its position in the migration list,
// so the contract follows it wherever a merge places it. The function keeps its
// name, signature and triggers (providerUsageArchiveArtifactQuery pins those);
// the migration publishes its body.
var providerUsageArchiveZeroByteSkipMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProviderUsageArchiveZeroByteSkipMigrationVersion(),
		"the usage archive's capture leaves no copy of a zero-byte snapshot",
		providerUsageArchiveZeroByteSkipArtifactQuery(),
	)
})

// The function as the migration installs it.
var providerUsageArchiveZeroByteSkipArtifactQuery = migrationCatalogValue(func() string {
	return `EXISTS (
	SELECT 1 FROM pg_proc AS actual
	WHERE actual.oid=to_regprocedure('public.transfer_contract_usage_archive_capture()')
		AND actual.prorettype='trigger'::regtype AND actual.pronargs=0
		AND actual.prolang=(SELECT oid FROM pg_language WHERE lanname='plpgsql')
		AND actual.prosrc='` + strings.ReplaceAll(server.ProviderUsageArchiveCaptureFunctionBodySql, "'", "''") + `'
)`
})
