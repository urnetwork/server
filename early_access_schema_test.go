// The early access migration (early_access_schema.go), read back from the
// migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the outbound
// measures', and its version is its position.
func TestEarlyAccessMigrationIsAppended(t *testing.T) {
	version := EarlyAccessMigrationVersion()
	if version < 1 || len(migrations) < version || migrations[version-1] != earlyAccessMigration {
		t.Fatalf("early access migration version %d is not its position", version)
	}
	if version <= ReengagementResultsOutboundMigrationVersion() {
		t.Fatalf("early access migration %d is not after the outbound measures' %d", version, ReengagementResultsOutboundMigrationVersion())
	}
}

// Each table is created only when absent, under a five-second lock bound set
// before it, with exactly its columns, keys and checks; nothing existing is
// altered, rewritten, sampled or deleted.
func TestEarlyAccessMigrationCreatesOnlyItsTablesAndIsBounded(t *testing.T) {
	sql := earlyAccessMigration.sql
	for _, marker := range []string{
		`PERFORM set_config('lock_timeout', '5s', true);`,
		`IF to_regclass('public.network_early_access') IS NULL THEN`,
		`CREATE TABLE network_early_access (`,
		`network_id uuid NOT NULL,`,
		`program varchar(32) NOT NULL,`,
		`state varchar(16) NOT NULL,`,
		`request_time timestamp NULL,`,
		`admit_time timestamp NULL,`,
		`admit_path varchar(16) NULL,`,
		`admit_run_date date NULL,`,
		`PRIMARY KEY (network_id, program),`,
		`CREATE INDEX network_early_access_program_state_request`,
		`ON network_early_access (program, state, request_time, network_id);`,
		`IF to_regclass('public.early_access_run') IS NULL THEN`,
		`CREATE TABLE early_access_run (`,
		`run_date date NOT NULL,`,
		`mode varchar(16) NOT NULL,`,
		`config_digest varchar(64) NOT NULL,`,
		`admitted_fifo_count integer NOT NULL DEFAULT 0,`,
		`admitted_random_count integer NOT NULL DEFAULT 0,`,
		`admitted_manual_count integer NOT NULL DEFAULT 0,`,
		`start_time timestamp NOT NULL,`,
		`finish_time timestamp NULL,`,
		`PRIMARY KEY (program, run_date),`,
		`IF to_regclass('public.early_access_state') IS NULL THEN`,
		`CREATE TABLE early_access_state (`,
		`paused boolean NOT NULL,`,
		`pause_reason varchar(16) NULL,`,
		`update_time timestamp NOT NULL,`,
		`PRIMARY KEY (program),`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("early access migration lacks %q", marker)
		}
	}
	if strings.Count(sql, "CREATE TABLE") != 3 || strings.Count(sql, "CREATE INDEX") != 1 {
		t.Error("early access migration creates more or less than its three tables and one index")
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("early access migration bounds its lock wait after it creates a table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER)\b`).MatchString(sql) {
		t.Error("early access migration touches more than its own new tables")
	}
}

// The waitlist stores the program, the state, the request time and the
// admission: no column holds an address, an email, a phone, a device, a
// client, a platform or a user agent (SIDECAR-BETA.md §6).
func TestEarlyAccessMigrationStoresNoIdentifyingColumn(t *testing.T) {
	sql := strings.ToLower(earlyAccessMigration.sql)
	for _, word := range []string{"ip", "address", "email", "phone", "device", "client", "platform", "agent", "user_id"} {
		if regexp.MustCompile(`\b[a-z_]*` + word + `[a-z_]*\s+(uuid|varchar|text|inet|cidr|bytea)`).MatchString(sql) {
			t.Errorf("early access migration declares a column naming %q", word)
		}
	}
}
