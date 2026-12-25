// The 30-day retention of the verify trails and the original transitions
// (server verify_retention_schema.go; owner decision, 2026-12-12: "30 days")
// belongs to the migration catalog: the two indexes its deletes read, and the
// guards that admit those deletes alone.
package monitor

import (
	"fmt"
	"slices"

	"github.com/urnetwork/server/v2026"
)

// Versioned by its position wherever a merge places it. Built concurrently,
// so the contract reads it as the index catalog does: present only once valid
// and ready, with its complete definition.
var verifyOriginalRequestTrailIndexMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.VerifyOriginalRequestTrailIndexMigrationVersion(),
		"verification request index by its transition",
		migrationFp2Index("verify_original_request", "verify_original_request_trail", "trail_id, previous_depth", "", false))
})

var verifyTrailCreateTimeIndexMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.VerifyTrailCreateTimeIndexMigrationVersion(),
		"verification trails by their create time",
		migrationFp2Index("verify_trail", "verify_trail_create_time", "create_time, trail_id", "", false))
})

// The unconditional guards the retention's migration replaces, which v770 and
// v773 pinned.
func verifyRetentionReplacedGuards() []string {
	return []string{
		snMainnetMigrationTrigger("verify_original_transition", "verify_original_append_only", "verify_original_append_only_guard", 27),
		snMainnetMigrationTrigger("verify_trail", "verify_trail_original_append_only", "verify_original_append_only_guard", 27),
		snMainnetMigrationTrigger("verify_original_request", "verify_original_request_append_only", "verify_original_append_only_guard", 27),
		snMainnetMigrationTrigger("verify_original_request_lookup", "verify_original_request_lookup_append_only", "verify_original_append_only_guard", 27),
	}
}

// A replaced guard restored under its old name would refuse the retention's
// deletes again, so the trails would be kept for good once more.
const verifyRetentionReplacedGuardsRemoved = `NOT EXISTS(SELECT 1 FROM pg_trigger t
 WHERE NOT t.tgisinternal AND (t.tgrelid, t.tgname) IN (
 (to_regclass('public.verify_original_transition'), 'verify_original_append_only'),
 (to_regclass('public.verify_trail'), 'verify_trail_original_append_only'),
 (to_regclass('public.verify_original_request'), 'verify_original_request_append_only'),
 (to_regclass('public.verify_original_request_lookup'), 'verify_original_request_lookup_append_only')))`

// Supersedes v770 and v773 from its version and keeps the rest of their
// custody: every column, constraint, key, index, function and trigger they
// pinned but the four append-only guards it replaces. To those it adds the
// retention guard, which refuses every UPDATE and admits a DELETE only in the
// retention's transaction of a row past its 30 days; its four triggers; the
// TRUNCATE guards of verify_trail and verify_original_transition; and the
// absence of the replaced guards.
var verifyRetentionMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	replaced := verifyRetentionReplacedGuards()
	kept := []string{}
	removed := 0
	for _, predicate := range slices.Concat(snMainnetVerifyOriginalPredicates(), snMainnetVerifyRequestPredicates()) {
		if slices.Contains(replaced, predicate) {
			removed++
			continue
		}
		kept = append(kept, predicate)
	}
	if removed != len(replaced) {
		panic(fmt.Errorf("the verify retention contract replaced %d of v770 and v773's guards, want %d", removed, len(replaced)))
	}
	return migrationCurrentSuffix(
		server.VerifyRetentionMigrationVersion(),
		"verification originals deleted only by their 30-day retention",
		append(kept,
			snMainnetMigrationFunction("verify_retention_guard()", "trigger", "plpgsql", "v", false, server.VerifyRetentionGuardBodySql()),
			snMainnetMigrationTrigger("verify_trail", "verify_trail_retention_guard", "verify_retention_guard", 27),
			snMainnetMigrationTrigger("verify_trail", "verify_trail_no_truncate", "verify_original_append_only_guard", 34),
			snMainnetMigrationTrigger("verify_original_transition", "verify_original_transition_retention_guard", "verify_retention_guard", 27),
			snMainnetMigrationTrigger("verify_original_transition", "verify_original_transition_no_truncate", "verify_original_append_only_guard", 34),
			snMainnetMigrationTrigger("verify_original_request", "verify_original_request_retention_guard", "verify_retention_guard", 27),
			snMainnetMigrationTrigger("verify_original_request_lookup", "verify_original_request_lookup_retention_guard", "verify_retention_guard", 27),
			verifyRetentionReplacedGuardsRemoved,
		)...)
})
