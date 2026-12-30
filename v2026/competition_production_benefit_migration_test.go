// The migration names the published addendum by its version and hash, and keeps
// the original meaning of older predicates and writes.
package server

import (
	"strings"
	"testing"
)

// A text change requires an explicit new version and qualification, not an
// accidental change to what an existing version/hash is understood to mean.
func TestCompetitionProductionBenefitAddendumIdentityIsPinned(t *testing.T) {
	if CompetitionProductionBenefitVersion != "production-benefit/1" || CompetitionProductionBenefitAddendumSha256() != "6e2246f2cdef9f8d4348da95578b8f8a1676ce7afc7b5dc747ca5ce5c774ce32" {
		t.Fatal("published production-benefit addendum bytes changed")
	}
}

// This compatibility expansion is appended, never substituted into a published
// migration, and does not install a mandatory field before old code can send it.
func TestCompetitionProductionBenefitMigrationIsAdditive(t *testing.T) {
	historical := competitionSnowTwoMemberWinnerReviewMigration()
	sql := competitionProductionBenefitReviewMigration()
	if historical != competitionSnowTwoMemberWinnerReviewMigration() || strings.Contains(historical, "NO_PRODUCTION_BENEFIT") {
		t.Fatal("eligibility migration rewrote historical SQL")
	}
	for _, required := range []string{"competition_v2_production_benefit_review_valid(request jsonb)", "'NO_PRODUCTION_BENEFIT'", CompetitionProductionBenefitVersion, CompetitionProductionBenefitAddendumSha256(), "RETURN NOT has_reason AND NOT supported", "competition_v2_snow_review_findings_valid(request jsonb)", "competition_v2_snow_review_findings_valid_v2(request jsonb)", "<>18", "<>12"} {
		if !strings.Contains(sql, required) {
			t.Errorf("eligibility migration omitted %q", required)
		}
	}
	for _, forbidden := range []string{"UPDATE competition_", "DELETE FROM competition_", "FUNCTION competition_v2_source_authorized(", "FUNCTION competition_v2_round_insert_guard("} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("eligibility migration changes unrelated history or authority: %s", forbidden)
		}
	}
}
