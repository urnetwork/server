// The Services form's second table is checked only by builds that carry its migration.
package monitor

import "github.com/urnetwork/server"

// services_inquiry holds the form's three newer kinds of request. Its index on create_time is
// what the 12-month deletion reads by, so a missing one is drift, not a detail.
func servicesInquiryMigrationContracts() []snMainnetMigrationContract {
	version := server.CodeMigrationVersion("services_inquiry")
	if version == 0 {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "Services inquiries beside the Embed leads",
			migrationFp2Table("services_inquiry"),
			snMainnetMigrationColumns("services_inquiry",
				snMainnetMigrationColumn{name: "lead_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true},
				snMainnetMigrationColumn{name: "inquiry_type", kind: "character varying(32)", notNull: true},
				snMainnetMigrationColumn{name: "name", kind: "character varying(256)", notNull: true},
				snMainnetMigrationColumn{name: "email", kind: "character varying(256)", notNull: true},
				snMainnetMigrationColumn{name: "company", kind: "character varying(256)", notNull: true},
				snMainnetMigrationColumn{name: "team_size", kind: "text"},
				snMainnetMigrationColumn{name: "machine_locations", kind: "text"},
				snMainnetMigrationColumn{name: "online_services", kind: "text"},
				snMainnetMigrationColumn{name: "current_tools", kind: "text"},
				snMainnetMigrationColumn{name: "message", kind: "text"},
				snMainnetMigrationColumn{name: "notify_time", kind: "timestamp without time zone"}),
			snMainnetMigrationConstraints("services_inquiry", "PRIMARY KEY (lead_id)"),
			migrationFp2Index("services_inquiry", "services_inquiry_create_time", "create_time", "", false)),
	}
}
