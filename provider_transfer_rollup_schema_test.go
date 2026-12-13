// The provider list's hourly transfer rollup migration
// (provider_transfer_rollup_schema.go), read back from the migration list.
package server

import (
	"context"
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

// The fillfactor migration is a catalog change after the rollup's tables: the
// lock bound first, then provider_transfer_day's fillfactor alone, which
// rewrites nothing and locks out no read or write.
func TestProviderTransferDayFillfactorMigrationIsCatalogOnly(t *testing.T) {
	version := ProviderTransferDayFillfactorMigrationVersion()
	if version <= ProviderTransferRollupSchemaMigrationVersion() || len(migrations) < version {
		t.Fatalf("provider transfer day fillfactor migration version %d is not after the rollup's %d", version, ProviderTransferRollupSchemaMigrationVersion())
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != providerTransferDayFillfactorSql {
		t.Fatalf("provider transfer day fillfactor migration version %d is not its position", version)
	}
	if sql := strings.Join(strings.Fields(providerTransferDayFillfactorSql), " "); sql != "SET LOCAL lock_timeout = '5s'; ALTER TABLE provider_transfer_day SET (fillfactor = 90);" {
		t.Fatalf("provider transfer day fillfactor migration = %q, want the lock bound and the fillfactor alone", sql)
	}
}

// The root cause of the rollup's disk cost (2026-12-13): provider_transfer_day
// kept half of each page free for rewrites, but 95% of its rows on Main were
// written once. After every migration its fillfactor is 90, and new rows fill
// a page to 90%: 27 rows of the production width (a 24-hour array, 264 bytes,
// and its 4-byte line pointer), where fillfactor 50 put 15.
func TestProviderTransferDayFillfactorAfterMigrations(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var reloptions []string
		var blockSize int64
		MaintenanceDb(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(
				ctx,
				`
					SELECT coalesce(reloptions, ARRAY[]::text[]), current_setting('block_size')::bigint
					FROM pg_class
					WHERE oid = to_regclass('public.provider_transfer_day')
				`,
			).Scan(&reloptions, &blockSize))
		}, OptReadOnly())
		if strings.Join(reloptions, ",") != "fillfactor=90" {
			t.Fatalf("provider_transfer_day options = %v, want fillfactor=90", reloptions)
		}

		const rowCount = 2700
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO provider_transfer_day (client_id, day, hour_byte_counts)
					SELECT md5('provider-transfer-day-fillfactor-' || g)::uuid, '2026-12-10', array_fill(1::bigint, ARRAY[24])
					FROM generate_series(1, $1::integer) g
				`,
				rowCount,
			))
		})
		var rowBytes int64
		var pageCount int64
		MaintenanceDb(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(
				ctx,
				`
					SELECT
						(SELECT max(pg_column_size(day_row.*)) FROM provider_transfer_day day_row),
						pg_relation_size('public.provider_transfer_day') / current_setting('block_size')::bigint
				`,
			).Scan(&rowBytes, &pageCount))
		}, OptReadOnly())
		// the page past its 24-byte header, less the tenth kept free, holds the
		// rows and their line pointers
		rowsPerPage := (blockSize*90/100 - 24) / (rowBytes + 4)
		if rowBytes != 264 || rowsPerPage != 27 || pageCount != (rowCount+rowsPerPage-1)/rowsPerPage {
			t.Fatalf("%d day rows of %d bytes take %d pages, want %d rows a page", rowCount, rowBytes, pageCount, rowsPerPage)
		}
	})
}
