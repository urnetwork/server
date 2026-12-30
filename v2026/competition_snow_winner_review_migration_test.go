// The Snow review migration leaves the historical guards as they were.
package server

import (
	"strings"
	"testing"
)

// An IF condition's unparenthesized CASE exposes its inner THEN to PL/pgSQL's
// expression terminator. Keep it grouped.
func TestCompetitionSnowReviewMigrationGroupsConditionalCase(t *testing.T) {
	sql := competitionSnowWinnerReviewMigration()
	if !strings.Contains(sql, "OR (CASE WHEN round_policy->'automation_policy'") ||
		!strings.Contains(sql, "COALESCE(f->>'model','')<>'') END)") ||
		strings.Contains(sql, "OR CASE WHEN round_policy->'automation_policy'") {
		t.Fatal("Snow identity IF condition contains an ungrouped CASE expression")
	}
}

// Scope changes replace guards, never historical rows, the source graph or triggers.
func TestCompetitionSnowReviewMigrationPreservesHistoricalAndSourceGuards(t *testing.T) {
	historical := competitionWinnerReviewProviderMigration()
	sql := competitionSnowWinnerReviewMigration()
	for _, required := range []string{
		"('elected_winner_sol61max_v1','gpt-6.1-sol','max')",
		"('elected_winner_gpt54mini_xhigh_v1','gpt-5.4-mini','xhigh')",
		"('elected_winner_snow_union_v1','snow-qwen-gemma-muse-union','provider-default')",
		"CREATE OR REPLACE FUNCTION competition_v2_review_identity_guard",
		"THEN NOT competition_v2_snow_review_findings_valid(request)",
		"ELSE jsonb_array_length(request->'findings')<>6",
		"jsonb_array_length(request->'findings')<>18",
		"count(DISTINCT (f->>'model',f->>'criterion'))",
		"'qwen3.8-27b','gemma-4-26b-a4b','muse-glimmer-30b'",
		"competition_v2_snow_review_findings_valid(review.review_json->'request')",
		"checkpoint IS DISTINCT FROM actual_checkpoint",
		"round and activated source closing policy disagree",
		"NEW.opens_at IS DISTINCT FROM (intent->>'opens_at')::timestamp",
		"NEW.created_at<(checkpoint->>'deadline')::timestamp",
	} {
		if !strings.Contains(sql, required) {
			t.Errorf("Snow SQL omitted %q", required)
		}
	}
	if sql != competitionSnowWinnerReviewMigration() || historical != competitionWinnerReviewProviderMigration() || strings.Contains(historical, "snow_union") {
		t.Fatal("Snow migration was nondeterministic or changed a published migration")
	}
	for _, forbidden := range []string{"CREATE TRIGGER", "FUNCTION competition_v2_source_authorized(", "FUNCTION competition_v2_source_graph_valid(", "UPDATE competition_", "DELETE FROM competition_"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("Snow migration rewrote unrelated authority: %s", forbidden)
		}
	}
}
