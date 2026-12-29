package server

import (
	"strings"
	"testing"
)

func TestCompetitionSilleStorageRecoveryPreservesAuditGuards(t *testing.T) {
	old := CompetitionOperatorRequestedPatchRetryBodiesSql().Audit
	next := CompetitionSilleStorageRecoveryAuditBodySql()
	const oldGate = "  OR COALESCE(authority->>'reason','') NOT IN ('retention_budget_exhausted','closed_legacy_prelaunch')"
	before, after, ok := strings.Cut(old, oldGate)
	if !ok || !strings.HasPrefix(next, before) || !strings.HasSuffix(next, after) {
		t.Fatal("storage recovery modified checks outside the narrow reason gate")
	}
	addition := strings.TrimSuffix(strings.TrimPrefix(next, before), after)
	for _, guard := range []string{
		"authority->>'reason' IS DISTINCT FROM 'sille_storage_interruption_20261117'",
		"NEW.job_id::text IS DISTINCT FROM '01a1e738-6c64-357a-8d4f-143e4b3364d3'",
		"NEW.round_id::text IS DISTINCT FROM '01a1c110-585b-ce38-4f29-ca4860a1c058'",
		"jsonb_typeof(NEW.authorization_json->'post_close_approval') IS DISTINCT FROM 'object'",
		"NEW.original_terminal_json->>'attempt_count' IS DISTINCT FROM '1'",
		"authority->>'original_host_id' IS DISTINCT FROM 'sille'",
		"authority->>'closure_evidence_sha256' IS DISTINCT FROM '3fc5cbab1e3e2ad6c7c85929f94d67ba599be415c5521ceb9e54bb8c59ef15e0'",
		"native->>'state' IS DISTINCT FROM 'expired'",
		"native->>'exit_code' IS DISTINCT FROM '1'",
		"native->>'error_code' IS DISTINCT FROM 'original_deadline_elapsed'",
	} {
		if !strings.Contains(addition, guard) {
			t.Errorf("storage recovery lost guard %q", guard)
		}
	}
}
