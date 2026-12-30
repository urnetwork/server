// The early access programs' table (server early_access_schema.go) belongs to
// the migration catalog.
package monitor

import "github.com/urnetwork/server"

// Follow the migration's position after merges instead of pinning a number.
var earlyAccessMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.EarlyAccessMigrationVersion(),
		"early access waitlist and members",
		migrationFp2Table("network_early_access"),
		snMainnetMigrationColumns("network_early_access",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "program", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "state", kind: "character varying(16)", notNull: true},
			snMainnetMigrationColumn{name: "request_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "admit_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "admit_path", kind: "character varying(16)"},
			snMainnetMigrationColumn{name: "admit_run_date", kind: "date"}),
		snMainnetMigrationConstraints("network_early_access",
			"PRIMARY KEY (network_id, program)",
			earlyAccessStateCheckDefinition),
		financialIndexArtifact("network_early_access", "network_early_access_program_state_request", "program, state, request_time, network_id"))
})

// The check as pg_get_constraintdef prints it on PostgreSQL 18.
const earlyAccessStateCheckDefinition = `CHECK (((((state)::text = 'waitlisted'::text) AND (request_time IS NOT NULL) AND (admit_time IS NULL) AND (admit_path IS NULL) AND (admit_run_date IS NULL)) OR (((state)::text = 'admitted'::text) AND (admit_time IS NOT NULL) AND (admit_path IS NOT NULL) AND ((admit_path)::text = ANY ((ARRAY['daily_fifo'::character varying, 'daily_random'::character varying])::text[])) AND (request_time IS NOT NULL) AND (admit_run_date IS NOT NULL)) OR (((state)::text = 'admitted'::text) AND (admit_time IS NOT NULL) AND (admit_path IS NOT NULL) AND ((admit_path)::text = 'manual'::text) AND (request_time IS NULL) AND (admit_run_date IS NULL))))`
