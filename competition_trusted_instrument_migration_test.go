// The trusted-instrument migration keeps the source authorization it extends.
package server

import (
	"strings"
	"testing"
)

// The registered successor retains the full latest product authorization and
// its function oid, rather than renaming a function still bound to old triggers.
func TestCompetitionTrustedInstrumentMigrationRetainsLegacyAuthority(t *testing.T) {
	sql := competitionTrustedInstrumentMigration()
	previous := competitionRepositoryPatchMigration()
	anchor := "BEGIN\n PERFORM competition_v2_source_mode(intent);"
	modified := strings.Replace(previous, anchor,
		"BEGIN\n intent:=competition_v2_instrument_product_intent(intent,env,competition,season);\n PERFORM competition_v2_source_mode(intent);", 1)
	modified = strings.Replace(modified, "  IF evaluated_round.staging IS DISTINCT FROM",
		competitionTrustedInstrumentPathBaseSql+"  IF evaluated_round.staging IS DISTINCT FROM", 1)
	if sql != competitionTrustedInstrumentSql+modified || sql != competitionTrustedInstrumentMigration() {
		t.Fatal("instrument migration changed unrelated authorization or is nondeterministic")
	}
	for _, required := range []string{
		"approval IS DISTINCT FROM configured", "urnetwork.competition_v2_instrument_approval_json",
		"competition_v2_winner_source_authorized(intent,predecessor_id)",
		"intent->>'threshold_evidence_sha256' IS DISTINCT FROM review.review_json->'request'->>'score_sha256'",
		"intent->>'candidate_path_base' IS DISTINCT FROM COALESCE(evaluated_round.policy_json->'patch_policy'->>'path_base','')",
		"receipt->>'review_id' IS DISTINCT FROM '00000000-0000-0000-0000-000000000000'",
	} {
		if !strings.Contains(sql, required) {
			t.Errorf("instrument migration omitted %q", required)
		}
	}
	for _, forbidden := range []string{"ALTER FUNCTION", "CREATE TRIGGER", "UPDATE competition_", "DELETE FROM competition_"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("instrument migration changed unrelated historical authority: %s", forbidden)
		}
	}
	registered := 0
	for _, migration := range migrations {
		if migration, ok := migration.(*SqlMigration); ok && migration.sql == sql {
			registered++
		}
	}
	if registered != 1 {
		t.Fatal("trusted instrument migration must be registered exactly once")
	}
}
