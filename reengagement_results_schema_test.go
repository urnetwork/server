// SPDX-License-Identifier: MPL-2.0

package server

import (
	"strings"
	"testing"
)

// The new count columns are a distinct additive step in either build.
// A concurrent migration may be appended before or after that step.
func TestReengagementResultsTeamAnswersMigration(t *testing.T) {
	previous := ReengagementResultsOutboundMigrationVersion()
	version := ReengagementResultsTeamAnswersMigrationVersion()
	if previous < 1 || version <= previous || MigrationCount() < version {
		t.Fatalf("prior %d, new %d, head %d", previous, version, MigrationCount())
	}
	sql := strings.Join(strings.Fields(reengagementResultsTeamAnswersSql), " ")
	if sql != "SET LOCAL lock_timeout = '2s'; ALTER TABLE reengagement_results_daily ADD COLUMN answers_bill integer NOT NULL DEFAULT 0, ADD COLUMN answers_labs integer NOT NULL DEFAULT 0" {
		t.Fatalf("unexpected change to the Team results schema %s", sql)
	}
	t.Logf("outbound version %d, Team choices version %d, head %d", previous, version, MigrationCount())
}
