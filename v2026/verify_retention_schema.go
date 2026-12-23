// The verify trails and the original transitions, the signed receipts of every
// verification step, with the request indexes that name them, were append-only
// and kept for good: every hop of a trail names a provider's client id, when it
// was confirmed and a keyed hash of its egress prefix. They are now kept 30
// days, and deleted after that by the retention task alone
// (model.RemoveExpiredVerifyOriginals); an edit is still refused (owner
// decision, 2026-12-12: "30 days").
//
// Three migrations:
//
//   - verify_original_request_trail, an index of the request index by the
//     transition it names: without it a transition's delete would read the
//     whole request index for its referencing rows.
//   - verify_trail_create_time, an index of the trails by their create time,
//     which the retention reads its oldest trails by, as the proof index reads
//     its window.
//   - the guards: verify_retention_guard replaces the unconditional
//     append-only guard (verify_original_append_only_guard) on verify_trail,
//     verify_original_transition, verify_original_request and
//     verify_original_request_lookup. It refuses every UPDATE, and a DELETE
//     unless the transaction set urnetwork.verify_retention to on (SET LOCAL)
//     and the row is older than 30 days: a trail by its create time, a
//     transition by its observed time, a request index row by its
//     transition's. TRUNCATE stays refused on all four, by the unconditional
//     guard, which every other table it guards keeps.
//
// Both indexes are built CONCURRENTLY, as the verify steps write the tables;
// an interrupted build leaves an invalid index, which the rerun drops before it
// builds again. The closures (verify_original_request_closed) are permanent
// fences and keep their guard. Apply all three before deploying the taskworker
// that deletes; the release running when they apply never deletes.
package server

const verifyOriginalRequestTrailIndexRecoverySql = `
	DROP INDEX CONCURRENTLY IF EXISTS verify_original_request_trail
`

const verifyOriginalRequestTrailIndexSql = `
	CREATE INDEX CONCURRENTLY verify_original_request_trail
	ON verify_original_request (trail_id, previous_depth)
`

const verifyOriginalRequestTrailIndexAuditSql = `
	DROP INDEX IF EXISTS verify_original_request_trail;
	CREATE INDEX verify_original_request_trail
	ON verify_original_request (trail_id, previous_depth)
`

var verifyOriginalRequestTrailIndexMigration = newRestartableOnlineSqlMigration(
	verifyOriginalRequestTrailIndexRecoverySql,
	verifyOriginalRequestTrailIndexSql,
	verifyOriginalRequestTrailIndexAuditSql,
)

const verifyTrailCreateTimeIndexRecoverySql = `
	DROP INDEX CONCURRENTLY IF EXISTS verify_trail_create_time
`

const verifyTrailCreateTimeIndexSql = `
	CREATE INDEX CONCURRENTLY verify_trail_create_time
	ON verify_trail (create_time, trail_id)
`

const verifyTrailCreateTimeIndexAuditSql = `
	DROP INDEX IF EXISTS verify_trail_create_time;
	CREATE INDEX verify_trail_create_time
	ON verify_trail (create_time, trail_id)
`

var verifyTrailCreateTimeIndexMigration = newRestartableOnlineSqlMigration(
	verifyTrailCreateTimeIndexRecoverySql,
	verifyTrailCreateTimeIndexSql,
	verifyTrailCreateTimeIndexAuditSql,
)

// The guard's body, as the catalog keeps it (pg_proc.prosrc).
const verifyRetentionGuardBody = `
DECLARE kept_since timestamp;
BEGIN
 IF TG_OP = 'DELETE' AND current_setting('urnetwork.verify_retention', true) = 'on' THEN
  IF TG_TABLE_NAME = 'verify_trail' THEN
   kept_since := OLD.create_time;
  ELSIF TG_TABLE_NAME = 'verify_original_transition' THEN
   kept_since := OLD.observed_time;
  ELSE
   SELECT t.observed_time INTO kept_since FROM verify_original_transition t
    WHERE t.trail_id = OLD.trail_id AND t.previous_depth = OLD.previous_depth;
  END IF;
  IF kept_since < (now() AT TIME ZONE 'utc') - interval '30 days' THEN
   RETURN OLD;
  END IF;
 END IF;
 RAISE EXCEPTION 'verification originals are append-only';
END
`

const verifyRetentionSchemaSql = `
SET LOCAL lock_timeout = '5s';
CREATE FUNCTION verify_retention_guard() RETURNS trigger LANGUAGE plpgsql AS $verify_retention_guard$` + verifyRetentionGuardBody + `$verify_retention_guard$;
DROP TRIGGER verify_trail_original_append_only ON verify_trail;
CREATE TRIGGER verify_trail_retention_guard BEFORE UPDATE OR DELETE ON verify_trail
 FOR EACH ROW EXECUTE FUNCTION verify_retention_guard();
CREATE TRIGGER verify_trail_no_truncate BEFORE TRUNCATE ON verify_trail
 FOR EACH STATEMENT EXECUTE FUNCTION verify_original_append_only_guard();
DROP TRIGGER verify_original_append_only ON verify_original_transition;
CREATE TRIGGER verify_original_transition_retention_guard BEFORE UPDATE OR DELETE ON verify_original_transition
 FOR EACH ROW EXECUTE FUNCTION verify_retention_guard();
CREATE TRIGGER verify_original_transition_no_truncate BEFORE TRUNCATE ON verify_original_transition
 FOR EACH STATEMENT EXECUTE FUNCTION verify_original_append_only_guard();
DROP TRIGGER verify_original_request_append_only ON verify_original_request;
CREATE TRIGGER verify_original_request_retention_guard BEFORE UPDATE OR DELETE ON verify_original_request
 FOR EACH ROW EXECUTE FUNCTION verify_retention_guard();
DROP TRIGGER verify_original_request_lookup_append_only ON verify_original_request_lookup;
CREATE TRIGGER verify_original_request_lookup_retention_guard BEFORE UPDATE OR DELETE ON verify_original_request_lookup
 FOR EACH ROW EXECUTE FUNCTION verify_retention_guard();
`

// The version of the request index's migration in this binary, found by its
// SQL, so the monitor and the tests follow it to whatever position a merge
// gives it. Zero when the binary lacks it.
func VerifyOriginalRequestTrailIndexMigrationVersion() int {
	for index, migration := range migrations {
		if online, ok := migration.(*OnlineSqlMigration); ok && online.sql == verifyOriginalRequestTrailIndexSql {
			return index + 1
		}
	}
	return 0
}

// The version of the trail index's migration in this binary, or zero.
func VerifyTrailCreateTimeIndexMigrationVersion() int {
	for index, migration := range migrations {
		if online, ok := migration.(*OnlineSqlMigration); ok && online.sql == verifyTrailCreateTimeIndexSql {
			return index + 1
		}
	}
	return 0
}

// The version of the guards' migration in this binary, or zero.
func VerifyRetentionMigrationVersion() int {
	return sqlMigrationVersion(verifyRetentionSchemaSql)
}

// The guard's body, for the monitor's contract.
func VerifyRetentionGuardBodySql() string {
	return verifyRetentionGuardBody
}
