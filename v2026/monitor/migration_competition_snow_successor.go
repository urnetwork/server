// Snow replaces only its provider/review/identity bodies. The full retained
// mono-root source guard and older unaffected custody remain mandatory.
package monitor

import (
	"strings"

	"github.com/urnetwork/server/v2026"
)

// Current complete guards, including the unchanged repository authorization.
// The old v844 identity body retires alone; all its other predicates stay live.
var competitionMigration893ArtifactQuery = migrationCatalogValue(func() string {
	sourceGraphValid, _ := server.CompetitionSourceRetirementBodiesSql()
	_, _, _, _, winnerCheckpointGuard := server.CompetitionWinnerReviewBodiesSql()
	provider, roundInsertGuard, winnerSourceAuthorized, winnerReviewGuard, identityGuard, findings := server.CompetitionSnowWinnerReviewBodiesSql()
	providerQuery := snMainnetMigrationFunction("competition_v2_winner_review_provider(text,text,text)", "boolean", "sql", "i", false, provider, "policy_name", "model_name", "reasoning_name")
	providerQuery = strings.Replace(providerQuery, "p.proparallel='u'", "p.proparallel='s'", 1)
	findingsQuery := snMainnetMigrationFunction("competition_v2_snow_review_findings_valid(jsonb)", "boolean", "plpgsql", "i", false, findings, "request")
	findingsQuery = strings.Replace(findingsQuery, "p.proparallel='u'", "p.proparallel='s'", 1)
	return "(" + providerQuery + " AND " + findingsQuery + " AND " +
		competitionV2SourceGuardsArtifactQuery(sourceGraphValid, server.CompetitionRepositoryPatchSourceBodySql(),
			roundInsertGuard, winnerSourceAuthorized, winnerReviewGuard, winnerCheckpointGuard) + " AND " +
		snMainnetMigrationFunction("competition_v2_review_identity_guard()", "trigger", "plpgsql", "v", false, identityGuard) + " AND " +
		snMainnetMigrationTrigger("competition_integrity_review", "competition_v2_review_identity", "competition_v2_review_identity_guard", 7) + ")"
})

// The successor replaces only the published provider-aware bodies. Both
// findings versions and retained authorization remain exact catalog authority.
var competitionMigration897ArtifactQuery = migrationCatalogValue(func() string {
	return competitionSnowTwoMemberCustodyArtifactQuery(server.CompetitionRepositoryPatchSourceBodySql())
})

// The v897 custody with the given source authorization body. 900 re-creates
// only that body, so it republishes the rest of this custody unchanged.
func competitionSnowTwoMemberCustodyArtifactQuery(sourceAuthorized string) string {
	_, _, _, _, _, findingsV1, findingsV2, _ := server.CompetitionSnowTwoMemberWinnerReviewBodiesSql()
	return competitionSnowTwoMemberCustodyWithFindingsArtifactQuery(sourceAuthorized, findingsV1, findingsV2)
}

// A later additive eligibility policy replaces only its two finding bodies;
// the complete original provider, source, identity and trigger custody survives.
func competitionSnowTwoMemberCustodyWithFindingsArtifactQuery(sourceAuthorized, findingsV1, findingsV2 string) string {
	sourceGraphValid, _ := server.CompetitionSourceRetirementBodiesSql()
	_, _, _, _, winnerCheckpointGuard := server.CompetitionWinnerReviewBodiesSql()
	provider, roundInsertGuard, winnerSourceAuthorized, winnerReviewGuard, identityGuard, _, _, findingsPolicy := server.CompetitionSnowTwoMemberWinnerReviewBodiesSql()
	parallelSafe := func(query string) string { return strings.Replace(query, "p.proparallel='u'", "p.proparallel='s'", 1) }
	return "(" + parallelSafe(snMainnetMigrationFunction("competition_v2_winner_review_provider(text,text,text)", "boolean", "sql", "i", false, provider, "policy_name", "model_name", "reasoning_name")) + " AND " +
		parallelSafe(snMainnetMigrationFunction("competition_v2_snow_review_findings_valid(jsonb)", "boolean", "plpgsql", "i", false, findingsV1, "request")) + " AND " +
		parallelSafe(snMainnetMigrationFunction("competition_v2_snow_review_findings_valid_v2(jsonb)", "boolean", "plpgsql", "i", false, findingsV2, "request")) + " AND " +
		parallelSafe(snMainnetMigrationFunction("competition_v2_snow_review_findings_valid_for_policy(jsonb,text)", "boolean", "sql", "i", false, findingsPolicy, "request", "policy_name")) + " AND " +
		competitionV2SourceGuardsArtifactQuery(sourceGraphValid, sourceAuthorized, roundInsertGuard, winnerSourceAuthorized, winnerReviewGuard, winnerCheckpointGuard) + " AND " +
		snMainnetMigrationFunction("competition_v2_review_identity_guard()", "trigger", "plpgsql", "v", false, identityGuard) + " AND " +
		snMainnetMigrationTrigger("competition_integrity_review", "competition_v2_review_identity", "competition_v2_review_identity_guard", 7) + ")"
}
