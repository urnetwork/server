package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	// "github.com/urnetwork/connect/v2026"
)

func sqlMigrationIndex(t testing.TB, marker string) int {
	t.Helper()
	for i, migration := range migrations {
		if sqlMigration, ok := migration.(*SqlMigration); ok &&
			strings.Contains(sqlMigration.sql, marker) {
			return i
		}
	}
	t.Fatalf("SQL migration containing %q not found", marker)
	return -1
}

func locationNameBackfillMigrationIndex(t testing.TB) int {
	return sqlMigrationIndex(t, "iso_country_name_backfill")
}

func canceledCircleRetryRestoreMigrationIndex(t testing.TB) int {
	return sqlMigrationIndex(t, "restore_canceled_circle_retries")
}

// The raw-only review function is published history. Compatibility must append
// after it, so databases that already applied 677 still install the correction.
func TestCompetitionRankingCompatibilityMigrationAppendsAfterSharedBaseline(t *testing.T) {
	baselineIndex := sqlMigrationIndex(t, "CREATE TABLE competition_round_baseline")
	compatibilityIndex := sqlMigrationIndex(t, "competition round baseline cannot replace legacy ranking policy")
	if baselineIndex != 675 || compatibilityIndex != 677 {
		t.Fatalf("baseline/compatibility migration indices = %d/%d, want 675/677", baselineIndex, compatibilityIndex)
	}
	rawMigration, ok := migrations[676].(*SqlMigration)
	if !ok || !strings.Contains(rawMigration.sql, "ORDER BY (score_json->>'raw_score')::numeric ASC") ||
		strings.Contains(rawMigration.sql, "normalized_score") {
		t.Fatal("published migration 677 was changed instead of superseded")
	}
	compatibility, ok := migrations[compatibilityIndex].(*SqlMigration)
	if !ok {
		t.Fatalf("ranking compatibility migration is %T, want *SqlMigration", migrations[compatibilityIndex])
	}
	normalized := strings.Join(strings.Fields(compatibility.sql), " ")
	for _, marker := range []string{
		"CREATE OR REPLACE FUNCTION competition_candidate_review_insert_guard()",
		"ORDER BY CASE WHEN NOT EXISTS ( SELECT 1 FROM competition_round_baseline WHERE round_id = NEW.round_id ) THEN (score_json->>'normalized_score')::numeric END DESC, (score_json->>'raw_score')::numeric ASC, submitted_at, job_id",
		"CREATE OR REPLACE FUNCTION competition_round_baseline_insert_guard()",
		"canceled OR finalized_at IS NOT NULL",
		"IF NOT EXISTS ( SELECT 1 FROM competition_round_baseline WHERE round_id = NEW.round_id ) AND EXISTS ( SELECT 1 FROM competition_job WHERE round_id = NEW.round_id AND state = 'succeeded' )",
		"state = 'running' AND attempt_count >= NEW.source_attempt",
	} {
		if !strings.Contains(normalized, marker) {
			t.Errorf("ranking compatibility migration lost %q", marker)
		}
	}
}

// Automatic staging winner selection supersedes the forced-null rule without
// moving applied migrations or changing production's ordered review policy.
func TestCompetitionStagingWinnerMigrationAppendsWithoutChangingReviewPolicy(t *testing.T) {
	index := sqlMigrationIndex(t, "expected_staging_winner uuid")
	if index != 683 {
		t.Fatalf("automatic staging winner migration index = %d, want 683", index)
	}
	migration := migrations[index].(*SqlMigration)
	normalized := strings.Join(strings.Fields(migration.sql), " ")
	for _, marker := range []string{
		"CREATE OR REPLACE FUNCTION competition_round_honesty_review_guard()",
		"NEW.finalized_at IS NOT NULL AND OLD.finalized_at IS NULL",
		"state IN ('queued', 'running')",
		"IF NEW.staging = true THEN SELECT job_id INTO expected_staging_winner",
		"round_id = NEW.round_id AND state = 'succeeded'",
		`score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb`,
		`score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb`,
		"score_json->'gates' <> '{}'::jsonb",
		"WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)",
		"ORDER BY CASE WHEN NOT EXISTS ( SELECT 1 FROM competition_round_baseline WHERE round_id = NEW.round_id ) THEN (score_json->>'normalized_score')::numeric END DESC, (score_json->>'raw_score')::numeric ASC, submitted_at, job_id LIMIT 1",
		"NEW.winner_job_id IS DISTINCT FROM expected_staging_winner",
	} {
		if !strings.Contains(normalized, marker) {
			t.Errorf("staging winner migration lost %q", marker)
		}
	}
	for _, forbidden := range []string{"DROP TRIGGER", "DROP FUNCTION", "UPDATE competition_round", "CREATE OR REPLACE FUNCTION competition_candidate_review_insert_guard"} {
		if strings.Contains(migration.sql, forbidden) {
			t.Errorf("staging winner migration unexpectedly contains %q", forbidden)
		}
	}
	old := migrations[651].(*SqlMigration)
	if !strings.Contains(old.sql, "competition staging round cannot select a winner") {
		t.Fatal("applied migration 652's forced-null rule was edited instead of superseded")
	}
	productionGate := func(sql string) string {
		_, body, found := strings.Cut(sql, "IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (")
		if !found {
			t.Fatal("production honesty gate is missing")
		}
		body, _, _ = strings.Cut(body, "$competition_round_honesty_review_gate$;")
		return strings.Join(strings.Fields(body), " ")
	}
	if productionGate(old.sql) != productionGate(migration.sql) {
		t.Fatal("automatic staging winner migration changed production's approval/unresolved-candidate gate")
	}
}

// Staging's best-safe-winner policy must supersede, not rewrite, the applied
// significant-winner migration and must leave production review unchanged.
func TestCompetitionStagingBestWinnerMigrationPreservesProductionGate(t *testing.T) {
	oldIndex := sqlMigrationIndex(t, "expected_staging_winner uuid")
	newIndex := sqlMigrationIndex(t, "staging_best_safe_winner_v691")
	if oldIndex != 683 || newIndex != 690 {
		t.Fatalf("staging winner migration indices = %d/%d, want 683/690", oldIndex, newIndex)
	}
	oldMigration := migrations[oldIndex].(*SqlMigration)
	newMigration := migrations[newIndex].(*SqlMigration)
	oldSql := strings.Join(strings.Fields(oldMigration.sql), " ")
	newSql := strings.Join(strings.Fields(newMigration.sql), " ")
	if !strings.Contains(oldSql, `score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb`) ||
		!strings.Contains(oldSql, `score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb`) {
		t.Fatal("applied staging winner migration was changed")
	}
	stagingSection, productionSection, found := strings.Cut(newSql, "IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (")
	if !found || !strings.Contains(stagingSection, `score_json @> '{"placeable":true}'::jsonb`) ||
		strings.Contains(stagingSection, "statistically_significant") ||
		strings.Contains(stagingSection, "takeover_eligible") {
		t.Fatal("staging best-winner migration retains a statistical or takeover gate")
	}
	_, oldProduction, found := strings.Cut(oldSql, "IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (")
	if !found || productionSection != oldProduction {
		t.Fatal("staging best-winner migration changed production review")
	}
}

func TestCompetitionStagingApprovalMigrationIsAppendOnlyAndWinnerBound(t *testing.T) {
	index := sqlMigrationIndex(t, "CREATE TABLE competition_staging_winner_approval")
	if index != 720 {
		t.Fatalf("staging approval migration index = %d, want published index 720", index)
	}
	sql := migrations[index].(*SqlMigration).sql
	for _, marker := range []string{
		"PRIMARY KEY REFERENCES competition_round(round_id)",
		"competition_staging_winner_approval_append_only",
		"competition_append_only_guard()",
		"round.staging = true",
		"round.finalized_at IS NOT NULL",
		"round.winner_job_id = NEW.job_id",
		"job.state = 'succeeded'",
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("staging approval migration lost %q", marker)
		}
	}
	if strings.Contains(sql, "competition_candidate_review_insert_guard") ||
		strings.Contains(sql, "UPDATE competition_round") {
		t.Fatal("staging approval migration changed production review or finalized round")
	}
}

// The best-safe winner query and honesty guard are insufficient if the
// independent immutable-round trigger still requires takeover eligibility.
// Migration 720 must relax only staging while preserving all production and
// immutable-field checks from the published admission-close migration.
func TestCompetitionStagingWinnerLifecycleGuardMigration(t *testing.T) {
	oldIndex := sqlMigrationIndex(t, "ADD COLUMN admission_closed_at")
	newIndex := sqlMigrationIndex(t, "staging_best_safe_winner_immutable_guard_v720")
	if oldIndex != 652 || newIndex != 719 {
		t.Fatalf("lifecycle guard migration indices = %d/%d, want 652/719", oldIndex, newIndex)
	}
	oldSql := migrations[oldIndex].(*SqlMigration).sql
	newSql := migrations[newIndex].(*SqlMigration).sql
	const marker = "CREATE OR REPLACE FUNCTION competition_round_immutable_guard()"
	_, oldFunction, oldFound := strings.Cut(oldSql, marker)
	_, newFunction, newFound := strings.Cut(newSql, marker)
	if !oldFound || !newFound {
		t.Fatal("staging lifecycle migration does not replace the published guard")
	}
	const oldPredicate = "(job.score_json->>'takeover_eligible')::boolean"
	const newPredicate = "(NEW.staging OR (job.score_json->>'takeover_eligible')::boolean)"
	if !strings.Contains(oldFunction, oldPredicate) || !strings.Contains(newFunction, newPredicate) {
		t.Fatal("staging lifecycle migration did not relax takeover eligibility")
	}
	normalizedOld := strings.Join(strings.Fields(oldFunction), " ")
	normalizedNew := strings.Join(strings.Fields(strings.Replace(newFunction, newPredicate, oldPredicate, 1)), " ")
	if normalizedOld != normalizedNew {
		t.Fatal("staging lifecycle migration changed another immutable-field or production rule")
	}
}

func accountPaymentContractRetentionMigrationIndex(t testing.TB) int {
	return sqlMigrationIndex(t, "account_payment_contract_retention_queue")
}

func migrationIndex(t testing.TB, marker string) int {
	t.Helper()
	for i, migration := range migrations {
		var sql string
		switch typed := migration.(type) {
		case *SqlMigration:
			sql = typed.sql
		case *OnlineSqlMigration:
			sql = typed.sql
		}
		if strings.Contains(sql, marker) {
			return i
		}
	}
	t.Fatalf("migration containing %q not found", marker)
	return -1
}

// The three structural families are deliberately contiguous and ordered. Do
// not put a full-table ANALYZE in front of them: at statistics target 10,000,
// production requested a three-million-block random sample and made less than
// two percent progress in twenty minutes under the incident load. Once the
// structural boundary exists, cap future samples without weakening the
// one-million-change autoanalyze cadence.
func TestTransferContractOpenPlanRepairMigrationOrder(t *testing.T) {
	indexMarkers := []string{
		"transfer_contract_unresolved_source_pair_create_time",
		"transfer_contract_unresolved_destination_pair_create_time",
		"transfer_contract_unresolved_payer_transfer_byte_count",
	}
	for index, marker := range indexMarkers {
		migrationPosition := migrationIndex(t, marker)
		if index > 0 && migrationPosition != migrationIndex(t, indexMarkers[index-1])+1 {
			t.Errorf("%s migration index = %d; structural repair migrations must be contiguous and ordered", marker, migrationPosition)
		}
		if _, ok := migrations[migrationPosition].(*OnlineSqlMigration); !ok {
			t.Errorf("%s migration is %T, want *OnlineSqlMigration", marker, migrations[migrationPosition])
		}
	}
	for _, migration := range migrations {
		if codeMigration, ok := migration.(*CodeMigration); ok && codeMigration.id == "20260908_analyze_transfer_contract_open_stats" {
			t.Fatal("unbounded transfer_contract ANALYZE must not precede the structural repair")
		}
	}
	statsPosition := migrationIndex(t, "ALTER COLUMN open SET STATISTICS 300")
	lastIndexPosition := migrationIndex(t, indexMarkers[len(indexMarkers)-1])
	if statsPosition != lastIndexPosition+1 {
		t.Fatalf("bounded statistics migration index = %d, want %d immediately after structural indexes", statsPosition, lastIndexPosition+1)
	}
	statsMigration, ok := migrations[statsPosition].(*SqlMigration)
	if !ok {
		t.Fatalf("bounded statistics migration is %T, want *SqlMigration", migrations[statsPosition])
	}
	for _, marker := range []string{
		"autovacuum_analyze_scale_factor = 0",
		"autovacuum_analyze_threshold = 1000000",
	} {
		if !strings.Contains(statsMigration.sql, marker) {
			t.Errorf("bounded statistics migration lacks %q", marker)
		}
	}
}

// Migration versions are an append-only production protocol. Versions
// 588-590 were applied before the escrow/retention fixes were merged; moving
// those new migrations ahead of the published competition sequence made a DB
// recorded at 590 skip the new schema and try to create competition tables a
// second time. Freeze every already-published index and require new work to
// follow it. Future migrations may append after this map without changing it.
func TestPublishedMigrationVersionsRemainStable(t *testing.T) {
	published := []struct {
		marker string
		index  int
	}{
		{"CREATE TABLE competition_round", 587},
		{"competition_append_only_guard", 588},
		{"competition_workload_backfill_guard", 589},
		{"competition_epoch_lifecycle_guard", 590},
		{"competition_image_identity_backfill_guard", 591},
		{"competition_candidate_review_gate", 592},
		{"transfer_escrow_balance_contract", 593},
		{"account_payment_contract_retention_queue", 594},
		{"account_payment_contract_retention_pending", 595},
		{"transfer_escrow_sweep_payment_contract", 596},
	}
	for _, migration := range published {
		if index := migrationIndex(t, migration.marker); index != migration.index {
			t.Errorf("migration %q index = %d (version %d), want index %d (version %d)",
				migration.marker, index, index+1, migration.index, migration.index+1)
		}
	}
}

// The automation sequence, including staging at version 847, reached main
// while the feedback index was still unlanded. Keeping its branch-local
// position would make a database that already applied automation skip it and
// replay different SQL under published migration versions.
func TestFeedbackIndexFollowsPublishedAutomationMigrations(t *testing.T) {
	published := []string{
		competitionAutomationMigration,
		competitionAutomationIncidentMigration,
		competitionAutomationGuardMigration,
		competitionAutomationFallbackMigration,
		competitionAutomationTargetMigration,
		competitionAutomationStagingMigration,
	}
	for offset, sql := range published {
		version := 842 + offset
		index := version - 1
		if len(migrations) <= index {
			t.Fatalf("published automation migration version %d is missing", version)
		}
		migration, ok := migrations[index].(*SqlMigration)
		if !ok || migration.sql != sql {
			t.Errorf("migration version %d no longer names its published automation SQL", version)
		}
	}
	if version := migrationIndex(t, "CREATE INDEX CONCURRENTLY account_feedback_network_id_feedback_time") + 1; version != 848 {
		t.Errorf("feedback index migration version = %d, want 848 after published automation history", version)
	}
}

// The release-1.0 testnet durably published this exact numeric prefix. New
// migrations append after it; moving a suffix to make room changes the SQL
// named by every shifted migration_audit version.
func TestPublishedMigrationPrefixIsImmutable(t *testing.T) {
	markers := []string{
		"CREATE TABLE competition_round",
		"competition_append_only_guard",
		"competition_workload_backfill_guard",
		"competition_epoch_lifecycle_guard",
		"competition_image_identity_backfill_guard",
		"competition_candidate_review_gate",
	}
	firstCompetitionIndex := publishedMigrationPrefixCount - len(markers)
	if len(migrations) <= publishedMigrationPrefixCount {
		t.Fatalf("migration count = %d, want appended history after published prefix %d", len(migrations), publishedMigrationPrefixCount)
	}
	for i, marker := range markers {
		if index := sqlMigrationIndex(t, marker); index != firstCompetitionIndex+i {
			t.Fatalf("published competition migration %q index = %d, want immutable index %d", marker, index, firstCompetitionIndex+i)
		}
	}
	identity, err := migrationPrefixIdentity(publishedMigrationPrefixCount)
	if err != nil {
		t.Fatal(err)
	}
	const expectedIdentity = "6b18ebd7cadd8413ef4c90385486c7516c272ed93105dfcfd7300228712a6aba"
	if identity != expectedIdentity {
		t.Fatalf("published migration prefix identity = %s, want %s", identity, expectedIdentity)
	}
}

func TestOnboardingEmailTrackerMigrationIsPrivacySafe(t *testing.T) {
	index := migrationIndex(t, "CREATE TABLE onboarding_email_tracker_daily")
	migration, ok := migrations[index].(*SqlMigration)
	if !ok {
		t.Fatalf("onboarding email tracker migration is %T, want *SqlMigration", migrations[index])
	}
	for _, required := range []string{
		"CHECK (step IN ('e1', 'e2', 'e3', 'e4', 'e5'))",
		"attribution_ambiguous bigint",
		"PRIMARY KEY",
	} {
		if !strings.Contains(migration.sql, required) {
			t.Errorf("onboarding email tracker migration lacks %q", required)
		}
	}
	for _, forbidden := range []string{"network_id", "message_id", "email_address"} {
		if strings.Contains(migration.sql, forbidden) {
			t.Errorf("onboarding email tracker aggregate persists forbidden identifier %q", forbidden)
		}
	}
	index++
	performanceMigration, ok := migrations[index].(*OnlineSqlMigration)
	if !ok {
		t.Fatalf("onboarding email tracker source index is %T, want *OnlineSqlMigration", migrations[index])
	}
	for _, required := range []string{"CREATE INDEX CONCURRENTLY", "network_onboarding_email (sent_at, network_id, step)"} {
		if !strings.Contains(performanceMigration.sql, required) {
			t.Errorf("onboarding email tracker source index lacks %q", required)
		}
	}
}

func providerEgressHealthDeadlineMigration(t testing.TB) *OnlineSqlMigration {
	t.Helper()
	index := migrationIndex(t, "provider_egress_health_measured_at_client_id")
	// The pinned VERSION is the invariant, and it is strictly stronger than
	// "is the last entry". migration_catalog durably records index -> identity
	// and validateMigrationCatalog fails startup when a recorded index names
	// different SQL, so once this migration has run anywhere it can never
	// move: a later migration must append AFTER it rather than shift it, and
	// this check is what catches a shift. The former "is the last entry" check
	// asserted something else -- that nothing had been appended yet -- which
	// no append could survive and which said nothing about whether this
	// migration had moved.
	if index+1 != 657 {
		t.Fatalf("provider-egress health deadline migration version = %d, want 657", index+1)
	}
	if index < publishedMigrationPrefixCount {
		t.Fatalf(
			"provider-egress health deadline migration index = %d is inside the published prefix %d; it belongs in the append-only tail",
			index,
			publishedMigrationPrefixCount,
		)
	}
	migration, ok := migrations[index].(*OnlineSqlMigration)
	if !ok {
		t.Fatalf("provider-egress health deadline migration is %T, want *OnlineSqlMigration", migrations[index])
	}
	return migration
}

func TestProviderEgressHealthDeadlineMigrationRecoversConcurrentIndexResidue(t *testing.T) {
	migration := providerEgressHealthDeadlineMigration(t)
	steps := migration.productionSqlSteps()
	if len(steps) != 2 {
		t.Fatalf("production SQL steps = %d, want separate recovery and create statements", len(steps))
	}
	normalize := func(sql string) string {
		return strings.Join(strings.Fields(sql), " ")
	}
	if got, want := normalize(steps[0]), "DROP INDEX CONCURRENTLY IF EXISTS provider_egress_health_measured_at_client_id"; got != want {
		t.Fatalf("recovery SQL = %q, want %q", got, want)
	}
	if got, want := normalize(steps[1]), "CREATE INDEX CONCURRENTLY provider_egress_health_measured_at_client_id ON provider_egress_health (measured_at, client_id)"; got != want {
		t.Fatalf("create SQL = %q, want %q", got, want)
	}
	auditSql := normalize(migration.auditSql)
	for _, want := range []string{
		"DROP INDEX IF EXISTS provider_egress_health_measured_at_client_id;",
		"CREATE INDEX provider_egress_health_measured_at_client_id ON provider_egress_health (measured_at, client_id)",
	} {
		if !strings.Contains(auditSql, want) {
			t.Fatalf("audit SQL lacks %q: %s", want, auditSql)
		}
	}
	if strings.Contains(auditSql, "CONCURRENTLY") {
		t.Fatalf("transactional schema audit SQL contains CONCURRENTLY: %s", auditSql)
	}

	// The fake index state pins the two restart boundaries that matter in
	// production. A failed concurrent build may leave an invalid same-name
	// index, while a successful build may crash before migration_audit records
	// success. Replaying the exact production executor must recover both.
	type indexState string
	const (
		indexAbsent  indexState = "absent"
		indexInvalid indexState = "invalid"
		indexValid   indexState = "valid"
	)
	state := indexAbsent
	failCreate := true
	apply := func() error {
		return executeOnlineSqlMigration(context.Background(), migration, func(_ context.Context, sql string) error {
			switch {
			case strings.HasPrefix(normalize(sql), "DROP INDEX CONCURRENTLY IF EXISTS"):
				state = indexAbsent
				return nil
			case strings.HasPrefix(normalize(sql), "CREATE INDEX CONCURRENTLY"):
				if state != indexAbsent {
					return errors.New("same-name index still exists")
				}
				if failCreate {
					failCreate = false
					state = indexInvalid
					return errors.New("synthetic interrupted concurrent build")
				}
				state = indexValid
				return nil
			default:
				return errors.New("unexpected online migration statement")
			}
		})
	}
	if err := apply(); err == nil || state != indexInvalid {
		t.Fatalf("interrupted create: err=%v state=%s, want error and invalid residue", err, state)
	}
	if err := apply(); err != nil || state != indexValid {
		t.Fatalf("invalid-residue replay: err=%v state=%s, want valid", err, state)
	}
	// A valid state with no durable success record is indistinguishable from a
	// post-create crash. Its replay drops and recreates rather than failing on
	// the duplicate name.
	if err := apply(); err != nil || state != indexValid {
		t.Fatalf("post-create/pre-record replay: err=%v state=%s, want valid", err, state)
	}
}

func TestProviderEgressHealthDeadlineMigrationReplaysAgainstPostgres(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		migration := providerEgressHealthDeadlineMigration(t)
		const indexName = "provider_egress_health_measured_at_client_id"
		const expectedDefinition = "CREATE INDEX provider_egress_health_measured_at_client_id ON public.provider_egress_health USING btree (measured_at, client_id)"

		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `
				CREATE TABLE provider_egress_health (
					client_id uuid NOT NULL,
					measured_at timestamp NOT NULL
				);
				CREATE INDEX provider_egress_health_measured_at_client_id
				ON provider_egress_health (client_id);
			`))
		})

		assertExactIndex := func(conn PgConn, label string, expected string) {
			t.Helper()
			var definition string
			var valid bool
			var ready bool
			var nonPartial bool
			err := conn.QueryRow(ctx, `
				SELECT
					regexp_replace(pg_get_indexdef(index_relation.oid), '[[:space:]]+', ' ', 'g'),
					index_record.indisvalid,
					index_record.indisready,
					index_record.indpred IS NULL
				FROM pg_index AS index_record
				JOIN pg_class AS index_relation ON index_relation.oid = index_record.indexrelid
				JOIN pg_class AS table_relation ON table_relation.oid = index_record.indrelid
				JOIN pg_namespace AS namespace ON namespace.oid = table_relation.relnamespace
				WHERE namespace.nspname = 'public'
				  AND table_relation.relname = 'provider_egress_health'
				  AND index_relation.relname = $1
			`, indexName).Scan(&definition, &valid, &ready, &nonPartial)
			if err != nil {
				t.Fatalf("%s index lookup: %v", label, err)
			}
			if definition != expected || !valid || !ready || !nonPartial {
				t.Fatalf("%s index = (%q valid=%t ready=%t non_partial=%t), want exact %q and true flags", label, definition, valid, ready, nonPartial, expected)
			}
		}

		MaintenanceDb(ctx, func(conn PgConn) {
			assertExactIndex(
				conn,
				"synthetic valid wrong-shape residue",
				"CREATE INDEX provider_egress_health_measured_at_client_id ON public.provider_egress_health USING btree (client_id)",
			)
			apply := func(label string) {
				t.Helper()
				err := executeOnlineSqlMigration(ctx, migration, func(ctx context.Context, sql string) error {
					_, err := conn.Exec(ctx, sql)
					return err
				})
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				assertExactIndex(conn, label, expectedDefinition)
			}
			apply("wrong-shape residue recovery")
			// The index now exists exactly but no migration success row was
			// recorded. Replaying models a crash after create and before audit.
			apply("create-before-audit-record replay")
		}, OptReadWrite(), OptNoRetry())

		// Schema audit deliberately uses ordinary DDL in one transaction.
		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, migration.auditSql))
		})
		MaintenanceDb(ctx, func(conn PgConn) {
			assertExactIndex(conn, "transactional audit replay", expectedDefinition)
		}, OptReadOnly(), OptNoRetry())
	})
}

// A pending migration can race ahead of the runtime fix that stopped blank
// location names from being written. In that state a later blank region/city
// can coexist with an older canonical row, and normalizing both full names to
// the same value must not abort the migration.
func TestLocationNameBackfillHandlesCanonicalFullNameCollisions(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		migrationIndex := locationNameBackfillMigrationIndex(t)
		ApplyDbMigrationsUpTo(ctx, migrationIndex)

		countryId := NewId()
		canonicalRegionId := NewId()
		canonicalCityId := NewId()
		legacyRegionId := NewId()
		legacyDuplicateCityId := NewId()
		legacyUniqueCityId := NewId()

		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `
				INSERT INTO location (
					location_id,
					location_type,
					location_name,
					city_location_id,
					region_location_id,
					country_location_id,
					country_code,
					location_full_name
				)
				VALUES
					($1, 'country', '', NULL, NULL, $1, 'sg', 'sg'),
					($2, 'region', 'Singapore', NULL, $2, $1, 'sg', 'Singapore, sg'),
					($3, 'city', 'Bedok', $3, $2, $1, 'sg', 'Bedok, Singapore, sg'),
					($4, 'region', '', NULL, $4, $1, 'sg', ', sg'),
					($5, 'city', 'Bedok', $5, $4, $1, 'sg', 'Bedok, , sg'),
					($6, 'city', 'Jurong', $6, $4, $1, 'sg', 'Jurong, , sg')
			`,
				countryId,
				canonicalRegionId,
				canonicalCityId,
				legacyRegionId,
				legacyDuplicateCityId,
				legacyUniqueCityId,
			))
		})

		ApplyDbMigrationsUpTo(ctx, migrationIndex+1)

		type locationState struct {
			name     string
			fullName string
		}
		states := map[Id]locationState{}
		blankNameCount := 0
		constraintExists := false
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT location_id, location_name, location_full_name
				FROM location
				WHERE location_id IN ($1, $2, $3, $4, $5, $6)
			`,
				countryId,
				canonicalRegionId,
				canonicalCityId,
				legacyRegionId,
				legacyDuplicateCityId,
				legacyUniqueCityId,
			)
			WithPgResult(result, err, func() {
				for result.Next() {
					var locationId Id
					var state locationState
					Raise(result.Scan(&locationId, &state.name, &state.fullName))
					states[locationId] = state
				}
			})

			result, err = conn.Query(ctx, `SELECT COUNT(*) FROM location WHERE location_name = ''`)
			WithPgResult(result, err, func() {
				if result.Next() {
					Raise(result.Scan(&blankNameCount))
				}
			})

			result, err = conn.Query(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM pg_constraint
					WHERE
						conrelid = 'location'::regclass AND
						conname = 'location_name_not_blank'
				)
			`)
			WithPgResult(result, err, func() {
				if result.Next() {
					Raise(result.Scan(&constraintExists))
				}
			})
		}, OptReadOnly())

		assertState := func(locationId Id, wantName string, wantFullName string) {
			t.Helper()
			got, ok := states[locationId]
			if !ok {
				t.Fatalf("location %s was removed", locationId)
			}
			if got.name != wantName || got.fullName != wantFullName {
				t.Fatalf(
					"location %s = (%q, %q), want (%q, %q)",
					locationId,
					got.name,
					got.fullName,
					wantName,
					wantFullName,
				)
			}
		}

		assertState(countryId, "Singapore", "sg")
		assertState(canonicalRegionId, "Singapore", "Singapore, sg")
		assertState(canonicalCityId, "Bedok", "Bedok, Singapore, sg")
		assertState(legacyRegionId, "Singapore", ", sg")
		assertState(legacyDuplicateCityId, "Bedok", "Bedok, , sg")
		assertState(legacyUniqueCityId, "Jurong", "Jurong, Singapore, sg")

		if blankNameCount != 0 {
			t.Fatalf("blank location names after migration = %d, want 0", blankNameCount)
		}
		if !constraintExists {
			t.Fatal("location_name_not_blank constraint was not added")
		}
		if version := DbVersion(ctx); version != migrationIndex+1 {
			t.Fatalf("DB version = %d, want %d", version, migrationIndex+1)
		}
	})
}

// The one-time repair must be conservative: an incorrectly canceled Circle
// retry is resumed only while its sweeps still prove ownership by pointing to
// that payment. A retry whose sweeps were already reassigned is left for manual
// reconciliation; recent and ordinary unsubmitted cancellations stay canceled.
func TestCanceledCircleRetryRestoreMigration(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		migrationIndex := canceledCircleRetryRestoreMigrationIndex(t)
		ApplyDbMigrationsUpTo(ctx, migrationIndex)

		attachedRetryId := NewId()
		reassignedRetryId := NewId()
		recentRetryId := NewId()
		replacementPaymentId := NewId()
		unsubmittedCanceledId := NewId()
		paymentPlanId := NewId()
		networkId := NewId()
		cancelTime := NowUtc()
		createTime := cancelTime.Add(-30*24*time.Hour - time.Hour)
		attachedRecord := "circle-attached"
		reassignedRecord := "circle-reassigned"
		recentRecord := "circle-recent"
		reassignedKey := NewId()

		MaintenanceTx(ctx, func(tx PgTx) {
			for _, payment := range []struct {
				id         Id
				record     *string
				key        *Id
				createTime time.Time
			}{
				{
					id:         attachedRetryId,
					record:     &attachedRecord,
					createTime: createTime,
				},
				{
					id:         reassignedRetryId,
					record:     &reassignedRecord,
					key:        &reassignedKey,
					createTime: createTime,
				},
				{
					id:         recentRetryId,
					record:     &recentRecord,
					createTime: cancelTime.Add(-time.Hour),
				},
				{id: unsubmittedCanceledId, createTime: createTime},
			} {
				RaisePgResult(tx.Exec(ctx, `
					INSERT INTO account_payment (
						payment_id,
						payment_plan_id,
						network_id,
						wallet_id,
						payout_byte_count,
						payout_nano_cents,
						min_sweep_time,
						create_time,
						payment_record,
						circle_idempotency_key,
						canceled,
						cancel_time
					) VALUES ($1, $2, $3, NULL, 100, 100, $4, $5, $6, $7, true, $8)
				`,
					payment.id,
					paymentPlanId,
					networkId,
					payment.createTime,
					payment.createTime,
					payment.record,
					payment.key,
					cancelTime,
				))
			}
			RaisePgResult(tx.Exec(ctx, `
				INSERT INTO account_payment (
					payment_id,
					payment_plan_id,
					network_id,
					wallet_id,
					payout_byte_count,
					payout_nano_cents,
					min_sweep_time
				) VALUES ($1, $2, $3, NULL, 100, 100, $4)
			`, replacementPaymentId, paymentPlanId, networkId, NowUtc()))

			// The reassigned retry's former sweep now points to a replacement
			// payment, exactly as the payout planner would leave it.
			for _, paymentId := range []Id{
				attachedRetryId,
				recentRetryId,
				replacementPaymentId,
				unsubmittedCanceledId,
			} {
				RaisePgResult(tx.Exec(ctx, `
					INSERT INTO transfer_escrow_sweep (
						contract_id,
						balance_id,
						network_id,
						payout_byte_count,
						payout_net_revenue_nano_cents,
						payment_id
					) VALUES ($1, $2, $3, 100, 100, $4)
				`, NewId(), NewId(), networkId, paymentId))
			}
		})

		ApplyDbMigrationsUpTo(ctx, migrationIndex+1)

		type paymentState struct {
			canceled   bool
			cancelTime *time.Time
		}
		states := map[Id]paymentState{}
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT payment_id, canceled, cancel_time
				FROM account_payment
				WHERE payment_id IN ($1, $2, $3, $4)
			`, attachedRetryId, reassignedRetryId, recentRetryId, unsubmittedCanceledId)
			WithPgResult(result, err, func() {
				for result.Next() {
					var paymentId Id
					var state paymentState
					Raise(result.Scan(&paymentId, &state.canceled, &state.cancelTime))
					states[paymentId] = state
				}
			})
		}, OptReadOnly())

		if len(states) != 4 {
			t.Fatalf("loaded %d payment states, want 4", len(states))
		}
		if state := states[attachedRetryId]; state.canceled || state.cancelTime != nil {
			t.Fatalf("attached retry was not restored: %+v", state)
		}
		for _, paymentId := range []Id{reassignedRetryId, recentRetryId, unsubmittedCanceledId} {
			state := states[paymentId]
			if !state.canceled || state.cancelTime == nil {
				t.Errorf("payment %s was unsafely restored: %+v", paymentId, state)
			}
		}
		if version := DbVersion(ctx); version != migrationIndex+1 {
			t.Fatalf("DB version = %d, want %d", version, migrationIndex+1)
		}
	})
}

// Existing payments completed by the synchronous pre-deploy path normally
// already have reap_time. Queue only the recent edge defensively so a deadline
// inherited from the former straggler rule cannot shorten the seven-day
// post-completion window; older history remains a one-time backfill concern.
func TestAccountPaymentContractRetentionMigration(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		migrationIndex := accountPaymentContractRetentionMigrationIndex(t)
		ApplyDbMigrationsUpTo(ctx, migrationIndex)

		recentPaymentId := NewId()
		oldPaymentId := NewId()
		networkId := NewId()
		paymentPlanId := NewId()
		now := NowUtc()
		MaintenanceTx(ctx, func(tx PgTx) {
			for _, payment := range []struct {
				id           Id
				completeTime time.Time
			}{
				{id: recentPaymentId, completeTime: now.Add(-24 * time.Hour)},
				{id: oldPaymentId, completeTime: now.Add(-8 * 24 * time.Hour)},
			} {
				RaisePgResult(tx.Exec(ctx, `
					INSERT INTO account_payment (
						payment_id,
						payment_plan_id,
						network_id,
						payout_byte_count,
						payout_nano_cents,
						min_sweep_time,
						create_time,
						completed,
						complete_time
					)
					VALUES ($1, $2, $3, 1, 1, $4, $4, true, $4)
				`,
					payment.id,
					paymentPlanId,
					networkId,
					payment.completeTime,
				))
			}
		})

		ApplyDbMigrationsUpTo(ctx, migrationIndex+1)

		states := map[Id]struct {
			pending bool
			cursor  *Id
		}{}
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT payment_id, contract_retention_pending, contract_retention_cursor
				FROM account_payment
				WHERE payment_id IN ($1, $2)
			`, recentPaymentId, oldPaymentId)
			WithPgResult(result, err, func() {
				for result.Next() {
					var paymentId Id
					var state struct {
						pending bool
						cursor  *Id
					}
					Raise(result.Scan(&paymentId, &state.pending, &state.cursor))
					states[paymentId] = state
				}
			})
		}, OptReadOnly())

		if len(states) != 2 {
			t.Fatalf("loaded %d payment retention states, want 2", len(states))
		}
		if state := states[recentPaymentId]; !state.pending || state.cursor != nil {
			t.Fatalf("recent completed payment retention state = %+v, want pending with nil cursor", state)
		}
		if state := states[oldPaymentId]; state.pending || state.cursor != nil {
			t.Fatalf("old completed payment retention state = %+v, want converged", state)
		}
		if version := DbVersion(ctx); version != migrationIndex+1 {
			t.Fatalf("DB version = %d, want %d", version, migrationIndex+1)
		}
	})
}

// Net-escrow reconciliation reads fresh bounded balance pages instead of one
// fleet-wide snapshot. This index (v594) kept each page from rescanning the
// complete transfer_escrow history until the partial unsettled covering index
// (v601) took the pages over; the index diet then drops it
// (IndexDietEscrowBalanceIndexDrop). Up to that drop the published history
// keeps its shape.
func TestNetEscrowReconcileBalanceIndex(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		ApplyDbMigrationsUpTo(ctx, IndexDietMigrationVersion(IndexDietEscrowBalanceIndexDrop)-1)
		var indexDefinition string
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT indexdef
				FROM pg_indexes
				WHERE schemaname = current_schema()
				  AND indexname = 'transfer_escrow_balance_contract'
			`)
			WithPgResult(result, err, func() {
				if result.Next() {
					Raise(result.Scan(&indexDefinition))
				}
			})
		}, OptReadOnly())
		if !strings.Contains(indexDefinition, "(balance_id, contract_id)") {
			t.Fatalf("transfer_escrow reconciliation index = %q", indexDefinition)
		}
	})
}

// The bounded lateral query still overran on production because its complete
// per-balance history ranges required heap fetches. The appended partial
// covering index must contain only the necessary unsettled set while carrying
// the aggregate payload; changing any of those three properties recreates the
// billion-row history cost.
func TestNetEscrowReconcileUnsettledCoveringIndex(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var indexDefinition string
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT indexdef
				FROM pg_indexes
				WHERE schemaname = current_schema()
				  AND indexname = 'transfer_escrow_unsettled_balance_contract'
			`)
			WithPgResult(result, err, func() {
				if result.Next() {
					Raise(result.Scan(&indexDefinition))
				}
			})
		}, OptReadOnly())
		for _, want := range []string{
			"(balance_id, contract_id)",
			"INCLUDE (balance_byte_count)",
			"WHERE (settled = false)",
		} {
			if !strings.Contains(indexDefinition, want) {
				t.Fatalf("unsettled net-escrow index %q missing %q", indexDefinition, want)
			}
		}
	})
}

// account_feedback is read by network in the onboarding campaign, the results
// job and the onboarding email tracker. Without this index each of those
// reads scans the whole table. The build must stay online and restartable,
// and appended after the published history.
func TestAccountFeedbackNetworkIndex(t *testing.T) {
	index := migrationIndex(t, "CREATE INDEX CONCURRENTLY account_feedback_network_id_feedback_time")
	if index < publishedMigrationPrefixCount {
		t.Fatalf("account_feedback network index = %d is inside the published prefix %d", index, publishedMigrationPrefixCount)
	}
	migration, ok := migrations[index].(*OnlineSqlMigration)
	if !ok {
		t.Fatalf("account_feedback network index is %T, want *OnlineSqlMigration", migrations[index])
	}
	if !strings.Contains(migration.sql, "ON account_feedback (network_id, feedback_time)") {
		t.Fatalf("account_feedback network index = %q", migration.sql)
	}
	if !strings.Contains(migration.recoverySql, "DROP INDEX CONCURRENTLY IF EXISTS account_feedback_network_id_feedback_time") {
		t.Fatalf("account_feedback network index recovery = %q", migration.recoverySql)
	}

	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var indexDefinition string
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT indexdef
				FROM pg_indexes
				WHERE schemaname = current_schema()
				  AND indexname = 'account_feedback_network_id_feedback_time'
			`)
			WithPgResult(result, err, func() {
				if result.Next() {
					Raise(result.Scan(&indexDefinition))
				}
			})
		}, OptReadOnly())
		if !strings.Contains(indexDefinition, "ON public.account_feedback USING btree (network_id, feedback_time)") {
			t.Fatalf("account_feedback network index definition = %q", indexDefinition)
		}
	})
}

// Both production reads need a bounded network/time range. Disable sequential
// scans only to make this structural plan assertion independent of table size:
// PostgreSQL still must fall back to a Seq Scan when this index is absent.
func TestAccountFeedbackNetworkReadUsesTimeRangeIndex(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `SET LOCAL enable_seqscan = off`))
			for _, query := range []string{
				`SELECT 1 FROM account_feedback WHERE network_id = $1 AND feedback_time >= $2 LIMIT 1`,
				`SELECT feedback_time FROM account_feedback WHERE network_id = $1 AND feedback_time >= $2 ORDER BY feedback_time LIMIT 1`,
			} {
				result, err := tx.Query(ctx, `EXPLAIN (COSTS OFF) `+query, NewId(), time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
				var lines []string
				WithPgResult(result, err, func() {
					for result.Next() {
						var line string
						Raise(result.Scan(&line))
						lines = append(lines, line)
					}
				})
				plan := strings.Join(lines, "\n")
				if !strings.Contains(plan, "account_feedback_network_id_feedback_time") ||
					!strings.Contains(plan, "Index Cond:") || !strings.Contains(plan, "network_id =") ||
					!strings.Contains(plan, "feedback_time >=") || strings.Contains(plan, "Seq Scan") || strings.Contains(plan, "Sort") {
					t.Fatalf("network/time lookup cannot use the bounded ordered index:\n%s", plan)
				}
			}
		}, TxReadCommitted)
	})
}

func TestApplyDbMigrations(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := context.Background()

		ApplyDbMigrations(ctx)

		var reloptions []string
		var retiredIndexExists bool
		var idleTimeoutConfigured bool
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT coalesce(reloptions, ARRAY[]::text[])
				FROM pg_class
				WHERE oid = 'pending_task'::regclass
			`)
			WithPgResult(result, err, func() {
				if result.Next() {
					Raise(result.Scan(&reloptions))
				}
			})

			result, err = conn.Query(ctx, `
				SELECT to_regclass('transfer_contract_open_source_id_companion_contract_id') IS NOT NULL
			`)
			WithPgResult(result, err, func() {
				if result.Next() {
					Raise(result.Scan(&retiredIndexExists))
				}
			})

			result, err = conn.Query(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM pg_db_role_setting settings
					CROSS JOIN LATERAL unnest(settings.setconfig) config(value)
					WHERE settings.setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database())
					  AND settings.setrole = 0
					  AND config.value = 'idle_in_transaction_session_timeout=5min'
				)
			`)
			WithPgResult(result, err, func() {
				if result.Next() {
					Raise(result.Scan(&idleTimeoutConfigured))
				}
			})
		}, OptReadWrite())

		options := strings.Join(reloptions, ",")
		for _, want := range []string{
			"autovacuum_vacuum_scale_factor=0",
			"autovacuum_vacuum_threshold=50",
			"autovacuum_vacuum_cost_delay=0",
			"autovacuum_analyze_scale_factor=0",
			"autovacuum_analyze_threshold=50",
		} {
			if !strings.Contains(options, want) {
				t.Fatalf("pending_task reloptions %q missing %q", options, want)
			}
		}
		if retiredIndexExists {
			t.Fatal("retired 99GB companion index still exists after head migrations")
		}
		if !idleTimeoutConfigured {
			t.Fatal("database idle-in-transaction timeout was not configured")
		}
	})
}
