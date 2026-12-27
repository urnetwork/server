// The stored latency split of the reliability blocks (server
// client_reliability_latency_share_schema.go, model/subnet_latency_split.go)
// belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Without the column the taskworker that drains reliability cannot store a
// row's share. It is nullable with no default: a row written before it, or one
// the split does not apply to, reads NULL and keeps an equal share.
var clientReliabilityLatencyShareMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ClientReliabilityLatencyShareSchemaMigrationVersion(),
		"the latency split's stored share of a reliability block",
		snMainnetMigrationColumns("client_reliability",
			snMainnetMigrationColumn{name: "latency_share_ppb", kind: "bigint"}))
})
