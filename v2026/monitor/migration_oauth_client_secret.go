// Confidential oauth clients (server oauth_client_secret_schema.go) belong to
// the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One nullable column: the sha-256 hash of a confidential client's secret.
// Follow the migration's position after merges instead of pinning a number.
var oauthClientSecretMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.OauthClientSecretSchemaMigrationVersion(),
		"confidential oauth clients' secret hash",
		snMainnetMigrationColumns("oauth_client",
			snMainnetMigrationColumn{name: "client_secret_hash", kind: "bytea"}))
})
