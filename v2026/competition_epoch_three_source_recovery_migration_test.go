package server

import (
	"strings"
	"testing"
)

func TestCompetitionEpochThreeSourceRecoveryMigrationRetainsClock(t *testing.T) {
	sql := competitionEpochThreeSourceRecoveryMigration()
	for _, required := range []string{
		"CREATE UNIQUE INDEX competition_epoch_three_source_recovery_once",
		"imported_at<(checkpoint->>'deadline')::timestamp)",
		"imported_at>=(checkpoint->>'deadline')::timestamp",
		"imported_at<'2026-11-20 21:29:01'::timestamp",
		"prior.created_at<(checkpoint->>'deadline')::timestamp",
		"checkpoint IS DISTINCT FROM actual_checkpoint",
		"competition_official_review_request_authorized(predecessor_id,review.review_json->'request')",
		"build_ready_at",
		"AND NOT EXISTS(SELECT 1 FROM competition_automation_incident",
	} {
		if !strings.Contains(sql, required) {
			t.Fatalf("migration lost recovery boundary %q", required)
		}
	}
	for _, forbidden := range []string{"UPDATE competition_", "DELETE FROM competition_", "DROP ", "competition_v2_winner_checkpoint_guard"} {
		if strings.Contains(sql, forbidden) {
			t.Fatalf("migration modifies historical state or its guard: %q", forbidden)
		}
	}
}
