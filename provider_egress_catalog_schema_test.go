// The kept destination catalog's migration (provider_egress_catalog_schema.go),
// read back from the migration list.
package server

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The table is created only when absent, under a five-second lock bound set
// first, and nothing existing is altered, rewritten, sampled or deleted, so it
// can run while the previous release serves.
func TestProviderEgressCatalogMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := providerEgressCatalogSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS provider_egress_catalog (`,
		`PRIMARY KEY (singleton)`,
		`CHECK (singleton)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("the kept catalog's migration lacks %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("the kept catalog's migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("the kept catalog's migration touches more than its own new table")
	}
}

// The migration adds the empty table while another transaction holds the pool's
// table. A second migrate, and the statement a second time, keep the row that is
// there by then, and the table takes no second one.
func TestProviderEgressCatalogMigrationAddsOneEmptyRowTable(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		version := ProviderEgressCatalogSchemaMigrationVersion()
		ApplyDbMigrationsUpTo(ctx, version-1)
		rows := func() (count int) {
			Db(ctx, func(conn PgConn) {
				Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM provider_egress_catalog`).Scan(&count))
			})
			return
		}
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `LOCK TABLE provider_egress_destination IN ACCESS EXCLUSIVE MODE`))
			ApplyDbMigrationsUpTo(ctx, version)
		}, OptNoRetry())
		if got := rows(); got != 0 {
			t.Fatalf("the new table has %d rows, want none", got)
		}

		insert := func() any {
			return HandleError(func() {
				Tx(ctx, func(tx PgTx) {
					RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_egress_catalog (config_version, content, store_time) VALUES ('synthetic', 'synthetic', now())`))
				}, OptNoRetry())
			})
		}
		if r := insert(); r != nil {
			t.Fatalf("the first row was refused: %v", r)
		}
		if r := insert(); r == nil {
			t.Error("the table took a second row")
		}
		second := HandleError(func() {
			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_egress_catalog (singleton, config_version, content, store_time) VALUES (false, 'synthetic', 'synthetic', now())`))
			}, OptNoRetry())
		})
		if second == nil {
			t.Error("the table took a second row under another key")
		}

		ApplyDbMigrationsUpTo(ctx, version)
		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, providerEgressCatalogSchemaSql))
		})
		if got := DbVersion(ctx); got != version {
			t.Errorf("the database is at %d after a second migrate, want %d", got, version)
		}
		if got := rows(); got != 1 {
			t.Errorf("%d rows after a second migrate, want 1", got)
		}
	})
}
