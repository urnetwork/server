// The Embed monthly data grant migration (network_embed_grant_schema.go), read
// back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the
// product-updates email's, and its version is its position.
func TestNetworkEmbedGrantMigrationIsAppended(t *testing.T) {
	version := NetworkEmbedGrantSchemaMigrationVersion()
	if version < 1 || len(migrations) < version || migrations[version-1] != networkEmbedGrantMigration {
		t.Fatalf("Embed grant migration version %d is not its position", version)
	}
	if version <= ProductUpdatesEmailSchemaMigrationVersion() {
		t.Fatalf("Embed grant migration %d is not after the product-updates email's %d", version, ProductUpdatesEmailSchemaMigrationVersion())
	}
}

// The table is created only when absent, under a five-second lock bound set
// before it, with exactly its columns and key; nothing existing is altered,
// rewritten, sampled or deleted.
func TestNetworkEmbedGrantMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := networkEmbedGrantMigration.sql
	for _, marker := range []string{
		`PERFORM set_config('lock_timeout', '5s', true);`,
		`IF to_regclass('public.network_embed_grant') IS NULL THEN`,
		`CREATE TABLE network_embed_grant (`,
		`network_id uuid NOT NULL,`,
		`monthly_byte_count bigint NOT NULL,`,
		`start_time timestamp NOT NULL,`,
		`end_time timestamp NOT NULL,`,
		`cycle_start_time timestamp NULL,`,
		`balance_id uuid NULL,`,
		`create_time timestamp NOT NULL,`,
		`update_time timestamp NOT NULL,`,
		`PRIMARY KEY (network_id)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("Embed grant migration lacks %q", marker)
		}
	}
	if strings.Count(sql, " NOT NULL") != 6 {
		t.Errorf("Embed grant migration has %d not-null columns, want exactly its 6", strings.Count(sql, " NOT NULL"))
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("Embed grant migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|INDEX)\b`).MatchString(sql) {
		t.Error("Embed grant migration touches more than its own new table")
	}
}
