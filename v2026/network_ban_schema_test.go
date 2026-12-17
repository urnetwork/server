// The network ban migration (network_ban_schema.go), read back from the
// migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the Embed request
// history's, and its version is its position.
func TestNetworkBanMigrationIsAppended(t *testing.T) {
	version := NetworkBanSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("network ban migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != networkBanSchemaSql {
		t.Fatalf("network ban migration version %d is not its position", version)
	}
	if version <= EmbedRequestHistorySchemaMigrationVersion() {
		t.Fatalf("network ban migration %d is not after the Embed request history's %d", version, EmbedRequestHistorySchemaMigrationVersion())
	}
}

// The table is created only when absent, under a five-second lock bound set
// first, with exactly the network, the reason, the time and the key: nothing
// that could hold what caused a ban. Nothing existing is altered, rewritten,
// sampled or deleted.
func TestNetworkBanMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := networkBanSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS network_ban (`,
		`network_id uuid NOT NULL,`,
		`reason varchar(64) NOT NULL,`,
		`ban_time timestamp NOT NULL,`,
		`PRIMARY KEY (network_id)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("network ban migration lacks %q", marker)
		}
	}
	// the columns are exactly these three
	columns := regexp.MustCompile(`(?m)^\s+([a-z_]+) [a-z]`).FindAllStringSubmatch(sql, -1)
	names := []string{}
	for _, column := range columns {
		names = append(names, column[1])
	}
	if strings.Join(names, ",") != "network_id,reason,ban_time" {
		t.Errorf("network ban columns = %v, want network_id, reason and ban_time only", names)
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("network ban migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("network ban migration touches more than its own new table")
	}
}
