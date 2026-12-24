// The reset codes' address migration (user_auth_reset_address_schema.go), read
// back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after an authorization
// code's refresh family, and its version is its position.
func TestUserAuthResetAddressMigrationIsAppended(t *testing.T) {
	version := UserAuthResetAddressSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("reset code address migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != userAuthResetAddressSchemaSql {
		t.Fatalf("reset code address migration version %d is not its position", version)
	}
	if version <= OauthCodeRefreshFamilySchemaMigrationVersion() {
		t.Fatalf("reset code address migration %d is not after the oauth code refresh family's %d", version, OauthCodeRefreshFamilySchemaMigrationVersion())
	}
}

// The reset codes gain one nullable uuid column, without a default, and one
// partial index over the codes that keep it, each only when absent, under a
// two-second lock bound set first. The index is built in the migration's
// transaction, not CONCURRENTLY, over a table of a week of reset codes, and
// nothing existing is rewritten, sampled or deleted.
func TestUserAuthResetAddressMigrationAddsOnlyItsColumnAndIsBounded(t *testing.T) {
	sql := userAuthResetAddressSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '2s';`,
		`ALTER TABLE user_auth_reset ADD COLUMN IF NOT EXISTS user_auth_hash uuid NULL;`,
		`CREATE INDEX IF NOT EXISTS user_auth_reset_user_auth_hash_time`,
		`ON user_auth_reset (reset_time)`,
		`WHERE user_auth_hash IS NOT NULL;`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("reset code address migration lacks %q", marker)
		}
	}
	if strings.Count(sql, "ALTER TABLE") != 1 || strings.Count(sql, "CREATE INDEX") != 1 || strings.Contains(sql, "UNIQUE") {
		t.Error("reset code address migration does more than add one column and one index")
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "ALTER TABLE") {
		t.Error("reset code address migration bounds its lock wait after it alters the table")
	}
	// the index's predicate is the one NOT NULL, and no column gets a default
	if strings.Count(sql, "NOT NULL") != strings.Count(sql, "IS NOT NULL") {
		t.Error("reset code address migration adds a NOT NULL column")
	}
	if regexp.MustCompile(`(?i)\b(UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|DEFAULT|CONCURRENTLY|CREATE TABLE)\b`).MatchString(sql) {
		t.Error("reset code address migration touches more than its column and index")
	}
}
