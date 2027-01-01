// The Embed request's country and contact email migration
// (embed_request_contact_schema.go), read back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, behind every migration
// that was there before it, and its version is its position.
func TestEmbedRequestContactMigrationIsAppended(t *testing.T) {
	version := EmbedRequestContactSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("Embed request contact migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != embedRequestContactSchemaSql {
		t.Fatalf("Embed request contact migration version %d is not its position", version)
	}
	if previous := BackupContractUserSchemaMigrationVersion(); version <= previous {
		t.Fatalf("Embed request contact migration %d is not behind the backup's contract user schema %d", version, previous)
	}
}

// It only adds the two columns, with a constant default, to the request and
// its history, under a five-second lock bound set first.
func TestEmbedRequestContactMigrationAddsOnlyItsColumnsAndIsBounded(t *testing.T) {
	sql := embedRequestContactSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`ALTER TABLE embed_request\n`,
		`ALTER TABLE embed_request_history\n`,
	} {
		if !strings.Contains(sql, strings.ReplaceAll(marker, `\n`, "\n")) {
			t.Errorf("Embed request contact migration lacks %q", marker)
		}
	}
	for _, column := range []string{
		`ADD COLUMN IF NOT EXISTS country_code varchar(2) NOT NULL DEFAULT ''`,
		`ADD COLUMN IF NOT EXISTS contact_email varchar(254) NOT NULL DEFAULT ''`,
	} {
		if n := strings.Count(sql, column); n != 2 {
			t.Errorf("Embed request contact migration has %q %d times, want 2", column, n)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "ALTER TABLE") {
		t.Error("Embed request contact migration bounds its lock wait after it alters a table")
	}
	if regexp.MustCompile(`(?i)\b(UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("Embed request contact migration does more than add its columns")
	}
}
