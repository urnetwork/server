// The platform-auth server key migration (platform_auth_schema.go), read back
// from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the one-click unsubscribe's,
// and its version is its position.
func TestPlatformAuthServerKeyMigrationIsAppended(t *testing.T) {
	version := PlatformAuthServerKeySchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("platform auth migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != platformAuthServerKeySchemaSql {
		t.Fatalf("platform auth migration version %d is not its position", version)
	}
	if version <= EmailUnsubscribeSchemaMigrationVersion() {
		t.Fatalf("platform auth migration %d is not after the unsubscribe migration %d", version, EmailUnsubscribeSchemaMigrationVersion())
	}
}

// The table and its indexes are created only when absent, under a five-second
// lock bound set first. Nothing existing is altered, rewritten or deleted.
func TestPlatformAuthServerKeyMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := platformAuthServerKeySchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS platform_auth_server_key (`,
		`PRIMARY KEY (certificate_hash)`,
		`CREATE INDEX IF NOT EXISTS platform_auth_server_key_host_not_after ON platform_auth_server_key (host, not_after);`,
		`CREATE INDEX IF NOT EXISTS platform_auth_server_key_issue_time ON platform_auth_server_key (issue_time);`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("platform auth migration lacks %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("platform auth migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("platform auth migration touches more than its own new table")
	}
}
