// The correction migration replaces identity checks, not grading predicates.
package server

import (
	"strings"
	"testing"
)

// Preserve all existing consumer checks except the exact identity predicates.
func TestEpochThreeRuntimeCorrectionSqlPreservesReadinessRequirements(t *testing.T) {
	sql := competitionEpochThreeRuntimeCorrectionSql()
	for _, required := range []string{
		"competition_epoch_three_runtime_receipt_valid(intent,NEW.role,NEW.receipt_json)",
		"competition_epoch_three_runtime_receipt_valid(intent,r.role,r.receipt_json)",
		"role_name='worker' AND c IS NOT NULL",
		"receipt->>'runtime_image_digest'=c->>'worker_image_digest'",
		"r.receipt_json=convert_from(intake_grant.api_readiness_canonical,'UTF8')::jsonb",
		"competition_v2_intake_require_handoff(intent)",
		"jsonb_array_length(control->'replicates')=9",
		"competition_executor_qualification_run WHERE round_id=NEW.round_id",
		"encode(sha256(correction_canonical),'hex')=correction_sha256",
		"clock_timestamp()<l.lease_expires_at",
	} {
		if !strings.Contains(sql, required) {
			t.Fatalf("missing protected predicate %q", required)
		}
	}
	if strings.Contains(sql, "CREATE OR REPLACE FUNCTION competition_v2_intake_grading_ready") {
		t.Fatal("grading quorum must not change for an identity correction")
	}
}
