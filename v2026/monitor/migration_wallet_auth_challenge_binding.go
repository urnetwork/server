// What a wallet challenge was issued for, and to which network (server
// wallet_auth_challenge_binding_schema.go), belongs to the migration catalog.
package monitor

import (
	"github.com/urnetwork/server/v2026"
)

// Two nullable columns, versioned by the migration's position so the contract
// follows it wherever a merge places it.
var walletAuthChallengeBindingMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.WalletAuthChallengeBindingMigrationVersion(),
		"a wallet challenge records its purpose and network",
		snMainnetMigrationColumns("wallet_auth_challenge",
			snMainnetMigrationColumn{name: "purpose", kind: "character varying(32)"},
			snMainnetMigrationColumn{name: "network_id", kind: "uuid"}))
})
