// The new policy has its own finding census; the published three-member SQL
// remains byte-identical and continues to validate immutable historical rounds.
package server

import (
	"strings"
	"testing"
)

// Append-only generation preserves v1 and changes only explicitly scoped
// provider/policy guards, never historical rows, source graphs or triggers.
func TestCompetitionSnowTwoMemberMigrationPreservesHistoricalAuthority(t *testing.T) {
	historical := competitionSnowWinnerReviewMigration()
	sql := competitionSnowTwoMemberWinnerReviewMigration()
	if historical != competitionSnowWinnerReviewMigration() || !strings.Contains(sql, competitionSnowReviewFindingsSql) {
		t.Fatal("two-member migration changed the original Snow finding predicate")
	}
	for _, required := range []string{
		"('elected_winner_snow_union_v1','snow-qwen-gemma-muse-union','provider-default')",
		"('elected_winner_snow_union_v2','snow-qwen-gemma-union','provider-default')",
		"competition_v2_snow_review_findings_valid_v2(request jsonb)",
		"jsonb_array_length(request->'findings')<>12",
		"jsonb_array_length(request->'findings')<>18",
		"WHEN 'elected_winner_snow_union_v1' THEN competition_v2_snow_review_findings_valid(request)",
		"WHEN 'elected_winner_snow_union_v2' THEN competition_v2_snow_review_findings_valid_v2(request)",
		"competition_v2_snow_review_findings_valid_for_policy(review.review_json->'request',policy->>'winner_review_policy')",
		"THEN NOT competition_v2_snow_review_findings_valid_for_policy(request,round_policy->'automation_policy'->>'winner_review_policy')",
		"checkpoint IS DISTINCT FROM actual_checkpoint",
		"round and activated source closing policy disagree",
	} {
		if !strings.Contains(sql, required) {
			t.Errorf("two-member migration omitted %q", required)
		}
	}
	for _, forbidden := range []string{"CREATE TRIGGER", "FUNCTION competition_v2_source_authorized(", "FUNCTION competition_v2_source_graph_valid(", "UPDATE competition_", "DELETE FROM competition_"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("two-member migration rewrote unrelated authority: %s", forbidden)
		}
	}
}
