// The country and contact email of a self-serve Embed request (server
// embed_request_contact_schema.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server"

// Two columns on the request and on its history, from one migration. Follow
// the migration's position after merges instead of pinning a number. The
// default expression is the catalog's own text on PostgreSQL 18.
var embedRequestContactMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	columns := []snMainnetMigrationColumn{
		{name: "country_code", kind: "character varying(2)", notNull: true, defaultExpression: "''::character varying"},
		{name: "contact_email", kind: "character varying(254)", notNull: true, defaultExpression: "''::character varying"},
	}
	return migrationCurrentSuffix(
		server.EmbedRequestContactSchemaMigrationVersion(),
		"the country and contact email of an Embed request",
		snMainnetMigrationColumns("embed_request", columns...),
		snMainnetMigrationColumns("embed_request_history", columns...))
})
