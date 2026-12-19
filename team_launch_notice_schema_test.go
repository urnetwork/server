// SPDX-License-Identifier: MPL-2.0

package server

import (
	"strings"
	"testing"
)

// A separate ordinary step with no default, backfill or changes to marketing.
func TestTeamLaunchNoticeMigration(t *testing.T) {
	version := TeamLaunchNoticeMigrationVersion()
	previous := ReengagementResultsOutboundMigrationVersion()
	if previous < 1 || version <= previous || MigrationCount() < version {
		t.Fatalf("outbound %d, notice %d, head %d", previous, version, MigrationCount())
	}
	if sql := strings.Join(strings.Fields(teamLaunchNoticeSql), " "); sql != "SET LOCAL lock_timeout = '2s'; ALTER TABLE account_preferences ADD COLUMN team_launch_notice_time timestamp NULL" {
		t.Fatalf("unexpected notice migration %q", sql)
	}
	t.Logf("outbound %d, notice %d, head %d", previous, version, MigrationCount())
}
