// The triage schema follows the original feedback marker. Older deployments
// are checked only for the conversation schema they link.
package monitor

import "github.com/urnetwork/server"

// Check the attribution columns and ensure a deleted network cannot retain a pause.
func feedbackTriageMigrationContracts() []snMainnetMigrationContract {
	version := server.CodeMigrationVersion("sidecar_feedback_triage")
	if version == 0 {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "support triage attribution and sender pauses",
			snMainnetMigrationColumns("feedback_event",
				snMainnetMigrationColumn{name: "triage_author", kind: "character varying(128)"},
				snMainnetMigrationColumn{name: "triage_write_id", kind: "character varying(32)"}),
			migrationFp2Table("feedback_pause"),
			snMainnetMigrationColumns("feedback_pause",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "agent", kind: "character varying(128)", notNull: true},
				snMainnetMigrationColumn{name: "author", kind: "character varying(128)", notNull: true},
				snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true}),
			snMainnetMigrationConstraints("feedback_pause", "PRIMARY KEY (network_id, agent)",
				"FOREIGN KEY (network_id) REFERENCES network(network_id) ON DELETE CASCADE")),
	}
}
