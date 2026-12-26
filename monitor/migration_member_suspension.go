package monitor

import "github.com/urnetwork/server"

// Requires what a suspended membership and a waiting removal keep only after their own pending marker (owner decision
// 1446).
func memberSuspensionMigrationContracts() []snMainnetMigrationContract {
	version := server.SidecarMemberSuspensionMigrationVersion()
	if version == 0 {
		return nil
	}
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(version, "suspended team members", snMainnetMigrationColumns("network_member",
			snMainnetMigrationColumn{name: "suspend_time", kind: "timestamp without time zone"},
			snMainnetMigrationColumn{name: "removal_wait_time", kind: "timestamp without time zone"}),
			migrationFp2Index("network_member", "network_member_removal_wait_time", "network_id, member_id", "(removal_wait_time IS NOT NULL)", false),
		),
	}
}
