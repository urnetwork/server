package monitor

import "github.com/urnetwork/server"

// Requires the day a network's files with us go after its plan's end, the mails that told it, and the checkouts whose
// money is still to come, only after their own pending marker (owner decision 1504).
func planEndNoticeMigrationContracts() []snMainnetMigrationContract {
	version := server.SidecarPlanEndNoticeMigrationVersion()
	if version == 0 {
		return nil
	}
	const timestamp = "timestamp without time zone"
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "the deletion after a network's plan's end and its mails",
			migrationFp2Table("network_plan_end_deletion"),
			snMainnetMigrationColumns("network_plan_end_deletion",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "unpaid_time", kind: timestamp, notNull: true},
				snMainnetMigrationColumn{name: "chosen", kind: "boolean", notNull: true},
				snMainnetMigrationColumn{name: "delete_time", kind: timestamp, notNull: true},
				snMainnetMigrationColumn{name: "byte_count", kind: "bigint", notNull: true},
				snMainnetMigrationColumn{name: "look_time", kind: timestamp},
				snMainnetMigrationColumn{name: "told_lead_days", kind: "integer"},
				snMainnetMigrationColumn{name: "told_time", kind: timestamp},
				snMainnetMigrationColumn{name: "held_time", kind: timestamp},
				snMainnetMigrationColumn{name: "held_reason", kind: "character varying(16)"},
				snMainnetMigrationColumn{name: "start_time", kind: timestamp},
				snMainnetMigrationColumn{name: "deleted_time", kind: timestamp}),
			snMainnetMigrationConstraints("network_plan_end_deletion", "PRIMARY KEY (network_id)"),
			migrationFp2Table("network_plan_end_notice"),
			snMainnetMigrationColumns("network_plan_end_notice",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "message_key", kind: "character varying(64)", notNull: true},
				snMainnetMigrationColumn{name: "unpaid_time", kind: timestamp, notNull: true},
				snMainnetMigrationColumn{name: "lead_days", kind: "integer", notNull: true},
				snMainnetMigrationColumn{name: "queue_time", kind: timestamp, notNull: true},
				snMainnetMigrationColumn{name: "sent_time", kind: timestamp},
				snMainnetMigrationColumn{name: "fail_time", kind: timestamp}),
			snMainnetMigrationConstraints("network_plan_end_notice", "PRIMARY KEY (network_id, message_key)"),
			migrationFp2Table("network_checkout_unpaid"),
			snMainnetMigrationColumns("network_checkout_unpaid",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "checkout_id", kind: "character varying(255)", notNull: true},
				snMainnetMigrationColumn{name: "end_time", kind: timestamp, notNull: true}),
			snMainnetMigrationConstraints("network_checkout_unpaid", "PRIMARY KEY (network_id, checkout_id)"),
		),
	}
}
