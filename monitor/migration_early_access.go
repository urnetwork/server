// The early access programs' tables (server early_access_schema.go; mmm
// SIDECAR-BETA.md §3) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server"

// Three durable ordinary tables: the waitlist and members keyed by network and
// program, with its request-order index; the daily job's run rows keyed by
// program and UTC day; and the pause switch keyed by program. Each pins its
// columns, its key and its checks; the waitlist's check is the state rule (a
// waitlisted row holds nothing of an admission, a member its admission, a
// daily path its run's day). The contract follows the migration's position
// after merges instead of pinning a number. The default expressions and the
// constraint and index definitions are the catalog's own text on PostgreSQL 18.
var earlyAccessMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.EarlyAccessMigrationVersion(),
		"early access waitlist, runs and pause",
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
		financialIndexArtifact("network_early_access", "network_early_access_program_state_request", "program, state, request_time, network_id"),
		migrationFp2Table("early_access_run"),
		snMainnetMigrationColumns("early_access_run",
			snMainnetMigrationColumn{name: "program", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "run_date", kind: "date", notNull: true},
			snMainnetMigrationColumn{name: "mode", kind: "character varying(16)", notNull: true},
			snMainnetMigrationColumn{name: "config_digest", kind: "character varying(64)", notNull: true},
			snMainnetMigrationColumn{name: "admitted_fifo_count", kind: "integer", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "admitted_random_count", kind: "integer", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "admitted_manual_count", kind: "integer", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "start_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "finish_time", kind: "timestamp without time zone"}),
		snMainnetMigrationConstraints("early_access_run",
			"PRIMARY KEY (program, run_date)",
			earlyAccessRunModeCheckDefinition,
			earlyAccessRunCountCheckDefinition),
		migrationFp2Table("early_access_state"),
		snMainnetMigrationColumns("early_access_state",
			snMainnetMigrationColumn{name: "program", kind: "character varying(32)", notNull: true},
			snMainnetMigrationColumn{name: "paused", kind: "boolean", notNull: true},
			snMainnetMigrationColumn{name: "pause_reason", kind: "character varying(16)"},
			snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("early_access_state",
			"PRIMARY KEY (program)",
			earlyAccessStateReasonCheckDefinition))
})

// The checks as pg_get_constraintdef prints them on PostgreSQL 18.
const (
	earlyAccessStateCheckDefinition       = `CHECK (((((state)::text = 'waitlisted'::text) AND (request_time IS NOT NULL) AND (admit_time IS NULL) AND (admit_path IS NULL) AND (admit_run_date IS NULL)) OR (((state)::text = 'admitted'::text) AND (admit_time IS NOT NULL) AND (admit_path IS NOT NULL) AND ((admit_path)::text = ANY ((ARRAY['daily_fifo'::character varying, 'daily_random'::character varying])::text[])) AND (request_time IS NOT NULL) AND (admit_run_date IS NOT NULL)) OR (((state)::text = 'admitted'::text) AND (admit_time IS NOT NULL) AND (admit_path IS NOT NULL) AND ((admit_path)::text = 'manual'::text) AND (request_time IS NULL) AND (admit_run_date IS NULL))))`
	earlyAccessRunModeCheckDefinition     = `CHECK (((mode)::text = ANY ((ARRAY['off'::character varying, 'dry_run'::character varying, 'on'::character varying])::text[])))`
	earlyAccessRunCountCheckDefinition    = `CHECK (((0 <= admitted_fifo_count) AND (0 <= admitted_random_count) AND (0 <= admitted_manual_count)))`
	earlyAccessStateReasonCheckDefinition = `CHECK (((paused AND (pause_reason IS NOT NULL) AND ((pause_reason)::text = ANY ((ARRAY['capacity'::character varying, 'fixing'::character varying, 'review'::character varying])::text[]))) OR ((NOT paused) AND (pause_reason IS NULL))))`
)
