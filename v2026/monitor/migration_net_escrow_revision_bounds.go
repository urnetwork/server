// transfer_contract's escrow revision trigger with its escrow read bounded by
// the ids of the contracts it reads escrow for (server
// db_net_escrow_revision_bounds.go, incident 2026-12-01) belongs to the
// migration catalog.
package monitor

import (
	"strings"

	"github.com/urnetwork/server/v2026"
)

// One function replacement, versioned by its position in the migration list,
// so the contract follows it wherever a merge places it. The function keeps its
// name, signature and triggers (netEscrowRevisionArtifactQuery pins those); the
// migration publishes its body and its custom-plan configuration.
var netEscrowContractsBoundedRevisionMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.NetEscrowContractsBoundedRevisionMigrationVersion(),
		"transfer_contract's escrow revision trigger reads only its contracts' escrow partitions",
		netEscrowContractsBoundedRevisionArtifactQuery(),
	)
})

// The function as the migration installs it.
var netEscrowContractsBoundedRevisionArtifactQuery = migrationCatalogValue(func() string {
	return `EXISTS (
	SELECT 1 FROM pg_proc AS actual
	WHERE actual.oid=to_regprocedure('public.transfer_contract_escrow_revision()')
		AND actual.prorettype='trigger'::regtype AND actual.pronargs=0
		AND actual.prolang=(SELECT oid FROM pg_language WHERE lanname='plpgsql')
		AND actual.prokind='f' AND actual.provolatile='v' AND actual.proparallel='u'
		AND NOT actual.prosecdef AND NOT actual.proleakproof AND NOT actual.proisstrict
		AND actual.proconfig=ARRAY['` + server.NetEscrowContractsBoundedRevisionFunctionConfig + `']::text[]
		AND actual.prosrc='` + strings.ReplaceAll(server.NetEscrowContractsBoundedRevisionFunctionBodySql, "'", "''") + `'
)`
})
