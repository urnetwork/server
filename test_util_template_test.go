package server

import (
	"context"
	"testing"
)

// What a database is made of beside its rows' values: its version, its catalog and the settings the server keeps for it.
type testPgDbShape struct {
	version  int
	catalog  string
	settings string
	records  int
}

func readTestPgDbShape(t testing.TB, ctx context.Context) *testPgDbShape {
	t.Helper()
	shape := &testPgDbShape{version: DbVersion(ctx)}
	Db(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `
			SELECT md5(string_agg(line, E'\n' ORDER BY line)) FROM (
				SELECT 'column ' || table_name || '.' || column_name || ' ' || data_type || ' ' || is_nullable || ' ' || coalesce(column_default, '') AS line
				FROM information_schema.columns WHERE table_schema = 'public'
				UNION ALL
				SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public'
				UNION ALL
				SELECT 'constraint ' || conrelid::regclass::text || ' ' || conname || ' ' || pg_get_constraintdef(oid)
				FROM pg_constraint WHERE connamespace = 'public'::regnamespace
				UNION ALL
				SELECT 'function ' || pg_get_functiondef(oid) FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND prokind = 'f'
				UNION ALL
				SELECT 'trigger ' || pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal
			) lines
		`).Scan(&shape.catalog))
		Raise(conn.QueryRow(ctx, `
			SELECT coalesce(string_agg(setrole::regrole::text || ' ' || array_to_string(setconfig, ','), ';' ORDER BY setrole), '')
			FROM pg_db_role_setting
			JOIN pg_database ON pg_database.oid = pg_db_role_setting.setdatabase
			WHERE pg_database.datname = current_database()
		`).Scan(&shape.settings))
		Raise(conn.QueryRow(ctx, `SELECT count(*) FROM migration_audit WHERE status = 'success'`).Scan(&shape.records))
	})
	return shape
}

// A test's database copied from the process's migrated one is the database the migrations make: the same version,
// migration records, catalog and settings. Two copies share nothing: what one test writes, the next does not find.
func TestTemplateDatabaseIsTheMigratedOne(t *testing.T) {
	t.Setenv("WARP_TEST_ENV_TEMPLATE_DATABASE", "0")
	var migrated *testPgDbShape
	DefaultTestEnv().Run(t, func(t testing.TB) { migrated = readTestPgDbShape(t, context.Background()) })
	if migrated == nil || migrated.version != len(migrations) || migrated.settings == "" || migrated.records < len(migrations) {
		t.Fatalf("CONTROL FAILED: the migrated database: %+v, of %d migrations", migrated, len(migrations))
	}

	t.Setenv("WARP_TEST_ENV_TEMPLATE_DATABASE", "1")
	for i := range 2 {
		DefaultTestEnv().Run(t, func(t testing.TB) {
			ctx := context.Background()
			if copied := readTestPgDbShape(t, ctx); *copied != *migrated {
				t.Errorf("copy %d: %+v, the migrated database %+v", i, copied, migrated)
			}
			Db(ctx, func(conn PgConn) {
				var left bool
				Raise(conn.QueryRow(ctx, `SELECT to_regclass('public.template_copy_probe') IS NOT NULL`).Scan(&left))
				if left {
					t.Errorf("copy %d holds what the test before it made", i)
				}
				RaisePgResult(conn.Exec(ctx, `CREATE TABLE template_copy_probe (value int)`))
			}, OptReadWrite())
		})
	}
}
