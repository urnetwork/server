// The self-serve Embed migration (embed_request_schema.go), read back from the
// migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the carrier
// filter's, and its version is its position.
func TestEmbedRequestMigrationIsAppended(t *testing.T) {
	version := EmbedRequestSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("self-serve Embed migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != embedRequestSchemaSql {
		t.Fatalf("self-serve Embed migration version %d is not its position", version)
	}
	if version <= ProviderCarrierMigrationVersion().EgressMobileIndex {
		t.Fatalf("self-serve Embed migration %d is not after the carrier filter's %d", version, ProviderCarrierMigrationVersion().EgressMobileIndex)
	}
}

// The tables and their indexes are created only when absent, under a
// five-second lock bound set first, with exactly their columns and keys;
// nothing existing is altered, rewritten, sampled or deleted.
func TestEmbedRequestMigrationCreatesOnlyItsTablesAndIsBounded(t *testing.T) {
	sql := embedRequestSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS embed_request (`,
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
		`PRIMARY KEY (network_id)`,
		`CREATE INDEX IF NOT EXISTS embed_request_status_request_time`,
		`CREATE TABLE IF NOT EXISTS embed_terms_acceptance (`,
		`acceptance_id uuid NOT NULL,`,
		`terms_version varchar(16) NOT NULL,`,
		`terms_sha256 char(64) NOT NULL,`,
		`accept_time timestamp NOT NULL,`,
		`client_ip varchar(64) NOT NULL DEFAULT '',`,
		`PRIMARY KEY (acceptance_id)`,
		`CREATE INDEX IF NOT EXISTS embed_terms_acceptance_network_accept_time`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("self-serve Embed migration lacks %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("self-serve Embed migration bounds its lock wait after it creates a table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("self-serve Embed migration touches more than its own new tables")
	}
}
