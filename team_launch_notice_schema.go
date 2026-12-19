// SPDX-License-Identifier: MPL-2.0

package server

// NULL means no request. In particular, existing product-updates consent
// never enrolls anyone in this one notice (QD-2107).
const teamLaunchNoticeSql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE account_preferences ADD COLUMN team_launch_notice_time timestamp NULL
`

// The additive step has its own position before any linked pending groups.
func TeamLaunchNoticeMigrationVersion() int {
	return sqlMigrationVersion(teamLaunchNoticeSql)
}
