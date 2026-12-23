// SSO sign-ins keyed by the provider's subject (server
// sso_provider_sub_schema.go, model/auth_sso_subject.go) belong to the
// migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One nullable column, the provider's stable id of the account a sign-in row
// keeps, and a partial index over the rows that keep one. Follow the
// migration's position after merges instead of pinning a number.
var ssoProviderSubMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.SsoProviderSubSchemaMigrationVersion(),
		"sso sign-in rows keyed by the provider subject",
		snMainnetMigrationColumns("network_user_auth_sso",
			snMainnetMigrationColumn{name: "provider_sub", kind: "character varying(256)"}),
		migrationFp2Index("network_user_auth_sso", "network_user_auth_sso_provider_sub", "auth_type, provider_sub", "(provider_sub IS NOT NULL)", false))
})
