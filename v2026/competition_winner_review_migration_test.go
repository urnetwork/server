// Prospective guards preserve historical definitions and bind source to the
// elected winner.
package server

import (
	"strings"
	"testing"
)

// A changed migration template must never silently omit independent authority.
func TestCompetitionWinnerReviewMigrationPreservesLegacyAndBindsWinner(t *testing.T) {
	sql := competitionWinnerReviewMigration()
	for _, required := range []string{"competition_v2_winner_source_authorized", "competition_v2_winner_review_guard", "review.created_at>choice_at", "competition_v2_source_graph_valid", "current elected reward decision", "checkpoint IS DISTINCT FROM actual_checkpoint", "round and activated source closing policy disagree"} {
		if !strings.Contains(sql, required) {
			t.Fatalf("prospective migration omitted %q", required)
		}
	}
	if !strings.Contains(competitionAutomationStagingSourceGraphMigration, "review.created_at>choice_at") || strings.Contains(competitionAutomationStagingSourceGraphMigration, "winner_review_policy") {
		t.Fatal("historical migration was rewritten")
	}
}
