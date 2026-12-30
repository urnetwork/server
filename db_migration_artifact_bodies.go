// Read-only catalog consumers compare the exact published migration bodies.
package server

import "strings"

func ProviderPaymentBonusGuardBodiesSql() (string, string) {
	bodies := strings.Split(providerPaymentBonusSchemaSql, "$$")
	return bodies[1], bodies[3]
}
func ProviderPayoutBoundaryGuardBodySql() string {
	return strings.Split(providerPayoutBoundarySchemaSql, "$$")[1]
}
func TransferDebitGuardBodySql() string {
	return strings.Split(transferDebitJournalSchemaSql, "$guard$")[1]
}

// The monitor compares exact immutable evidence custody without rewriting it.
func ContractCloseEvidenceGuardBodySql() string {
	return strings.Split(contractCloseReportEvidenceSchemaSql, "$close_report_guard$")[1]
}

// Version 857 admits only age-bounded retention deletes of close evidence.
func ContractCloseEvidenceRetentionGuardBodySql() string {
	return strings.Split(contractCloseReportEvidenceRetentionGuardSql, "$close_report_guard$")[1]
}

// The close evidence guard that also admits moves between partitions.
func ContractCloseEvidenceMoveGuardBodySql() string {
	return strings.Split(contractCloseReportEvidenceMoveGuardSql, "$close_report_guard$")[1]
}

// The version of the migration that publishes the move guard, found by its
// SQL: versions are positional, so it follows the migration to wherever the
// migration list places it. Zero when the list lacks it.
func ContractCloseEvidenceMoveGuardMigrationVersion() int {
	return sqlMigrationVersion(contractCloseReportEvidenceMoveGuardSql)
}

// The close evidence guard whose retention floor was the shortest contract
// horizon when it was published, 35 days.
func ContractCloseEvidenceHorizonGuardBodySql() string {
	return strings.Split(contractCloseReportEvidenceHorizonGuardSql, "$close_report_guard$")[1]
}

// The version of the migration that publishes the horizon guard, found by its
// SQL as the move guard's is. Zero when the list lacks it.
func ContractCloseEvidenceHorizonGuardMigrationVersion() int {
	return sqlMigrationVersion(contractCloseReportEvidenceHorizonGuardSql)
}

// The close evidence guard whose retention floor is the evidence's own
// window, 7 days (CloseEvidenceRetentionFloor).
func ContractCloseEvidenceWindowGuardBodySql() string {
	return strings.Split(contractCloseReportEvidenceWindowGuardSql, "$close_report_guard$")[1]
}

// The version of the migration that publishes the window guard, found by its
// SQL as the horizon guard's is. Zero when the list lacks it.
func ContractCloseEvidenceWindowGuardMigrationVersion() int {
	return sqlMigrationVersion(contractCloseReportEvidenceWindowGuardSql)
}

// The version (slice index plus one) of the plain SQL migration whose SQL is
// exactly sql, or zero.
func sqlMigrationVersion(sql string) int {
	for i, migration := range migrations {
		if sqlMigration, ok := migration.(*SqlMigration); ok && sqlMigration.sql == sql {
			return i + 1
		}
	}
	return 0
}

// Version 855 replaces the 850 source authorization and 851 round insert
// bodies and adds the elected-winner functions.
func CompetitionWinnerReviewBodiesSql() (sourceAuthorized, roundInsertGuard, winnerSourceAuthorized, winnerReviewGuard, winnerCheckpointGuard string) {
	migration := competitionWinnerReviewMigration()
	return strings.Split(migration, "$source$")[1],
		strings.Split(migration, "$guard$")[1],
		strings.Split(migration, "$winner_source$")[1],
		strings.Split(migration, "$winner_review$")[1],
		strings.Split(migration, "$winner_checkpoint$")[1]
}

// Version 858 retires operator-proxy from production's source requirement:
// it replaces the source graph and source authorization bodies.
func CompetitionSourceRetirementBodiesSql() (sourceGraphValid, sourceAuthorized string) {
	migration := competitionSourceRetirementMigration()
	return strings.Split(migration, "$graph$")[1], strings.Split(migration, "$source$")[1]
}

// MG0's permissive competition step (competitionSidecarSourceMigration) widens
// the source graph and source authorization bodies to admit sidecar and
// operator-core beside the ten. It reads published source only, whether or not
// this binary links MG0.
func CompetitionSidecarSourceBodiesSql() (sourceGraphValid, sourceAuthorized string) {
	migration := competitionSidecarSourceMigration()
	return strings.Split(migration, "$graph$")[1], strings.Split(migration, "$source$")[1]
}

// Version 859 binds a scheduled round's opening to its intent: it replaces the
// round guard body and republishes the winner guards unchanged.
func CompetitionScheduledOpeningRoundGuardBodySql() string {
	return strings.Split(competitionScheduledOpeningMigration(), "$guard$")[1]
}

// Version 856 publishes the contract id floor.
func ContractIdFloorBodySql() string {
	return strings.Split(contractIdFloorSql, "$$")[1]
}

// The session journal's partition preparation (PARTITION-MAINTENANCE-PLAN.md
// C4): the retire lookup's floor, the append that uses it, the receipt
// reference and the drop guard.
func ProviderWorkSessionPartitionBodiesSql() (admitFloor, sessionAppend, receiptReference, dropGuard string) {
	return strings.Split(providerWorkSessionAdmitFloorSql, "$admit_floor$")[1],
		strings.Split(providerWorkSessionPartitionAppendSql, "$session_append$")[1],
		strings.Split(providerWorkSessionReceiptReferenceSql, "$receipt_reference$")[1],
		strings.Split(providerWorkSessionEventDropGuardSql, "$event_drop_guard$")[1]
}

// The journal's drop guard at its own 35-day floor, the contract horizon's
// floor when the guard was written; the reaper's floor is lower since
// 2026-11-23, and the journal keeps 35 days.
func ProviderWorkSessionEventHorizonDropGuardBodySql() string {
	return strings.Split(providerWorkSessionEventHorizonDropGuardSql, "$event_drop_guard$")[1]
}

// The version of the migration that publishes the horizon drop guard, found by
// its SQL. Zero when the list lacks it.
func ProviderWorkSessionEventHorizonDropGuardMigrationVersion() int {
	return sqlMigrationVersion(providerWorkSessionEventHorizonDropGuardSql)
}

// The journal's drop guard that also admits the legacy partition an hour after
// the cutover week (owner, 2026-11-15).
func ProviderWorkSessionEventLegacyDropGuardBodySql() string {
	return strings.Split(providerWorkSessionEventLegacyDropGuardSql, "$event_drop_guard$")[1]
}

// The version of the migration that publishes the legacy drop guard, found by
// its SQL. Zero when the list lacks it.
func ProviderWorkSessionEventLegacyDropGuardMigrationVersion() int {
	return sqlMigrationVersion(providerWorkSessionEventLegacyDropGuardSql)
}

// The journal's append for provider clients only (owner, 2026-11-16).
func ProviderWorkSessionProviderAppendBodySql() string {
	return strings.Split(providerWorkSessionProviderAppendSql, "$session_append$")[1]
}

// The version of the migration that publishes the append for provider clients
// only, found by its SQL. Zero when the list lacks it.
func ProviderWorkSessionProviderAppendMigrationVersion() int {
	return sqlMigrationVersion(providerWorkSessionProviderAppendSql)
}

// The v776 head guard, which refuses every delete.
func ProviderWorkSessionHeadGuardBodySql() string {
	return strings.Split(providerWorkSessionSchemaSql, "$head_guard$")[1]
}

// The head guard that admits the head retention's deletes (owner, 2026-11-16).
func ProviderWorkSessionHeadRetentionGuardBodySql() string {
	return strings.Split(providerWorkSessionHeadRetentionGuardSql, "$head_guard$")[1]
}

// The version of the migration that publishes the head retention guard, found
// by its SQL. Zero when the list lacks it.
func ProviderWorkSessionHeadRetentionGuardMigrationVersion() int {
	return sqlMigrationVersion(providerWorkSessionHeadRetentionGuardSql)
}

// The v776 journal trigger's body, which appends for every connection.
func ProviderWorkSessionMutationBodySql() string {
	return strings.Split(providerWorkSessionSchemaSql, "$session_mutation$")[1]
}

// The journal trigger's body that appends only for a transaction that opts in.
func ProviderWorkSessionMutationOptInBodySql() string {
	return strings.Split(providerWorkSessionMutationOptInSql, "$session_mutation$")[1]
}

// The version of the migration that publishes the opt-in trigger body, found by
// its SQL. Zero when the list lacks it.
func ProviderWorkSessionMutationOptInMigrationVersion() int {
	return sqlMigrationVersion(providerWorkSessionMutationOptInSql)
}

// Read-only consumers pin the provider successor's exact bodies without
// changing any historical migration or reproducing its replacement logic.
func CompetitionWinnerReviewProviderBodiesSql() (provider, roundInsertGuard, winnerSourceAuthorized, winnerReviewGuard string) {
	migration := competitionWinnerReviewProviderMigration()
	return strings.Split(migration, "$provider$")[1],
		strings.Split(migration, "$guard$")[1],
		strings.Split(migration, "$winner_source$")[1],
		strings.Split(migration, "$winner_review$")[1]
}

// The reviewed repository successor changes only the source authorization.
func CompetitionRepositoryPatchSourceBodySql() string {
	return strings.Split(competitionRepositoryPatchMigration(), "$source$")[1]
}

// Read-only catalog consumers use the actual published Snow replacement
// bodies; the retained mono-root source body remains owned by its migration.
func CompetitionSnowWinnerReviewBodiesSql() (provider, roundInsertGuard, winnerSourceAuthorized, winnerReviewGuard, identityGuard, findings string) {
	migration := competitionSnowWinnerReviewMigration()
	guards := strings.Split(migration, "$guard$")
	return strings.Split(migration, "$provider$")[1], guards[1],
		strings.Split(migration, "$winner_source$")[1],
		strings.Split(migration, "$winner_review$")[1], guards[3],
		strings.Split(migration, "$snow_findings$")[1]
}

// Extracts the actual successor DDL, including both preserved findings versions.
// This reads published source only; it does not apply a migration.
func CompetitionSnowTwoMemberWinnerReviewBodiesSql() (provider, roundInsertGuard, winnerSourceAuthorized, winnerReviewGuard, identityGuard, findingsV1, findingsV2, findingsPolicy string) {
	migration := competitionSnowTwoMemberWinnerReviewMigration()
	guards := strings.Split(migration, "$guard$")
	findings := strings.Split(migration, "$snow_findings$")
	return strings.Split(migration, "$provider$")[1], guards[1],
		strings.Split(migration, "$winner_source$")[1], strings.Split(migration, "$winner_review$")[1], guards[3],
		findings[3], findings[1], strings.Split(migration, "$snow_policy_findings$")[1]
}

// Version 900, the trusted instrument overlay: its two instrument functions
// and the source authorization it re-creates in place, which projects an
// authenticated instrument back to its selected product and checks the
// evaluated path base. This reads published source only; it does not apply a
// migration.
func CompetitionTrustedInstrumentBodiesSql() (lockDigest, productIntent, sourceAuthorized string) {
	migration := competitionTrustedInstrumentMigration()
	return strings.Split(migration, "$instrument_lock$")[1],
		strings.Split(migration, "$instrument$")[1],
		strings.Split(migration, "$source$")[1]
}

// The audited job recovery (db_competition_reevaluation.go): its audit's insert
// and commit guards, the job guard it re-creates in place and the worker slot's
// guard. This reads published source only; it does not apply a migration.
func CompetitionJobReevaluationBodiesSql() (insertGuard, commitGuard, jobImmutableGuard, slotGuard string) {
	guards := strings.Split(competitionJobReevaluationMigration.sql, "$guard$")
	return guards[1], guards[3], guards[5], guards[7]
}
