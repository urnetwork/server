// The one-click unsubscribe migration (email_unsubscribe_schema.go), read back
// from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the network ban
// table's, and its version is its position.
func TestEmailUnsubscribeMigrationIsAppended(t *testing.T) {
	version := EmailUnsubscribeSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("one-click unsubscribe migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != emailUnsubscribeSchemaSql {
		t.Fatalf("one-click unsubscribe migration version %d is not its position", version)
	}
	if version <= NetworkBanSchemaMigrationVersion() {
		t.Fatalf("one-click unsubscribe migration %d is not after the network ban table's %d", version, NetworkBanSchemaMigrationVersion())
	}
}

// The table is created only when absent, under a five-second lock bound set
// first, with exactly the address digest, the stream, the time and the key:
// no column can hold an address. Nothing existing is altered, rewritten,
// sampled or deleted.
func TestEmailUnsubscribeMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := emailUnsubscribeSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS email_unsubscribe (`,
		`user_auth_hash bytea NOT NULL,`,
		`stream varchar(32) NOT NULL,`,
		`unsubscribe_time timestamp NOT NULL,`,
		`PRIMARY KEY (user_auth_hash, stream)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("one-click unsubscribe migration lacks %q", marker)
		}
	}
	// the columns are exactly these three
	columns := regexp.MustCompile(`(?m)^\s+([a-z_]+) [a-z]`).FindAllStringSubmatch(sql, -1)
	names := []string{}
	for _, column := range columns {
		names = append(names, column[1])
	}
	if strings.Join(names, ",") != "user_auth_hash,stream,unsubscribe_time" {
		t.Errorf("one-click unsubscribe columns = %v, want user_auth_hash, stream and unsubscribe_time only", names)
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("one-click unsubscribe migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("one-click unsubscribe migration touches more than its own new table")
	}
}
