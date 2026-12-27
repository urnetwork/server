package monitor

import "github.com/urnetwork/server"

// Requires the table that keeps the day a network's plan ended only after its own pending marker (owner decision 1504).
func planEndMigrationContracts() []snMainnetMigrationContract {
	version := server.SidecarPlanEndMigrationVersion()
	if version == 0 {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "the day a network's plan ended",
			migrationFp2Table("network_plan_end"),
			snMainnetMigrationColumns("network_plan_end",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "plan_end_time", kind: "timestamp without time zone"},
				snMainnetMigrationColumn{name: "chosen", kind: "boolean"},
				snMainnetMigrationColumn{name: "unpaid_time", kind: "timestamp without time zone"}),
			snMainnetMigrationConstraints("network_plan_end", "PRIMARY KEY (network_id)"),
		),
	}
}
