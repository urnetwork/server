// The provider list's hourly transfer rollup migration
// (provider_transfer_rollup_schema.go), read back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the verification
// originals' retention guards, and its version is its position.
func TestProviderTransferRollupMigrationIsAppended(t *testing.T) {
	version := ProviderTransferRollupSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("provider transfer rollup migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != providerTransferRollupSchemaSql {
		t.Fatalf("provider transfer rollup migration version %d is not its position", version)
	}
	if version <= VerifyRetentionMigrationVersion() {
		t.Fatalf("provider transfer rollup migration %d is not after the verify retention guards' %d", version, VerifyRetentionMigrationVersion())
	}
}

// The tables are created only when absent, under a five-second lock bound set
// first, with exactly their columns, keys and indexes. Nothing existing is
// altered, read, rewritten or deleted: the backfill is the taskworker's.
func TestProviderTransferRollupMigrationCreatesOnlyItsTablesAndIsBounded(t *testing.T) {
	sql := providerTransferRollupSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS provider_transfer_day (`,
		`client_id uuid NOT NULL,`,
		`day timestamp NOT NULL,`,
		`hour_byte_counts bigint[] NOT NULL,`,
		`PRIMARY KEY (client_id, day)
	) WITH (fillfactor = 50);`,
		`CREATE INDEX IF NOT EXISTS provider_transfer_day_day`,
		`ON provider_transfer_day (day);`,
		`CREATE TABLE IF NOT EXISTS provider_transfer_hour (`,
		`hour_start timestamp NOT NULL,`,
		`roll_time timestamp NOT NULL,`,
		`contract_count bigint NOT NULL,`,
		`byte_count bigint NOT NULL,`,
		`PRIMARY KEY (hour_start)`,
		`CREATE TABLE IF NOT EXISTS provider_transfer_unresolved (`,
		`contract_id uuid NOT NULL,`,
		`PRIMARY KEY (contract_id, hour_start)`,
		`CREATE INDEX IF NOT EXISTS provider_transfer_unresolved_hour_start`,
		`ON provider_transfer_unresolved (hour_start, contract_id);`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("provider transfer rollup migration lacks %q", marker)
		}
	}
	columns := regexp.MustCompile(`(?m)^\s+([a-z_]+) [a-z]`).FindAllStringSubmatch(sql, -1)
	names := []string{}
	for _, column := range columns {
		names = append(names, column[1])
	}
	if strings.Join(names, ",") != "client_id,day,hour_byte_counts,hour_start,roll_time,contract_count,byte_count,contract_id,hour_start,client_id,byte_count" {
		t.Errorf("provider transfer rollup columns = %v", names)
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("provider transfer rollup migration bounds its lock wait after it creates a table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|SELECT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("provider transfer rollup migration touches more than its own new tables")
	}
	if strings.Count(sql, "CREATE TABLE IF NOT EXISTS") != 3 || strings.Count(sql, "CREATE INDEX IF NOT EXISTS") != 2 ||
		strings.Count(sql, "CREATE ") != 5 {
		t.Error("provider transfer rollup migration creates more than its three tables and two indexes")
	}
}
