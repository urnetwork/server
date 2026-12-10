// The weekly pay-in sweep migration (payin_sweep_schema.go), read back from the
// migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the fronts' server
// key table's, and its version is its position.
func TestPayinSweepMigrationIsAppended(t *testing.T) {
	version := PayinSweepSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("pay-in sweep migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != payinSweepSchemaSql {
		t.Fatalf("pay-in sweep migration version %d is not its position", version)
	}
	if version <= OauthClientSecretSchemaMigrationVersion() || version <= PlatformAuthServerKeySchemaMigrationVersion() {
		t.Fatalf("pay-in sweep migration %d is not after the oauth client secret column's %d and the fronts' server key table's %d",
			version, OauthClientSecretSchemaMigrationVersion(), PlatformAuthServerKeySchemaMigrationVersion())
	}
}

// The tables are created only when absent, under a five-second lock bound set
// first, with exactly their columns, keys and the ledger's index. Nothing
// existing is altered, rewritten, sampled or deleted.
func TestPayinSweepMigrationCreatesOnlyItsTablesAndIsBounded(t *testing.T) {
	sql := payinSweepSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS payin_sweep_state (`,
		`mode varchar(8) NOT NULL,`,
		`version bigint NOT NULL,`,
		`state text NOT NULL,`,
		`update_time timestamp NOT NULL,`,
		`PRIMARY KEY (mode)`,
		`CREATE TABLE IF NOT EXISTS payin_sweep_event (`,
		`event_id uuid NOT NULL,`,
		`kind varchar(32) NOT NULL,`,
		`event_time timestamp NOT NULL,`,
		`data text NOT NULL,`,
		`PRIMARY KEY (event_id)`,
		`CREATE INDEX IF NOT EXISTS payin_sweep_event_mode_time`,
		`ON payin_sweep_event (mode, event_time);`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("pay-in sweep migration lacks %q", marker)
		}
	}
	columns := regexp.MustCompile(`(?m)^\s+([a-z_]+) [a-z]`).FindAllStringSubmatch(sql, -1)
	names := []string{}
	for _, column := range columns {
		names = append(names, column[1])
	}
	if strings.Join(names, ",") != "mode,version,state,update_time,event_id,mode,kind,event_time,data" {
		t.Errorf("pay-in sweep columns = %v", names)
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("pay-in sweep migration bounds its lock wait after it creates a table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("pay-in sweep migration touches more than its own new tables")
	}
}
