// The Pro (Founder) table and its cutoff (server network_founder_schema.go,
// model/network_founder_model.go; owner 2026-11-24): a durable ordinary table,
// then the cutoff that fills it once, two migrations with a contract each.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table keyed by the network: its state, basis, cap and
// cutoff NOT NULL, the trial, lapse and loss nullable. Follow the migration's
// position after merges instead of pinning a number.
var networkFounderMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.NetworkFounderSchemaMigrationVersion(),
		"Pro (Founder) table",
		migrationFp2Table("network_founder"),
		snMainnetMigrationColumns("network_founder",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "state", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "basis", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "proxy_limit", kind: "integer", notNull: true},
			snMainnetMigrationColumn{name: "cutoff_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "trial_market", kind: "character varying(64)"},
			snMainnetMigrationColumn{name: "trial_reference", kind: "character varying(1024)"},
			snMainnetMigrationColumn{name: "trial_start_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "trial_end_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "convert_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "lapse_start_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "lost_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "lost_reason", kind: "character varying(32)"},
			snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true, defaultExpression: "now()"},
			snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true, defaultExpression: "now()"}),
		snMainnetMigrationConstraints("network_founder", "PRIMARY KEY (network_id)"))
})

// The cutoff only inserts rows: it publishes no schema of its own, and as with
// every data step in this catalog its rows are not monitored. What it wrote
// into is the published artifact: network_founder, durable, keyed by the
// network, with the state and cap the cutoff sets. The owner's grant
// (bringyourctl network founder --grant, from 2026-12-17) inserts more rows of
// the same shape (basis owner_grant) and changes no schema, so neither
// contract changes with it.
var networkFounderCutoffMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.NetworkFounderCutoffMigrationVersion(),
		"Pro (Founder) cutoff",
		migrationFp2Table("network_founder"),
		snMainnetMigrationColumns("network_founder",
			snMainnetMigrationColumn{name: "state", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "proxy_limit", kind: "integer", notNull: true}),
		snMainnetMigrationConstraints("network_founder", "PRIMARY KEY (network_id)"))
})
