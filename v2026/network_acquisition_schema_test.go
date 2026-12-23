// The sign-up acquisition migration (network_acquisition_schema.go), read back
// from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the mail
// context's, and its version is its position.
func TestNetworkAcquisitionMigrationIsAppended(t *testing.T) {
	version := NetworkAcquisitionMigrationVersion()
	if version < 1 || len(migrations) < version || migrations[version-1] != networkAcquisitionMigration {
		t.Fatalf("network acquisition migration version %d is not its position", version)
	}
	if version <= NetworkMailContextVersion() {
		t.Fatalf("network acquisition migration %d is not after the mail context's %d", version, NetworkMailContextVersion())
	}
}

// The table is created only when absent, under a five-second lock bound set
// before it, with exactly its columns and key; nothing existing is altered,
// rewritten, sampled or deleted.
func TestNetworkAcquisitionMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := networkAcquisitionMigration.sql
	for _, marker := range []string{
		`PERFORM set_config('lock_timeout', '5s', true);`,
		`IF to_regclass('public.network_acquisition') IS NULL THEN`,
		`CREATE TABLE network_acquisition (`,
		`network_id uuid NOT NULL,`,
		`channel varchar(16) NOT NULL DEFAULT '',`,
		`utm_source varchar(64) NOT NULL DEFAULT '',`,
		`utm_medium varchar(64) NOT NULL DEFAULT '',`,
		`utm_campaign varchar(64) NOT NULL DEFAULT '',`,
		`utm_content varchar(64) NOT NULL DEFAULT '',`,
		`utm_term varchar(64) NOT NULL DEFAULT '',`,
		`referrer_host varchar(128) NOT NULL DEFAULT '',`,
		`landing_path varchar(128) NOT NULL DEFAULT '',`,
		`create_time timestamp NOT NULL,`,
		`PRIMARY KEY (network_id)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("network acquisition migration lacks %q", marker)
		}
	}
	if strings.Count(sql, " NOT NULL") != 10 {
		t.Errorf("network acquisition migration has %d not-null columns, want exactly its 10", strings.Count(sql, " NOT NULL"))
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("network acquisition migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|INDEX)\b`).MatchString(sql) {
		t.Error("network acquisition migration touches more than its own new table")
	}
}
