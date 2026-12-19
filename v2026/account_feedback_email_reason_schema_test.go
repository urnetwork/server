// The feedback email reason migration (account_feedback_email_reason_schema.go),
// read back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the sign-up
// acquisition table's, and its version is its position.
func TestAccountFeedbackEmailReasonMigrationIsAppended(t *testing.T) {
	version := AccountFeedbackEmailReasonSchemaVersion()
	if version < 1 || len(migrations) < version || migrations[version-1] != accountFeedbackEmailReasonSchemaMigration {
		t.Fatalf("feedback email reason migration version %d is not its position", version)
	}
	if version <= NetworkAcquisitionMigrationVersion() {
		t.Fatalf("feedback email reason migration %d is not after the sign-up acquisition table's %d", version, NetworkAcquisitionMigrationVersion())
	}
}

// The column is added only when absent, nullable with no default (no rewrite,
// and every row already stored reads NULL), under a five-second lock bound set
// first; nothing else is altered, and nothing is updated, deleted or indexed.
func TestAccountFeedbackEmailReasonMigrationIsBoundedAndAdditive(t *testing.T) {
	sql := accountFeedbackEmailReasonSchemaMigration.sql
	for _, marker := range []string{
		`PERFORM set_config('lock_timeout', '5s', true);`,
		`ALTER TABLE account_feedback`,
		`ADD COLUMN IF NOT EXISTS email_reason varchar(32) NULL;`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("the migration does not contain %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "ALTER TABLE") {
		t.Error("the lock bound is set after the alter")
	}
	if strings.Count(strings.ToUpper(sql), "ALTER TABLE") != 1 || strings.Count(sql, "ADD COLUMN") != 1 {
		t.Error("the migration alters more than one column of account_feedback")
	}
	if regexp.MustCompile(`(?i)\b(DEFAULT|NOT NULL|UPDATE|INSERT|DELETE|TRUNCATE|DROP|RENAME|INDEX|CONSTRAINT|ANALYZE|VACUUM)\b`).MatchString(sql) {
		t.Error("the migration does more than add a nullable column")
	}
}
