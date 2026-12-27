package monitor

import "github.com/urnetwork/server"

// Requires a team's switch for what it pays at other networks' sites only after its own pending marker (owner decision
// 1145).
func teamChargesMigrationContracts() []snMainnetMigrationContract {
	version := server.SidecarTeamChargesMigrationVersion()
	if version == 0 {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "team charges at other networks' sites", snMainnetMigrationColumns("network_team",
			snMainnetMigrationColumn{name: "visitor_charges_allowed", kind: "boolean", notNull: true, defaultExpression: "true"},
			snMainnetMigrationColumn{name: "visitor_charges_end_time", kind: "timestamp without time zone"},
		)),
	}
}
