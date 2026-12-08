// The self-serve Embed request history migration
// (embed_request_history_schema.go), read back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the requests',
// and its version is its position.
func TestEmbedRequestHistoryMigrationIsAppended(t *testing.T) {
	version := EmbedRequestHistorySchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("Embed request history migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != embedRequestHistorySchemaSql {
		t.Fatalf("Embed request history migration version %d is not its position", version)
	}
	if version <= EmbedRequestSchemaMigrationVersion() {
		t.Fatalf("Embed request history migration %d is not after the requests' %d", version, EmbedRequestSchemaMigrationVersion())
	}
}

// The table and its index are created only when absent, under a five-second
// lock bound set first, with exactly the request's columns, the archive time
// and the key; nothing existing is altered, rewritten, sampled or deleted.
func TestEmbedRequestHistoryMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := embedRequestHistorySchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS embed_request_history (`,
		`history_id uuid NOT NULL,`,
		`network_id uuid NOT NULL,`,
		`user_id uuid NOT NULL,`,
		`app_name varchar(128) NOT NULL,`,
		`website varchar(256) NOT NULL,`,
		`use_case varchar(4000) NOT NULL,`,
		`expected_monthly_users bigint NOT NULL,`,
		`expected_monthly_byte_count bigint NOT NULL,`,
		`request_time timestamp NOT NULL,`,
		`update_time timestamp NOT NULL,`,
		`status varchar(16) NOT NULL,`,
		`decision_time timestamp NULL,`,
		`offer_client_limit int NULL,`,
		`offer_monthly_byte_count bigint NULL,`,
		`offer_months int NULL,`,
		`offer_terms_version varchar(16) NULL,`,
		`accept_time timestamp NULL,`,
		`archive_time timestamp NOT NULL,`,
		`PRIMARY KEY (history_id)`,
		`CREATE INDEX IF NOT EXISTS embed_request_history_network_request_time`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("Embed request history migration lacks %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("Embed request history migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("Embed request history migration touches more than its own new table")
	}
}
