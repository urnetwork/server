// The monitor write heartbeat migration (monitor_heartbeat_schema.go), read
// back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the network bans',
// and its version is its position.
func TestMonitorHeartbeatMigrationIsAppended(t *testing.T) {
	version := MonitorHeartbeatSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("monitor heartbeat migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != monitorHeartbeatSchemaSql {
		t.Fatalf("monitor heartbeat migration version %d is not its position", version)
	}
	if version <= NetworkBanSchemaMigrationVersion() {
		t.Fatalf("monitor heartbeat migration %d is not after the network bans' %d", version, NetworkBanSchemaMigrationVersion())
	}
}

// The table is created only when absent, under a five-second lock bound set
// first, with exactly a slot, a time and a count and the key: no column that
// could hold an id. Nothing existing is altered, rewritten, sampled or deleted.
func TestMonitorHeartbeatMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := monitorHeartbeatSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS monitor_heartbeat (`,
		`heartbeat_slot smallint NOT NULL,`,
		`beat_time timestamp NOT NULL,`,
		`beat_count bigint NOT NULL,`,
		`PRIMARY KEY (heartbeat_slot)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("monitor heartbeat migration lacks %q", marker)
		}
	}
	// the columns are exactly these three
	columns := regexp.MustCompile(`(?m)^\s+([a-z_]+) [a-z]`).FindAllStringSubmatch(sql, -1)
	names := []string{}
	for _, column := range columns {
		names = append(names, column[1])
	}
	if strings.Join(names, ",") != "heartbeat_slot,beat_time,beat_count" {
		t.Errorf("monitor heartbeat columns = %v, want heartbeat_slot, beat_time and beat_count only", names)
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("monitor heartbeat migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY|uuid)\b`).MatchString(sql) {
		t.Error("monitor heartbeat migration touches more than its own new table, or holds an id")
	}
}
