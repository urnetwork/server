// What a client's row keeps of its connections, which are deleted as they
// close (server network_client_connect_facts_schema.go, owner 2026-12-10),
// belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Without the columns the connect service cannot register a connection. Both
// are nullable with no default, so every row stored before them reads NULL.
var networkClientConnectFactsMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.NetworkClientConnectFactsSchemaVersion(),
		"a client's latest price tier and whether it ever connected",
		snMainnetMigrationColumns("network_client",
			snMainnetMigrationColumn{name: "price_tier", kind: "character varying(32)"},
			snMainnetMigrationColumn{name: "has_connected", kind: "boolean"}))
})
