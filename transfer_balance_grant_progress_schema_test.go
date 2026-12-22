// The daily grant progress migration (transfer_balance_grant_progress_schema.go),
// read back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The table is created only when absent, under a five-second lock bound set
// first, and nothing existing is altered, rewritten, sampled or deleted, so it
// can run while the previous release serves.
func TestTransferBalanceGrantProgressMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := transferBalanceGrantProgressSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS transfer_balance_grant_progress (`,
		`PRIMARY KEY (grant_kind, start_time)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("the daily grant progress migration lacks %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("the daily grant progress migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("the daily grant progress migration touches more than its own new table")
	}
}
