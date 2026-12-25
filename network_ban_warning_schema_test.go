// The network ban warning migration (network_ban_warning_schema.go), read back
// from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the network bans',
// and its version is its position.
func TestNetworkBanWarningMigrationIsAppended(t *testing.T) {
	version := NetworkBanWarningSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("network ban warning migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != networkBanWarningSchemaSql {
		t.Fatalf("network ban warning migration version %d is not its position", version)
	}
	if version <= NetworkBanSchemaMigrationVersion() {
		t.Fatalf("network ban warning migration %d is not after the network bans' %d", version, NetworkBanSchemaMigrationVersion())
	}
}

// The table is created only when absent, under a five-second lock bound set
// first, with exactly the network, the reason, the time and the key: nothing
// that could hold what caused a warning. Nothing existing is altered,
// rewritten, sampled or deleted.
func TestNetworkBanWarningMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := networkBanWarningSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS network_ban_warning (`,
		`network_id uuid NOT NULL,`,
		`reason varchar(64) NOT NULL,`,
		`warn_time timestamp NOT NULL,`,
		`PRIMARY KEY (network_id, reason)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("network ban warning migration lacks %q", marker)
		}
	}
	columns := regexp.MustCompile(`(?m)^\s+([a-z_]+) [a-z]`).FindAllStringSubmatch(sql, -1)
	names := []string{}
	for _, column := range columns {
		names = append(names, column[1])
	}
	if strings.Join(names, ",") != "network_id,reason,warn_time" {
		t.Errorf("network ban warning columns = %v, want network_id, reason and warn_time only", names)
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("network ban warning migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("network ban warning migration touches more than its own new table")
	}
}
