// The refresh family an authorization code's exchange issued (server
// oauth_code_refresh_family_schema.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One nullable column: the family of the refresh token a code's exchange
// issued, which a reuse of the code revokes. Follow the migration's position
// after merges instead of pinning a number.
var oauthCodeRefreshFamilyMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.OauthCodeRefreshFamilySchemaMigrationVersion(),
		"an authorization code's refresh family",
		snMainnetMigrationColumns("oauth_authorization_code",
			snMainnetMigrationColumn{name: "refresh_family_id", kind: "uuid"}))
})
