// The intake-first migration keeps the published function bodies it wraps.
package server

import (
	"strings"
	"testing"
)

// Published legacy bodies remain exact nested blocks; unrelated source and
// provider functions are never recreated by this candidate migration.
func TestCompetitionIntakeFirstMigrationRetainsExactLegacyBranches(t *testing.T) {
	sql := CompetitionIntakeFirstMigrationSql()
	round, reserved, baseline := CompetitionIntakeFirstLegacyBodiesSql()
	for _, body := range []string{round, reserved, baseline, CompetitionIntakeFirstLegacyCoverageRoundBodySql()} {
		if strings.Count(sql, body+";\nEND ") != 1 {
			t.Fatal("intake-first changed or omitted an exact published legacy branch")
		}
	}
	for _, forbidden := range []string{"CREATE OR REPLACE FUNCTION competition_v2_source_authorized", "CREATE OR REPLACE FUNCTION competition_v2_winner_source_authorized", "CREATE OR REPLACE FUNCTION competition_v2_source_pointer_guard", "UPDATE competition_source_pointer", "maximum_page_coverage_loss", "minimum_page_coverage_ratio", "minimum_byte_coverage_ratio"} {
		if strings.Contains(sql, forbidden) {
			t.Fatalf("intake-first rewrote independent authority or interpreted opaque numerical rules: %s", forbidden)
		}
	}
	for _, required := range []string{"grant_canonical", "round_policy_canonical", "api_readiness_canonical", "request_canonical", "competition_source_handoff_capability", "competition_v2_winner_source_authorized(product,predecessor)", "competition_finalization_touch_scope", "competition_v2_intake_grading_ready", "j.attempt_count=0 AND j.started_at IS NULL", "transaction_timestamp()", "interval '7 days'"} {
		if !strings.Contains(sql, required) {
			t.Fatalf("intake-first omitted mandatory authority %s", required)
		}
	}
	functions := CompetitionIntakeFirstFunctionsSql()
	if len(functions) != 16 {
		t.Fatal("intake-first exact function census changed")
	}
	seen := map[string]bool{}
	for _, function := range functions {
		if function.Body == "" || function.Result == "" || seen[function.Signature] {
			t.Fatal("intake-first exported incomplete or duplicate catalog custody")
		}
		seen[function.Signature] = true
	}
}
