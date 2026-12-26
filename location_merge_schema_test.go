// The merged location ids' migration (location_merge_schema.go), read back from
// the migration list.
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
func TestLocationMergeMigrationCreatesOnlyItsTableAndIsBounded(t *testing.T) {
	sql := locationMergeSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`CREATE TABLE IF NOT EXISTS location_merge (`,
		`PRIMARY KEY (merged_id)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("the merged locations migration lacks %q", marker)
		}
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "CREATE TABLE") {
		t.Error("the merged locations migration bounds its lock wait after it creates the table")
	}
	if regexp.MustCompile(`(?i)\b(ALTER|UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|CONCURRENTLY)\b`).MatchString(sql) {
		t.Error("the merged locations migration touches more than its own new table")
	}
}

// On an empty database and on one that holds places, the migration adds the
// empty table while another transaction holds the location table, which it
// leaves as it was. A second migrate, and the statement a second time, keep the
// merges that are recorded by then.
func TestLocationMergeMigrationLeavesTheLocationsAsTheyAre(t *testing.T) {
	for _, locationCount := range []int{0, 1000} {
		(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
			defer cancel()
			ApplyDbMigrationsUpTo(ctx, LocationMergeSchemaMigrationVersion()-1)
			// the rows, and the file that holds them, which a rewrite replaces
			locations := func() (state string) {
				Db(ctx, func(conn PgConn) {
					Raise(conn.QueryRow(ctx, `
						SELECT concat_ws(' ', COUNT(*), md5(string_agg(location::text, ',' ORDER BY location_id)), pg_relation_filenode('location'))
						FROM location
					`).Scan(&state))
				})
				return
			}
			mergeCount := func() (count int) {
				Db(ctx, func(conn PgConn) {
					Raise(conn.QueryRow(ctx, `SELECT COUNT(*) FROM location_merge`).Scan(&count))
				})
				return
			}
			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `
					INSERT INTO location (location_id, location_type, location_name, country_location_id, country_code, location_full_name)
					SELECT id, 'country', 'Synthetic ' || i, id, 'zz', 'Synthetic ' || i || ', zz'
					FROM (SELECT gen_random_uuid() AS id, i FROM generate_series(1, $1::int) AS i) AS synthetic
				`, locationCount))
			})
			before := locations()

			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `LOCK TABLE location IN ACCESS EXCLUSIVE MODE`))
				ApplyDbMigrationsUpTo(ctx, LocationMergeSchemaMigrationVersion())
			}, OptNoRetry())
			if got := locations(); got != before {
				t.Errorf("%d places: the migration changed the location table from %s to %s", locationCount, before, got)
			}
			if got := mergeCount(); got != 0 {
				t.Errorf("%d places: the new table has %d rows, want none", locationCount, got)
			}

			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `INSERT INTO location_merge (merged_id, location_id, merge_time) VALUES (gen_random_uuid(), gen_random_uuid(), now())`))
			})
			ApplyDbMigrationsUpTo(ctx, LocationMergeSchemaMigrationVersion())
			MaintenanceTx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, locationMergeSchemaSql))
			})
			if got := DbVersion(ctx); got != LocationMergeSchemaMigrationVersion() {
				t.Errorf("%d places: the database is at %d after a second migrate, want %d", locationCount, got, LocationMergeSchemaMigrationVersion())
			}
			if got := mergeCount(); got != 1 {
				t.Errorf("%d places: %d recorded merges after a second migrate, want 1", locationCount, got)
			}
			if got := locations(); got != before {
				t.Errorf("%d places: a second migrate changed the location table from %s to %s", locationCount, before, got)
			}
		})
	}
}
