// What the sign-in providers' identity tokens were used for (server
// sign_in_token_use_schema.go, model/sign_in_token_use.go) belongs to the
// migration catalog.
package monitor

import "github.com/urnetwork/server"

// One durable ordinary table and the index that clears it: each token's hash
// with its first use. Follow the migration's position after merges instead of
// pinning a number.
var signInTokenUseMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.SignInTokenUseSchemaMigrationVersion(),
		"sign-in token uses",
		migrationFp2Table("sign_in_token_use"),
		snMainnetMigrationColumns("sign_in_token_use",
			snMainnetMigrationColumn{name: "token_hash", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "secret_hash", kind: "bytea"},
			snMainnetMigrationColumn{name: "expire_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "use_kind", kind: "character varying(16)"},
			snMainnetMigrationColumn{name: "use_by_hash", kind: "bytea"},
			snMainnetMigrationColumn{name: "checked", kind: "boolean", notNull: true, defaultExpression: "false"},
			snMainnetMigrationColumn{name: "check_by_hash", kind: "bytea"}),
		snMainnetMigrationConstraints("sign_in_token_use", "PRIMARY KEY (token_hash)"),
		migrationFp2Index("sign_in_token_use", "sign_in_token_use_expire_time", "expire_time", "", false))
})
