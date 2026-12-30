// A test's database is a copy of the template its process migrated, so every
// database test relies on a copy being what the migrations make. This compares
// the two.
package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// What the planner knows of each table, as ANALYZE left it. Without the two
// migration logs: they grow by enough rows that autovacuum may analyze them at
// any time.
const testPgStatisticsSql = `
	SELECT format('%s reltuples=%s relpages=%s', pg_class.oid::regclass, reltuples, relpages)
	FROM pg_class
	LEFT JOIN pg_index ON indexrelid = pg_class.oid
	WHERE
		relnamespace = 'public'::regnamespace AND
		coalesce(indrelid, pg_class.oid)::regclass::text NOT IN ('migration_audit', 'migration_catalog')
	UNION ALL
	SELECT 'column ' || pg_stats::text
	FROM pg_stats
	WHERE schemaname = 'public' AND tablename NOT IN ('migration_audit', 'migration_catalog')
	UNION ALL
	SELECT 'extended ' || pg_stats_ext::text
	FROM pg_stats_ext
	WHERE schemaname = 'public'
`

// Each query returns one text column. A line names its object, never an oid,
// since the two databases were migrated apart.
var testPgInventoryQueries = []struct {
	section string
	sql     string
}{
	{
		section: "database",
		sql: `
			SELECT to_jsonb(pg_database)::text
			FROM (
				SELECT
					datdba::regrole, encoding, datlocprovider, datistemplate, datallowconn, dathasloginevt,
					datconnlimit, dattablespace, datcollate, datctype, datlocale, daticurules, datcollversion, datacl
				FROM pg_database
				WHERE datname = current_database()
			) pg_database
		`,
	},
	{
		section: "role and database settings",
		sql: `
			SELECT format('role=%s %s', setrole::regrole, unnest(setconfig))
			FROM pg_db_role_setting
			WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database())
		`,
	},
	{
		section: "settings a new session starts with",
		sql: `
			SELECT format('%s=%s from %s', name, setting, source)
			FROM pg_settings
			WHERE source IN ('database', 'user', 'database user')
		`,
	},
	{
		section: "schema",
		sql: `
			SELECT format('%s owner=%s acl=%s', nspname, nspowner::regrole, nspacl)
			FROM pg_namespace
			WHERE nspname NOT LIKE 'pg\_%temp\_%'
		`,
	},
	{
		section: "extension",
		sql:     `SELECT format('%s %s %s %s', extname, extversion, extnamespace::regnamespace, extrelocatable) FROM pg_extension`,
	},
	{
		section: "relation",
		sql: `
			SELECT format(
				'%s kind=%s persistence=%s access=%s tablespace=%s owner=%s acl=%s options=%s toast=%s identity=%s security=%s,%s partition=%s %s by %s view=%s',
				pg_class.oid::regclass, relkind, relpersistence, amname, reltablespace, relowner::regrole, relacl, reloptions,
				(SELECT toast.reloptions FROM pg_class toast WHERE toast.oid = pg_class.reltoastrelid),
				relreplident, relrowsecurity, relforcerowsecurity,
				relispartition, pg_get_expr(relpartbound, pg_class.oid), pg_get_partkeydef(pg_class.oid),
				CASE WHEN relkind IN ('v', 'm') THEN pg_get_viewdef(pg_class.oid) END
			)
			FROM pg_class
			LEFT JOIN pg_am ON pg_am.oid = pg_class.relam
			WHERE relnamespace IN (SELECT oid FROM user_namespace)
		`,
	},
	{
		section: "column",
		sql: `
			SELECT format(
				'%s.%s %s type=%s null=%s default=%s identity=%s generated=%s collation=%s storage=%s compression=%s statistics=%s options=%s missing=%s acl=%s inherited=%s,%s',
				attrelid::regclass, attnum, attname, format_type(atttypid, atttypmod), NOT attnotnull,
				pg_get_expr(adbin, adrelid), attidentity, attgenerated,
				CASE WHEN attcollation <> 0 THEN attcollation::regcollation END,
				attstorage, attcompression, attstattarget, attoptions,
				CASE WHEN pg_get_expr(adbin, adrelid) = 'now()' AND atthasmissing THEN 'the time of its migration' ELSE attmissingval::text END,
				attacl, attislocal, attinhcount
			)
			FROM pg_attribute
			INNER JOIN pg_class ON pg_class.oid = attrelid
			LEFT JOIN pg_attrdef ON adrelid = attrelid AND adnum = attnum
			WHERE relnamespace IN (SELECT oid FROM user_namespace) AND 0 < attnum
		`,
	},
	{
		section: "constraint",
		sql: `
			SELECT format(
				'%s on %s,%s %s validated=%s enforced=%s local=%s,%s noinherit=%s parent=%s',
				conname, conrelid::regclass, contypid::regtype, pg_get_constraintdef(oid), convalidated, conenforced,
				conislocal, coninhcount, connoinherit,
				(SELECT format('%s on %s', parent.conname, parent.conrelid::regclass) FROM pg_constraint parent WHERE parent.oid = pg_constraint.conparentid)
			)
			FROM pg_constraint
			WHERE connamespace IN (SELECT oid FROM user_namespace)
		`,
	},
	{
		section: "index",
		sql: `
			SELECT format(
				'%s valid=%s ready=%s live=%s clustered=%s identity=%s immediate=%s',
				pg_get_indexdef(indexrelid), indisvalid, indisready, indislive, indisclustered, indisreplident, indimmediate
			)
			FROM pg_index
			INNER JOIN pg_class ON pg_class.oid = indexrelid
			WHERE relnamespace IN (SELECT oid FROM user_namespace)
		`,
	},
	{
		section: "inheritance",
		sql:     `SELECT format('%s of %s at %s detaching=%s', inhrelid::regclass, inhparent::regclass, inhseqno, inhdetachpending) FROM pg_inherits`,
	},
	{
		// an internal trigger's name holds an oid; its constraint is listed
		section: "trigger",
		sql: `
			SELECT format('%s enabled=%s', CASE WHEN tgisinternal THEN tgfoid::regproc::text || ' on ' || tgrelid::regclass ELSE pg_get_triggerdef(oid) END, tgenabled)
			FROM pg_trigger
		`,
	},
	{
		section: "rule",
		sql: `
			SELECT format('%s enabled=%s', pg_get_ruledef(pg_rewrite.oid), ev_enabled)
			FROM pg_rewrite
			INNER JOIN pg_class ON pg_class.oid = ev_class
			WHERE relnamespace IN (SELECT oid FROM user_namespace)
		`,
	},
	{
		section: "policy",
		sql:     `SELECT to_jsonb(pg_policies)::text FROM pg_policies`,
	},
	{
		section: "function",
		sql: `
			SELECT format(
				'%s kind=%s owner=%s acl=%s %s',
				oid::regprocedure, prokind, proowner::regrole, proacl,
				CASE WHEN prokind IN ('f', 'p') THEN pg_get_functiondef(oid) END
			)
			FROM pg_proc
			WHERE pronamespace IN (SELECT oid FROM user_namespace)
		`,
	},
	{
		section: "sequence",
		sql:     `SELECT to_jsonb(pg_sequences)::text FROM pg_sequences`,
	},
	{
		section: "type",
		sql: `
			SELECT format(
				'%s type=%s owner=%s acl=%s base=%s default=%s labels=%s',
				oid::regtype, typtype, typowner::regrole, typacl, format_type(nullif(typbasetype, 0), typtypmod), typdefault,
				(SELECT array_agg(enumlabel ORDER BY enumsortorder) FROM pg_enum WHERE enumtypid = pg_type.oid)
			)
			FROM pg_type
			WHERE typnamespace IN (SELECT oid FROM user_namespace)
		`,
	},
	{
		section: "extended statistics",
		sql:     `SELECT format('%s owner=%s target=%s', pg_get_statisticsobjdef(oid), stxowner::regrole, stxstattarget) FROM pg_statistic_ext`,
	},
	{
		section: "planner statistics",
		sql:     testPgStatisticsSql,
	},
	{
		section: "comment",
		sql: `
			SELECT format('%s: %s', pg_describe_object(classoid, objoid, objsubid), description)
			FROM pg_description
			WHERE 16384 <= objoid::bigint
		`,
	},
	{
		section: "default privilege",
		sql:     `SELECT format('%s %s %s %s', defaclrole::regrole, defaclnamespace::regnamespace, defaclobjtype, defaclacl) FROM pg_default_acl`,
	},
}

// The catalog of the database the pools reach, and every row of its tables.
// A time of the last day is written as recent: the two databases were migrated
// at different moments.
func testPgInventory(t testing.TB, ctx context.Context) []string {
	t.Helper()
	lines := []string{}
	// new sessions, which start with the settings the migrations left
	PgReset()
	MaintenanceDb(ctx, func(conn PgConn) {
		add := func(section string, sql string) {
			result, err := conn.Query(ctx, `
				WITH user_namespace AS (
					SELECT oid FROM pg_namespace
					WHERE nspname <> 'information_schema' AND nspname NOT LIKE 'pg\_%'
				)
			`+sql)
			WithPgResult(result, err, func() {
				for result.Next() {
					var line *string
					Raise(result.Scan(&line))
					if line == nil {
						t.Fatalf("the %s query returned a null line", section)
					}
					lines = append(lines, section+": "+*line)
				}
			})
		}
		for _, query := range testPgInventoryQueries {
			add(query.section, query.sql)
		}

		// the number of rows of every catalog, for objects of a kind no query
		// above lists; an autovacuum may write the planner statistics at any time
		catalogs := []string{}
		result, err := conn.Query(ctx, `
			SELECT relname
			FROM pg_class
			WHERE
				relnamespace = 'pg_catalog'::regnamespace AND relkind = 'r' AND NOT relisshared AND
				has_table_privilege(oid, 'SELECT') AND
				relname NOT IN ('pg_statistic', 'pg_statistic_ext_data')
		`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var catalog string
				Raise(result.Scan(&catalog))
				catalogs = append(catalogs, catalog)
			}
		})
		for _, catalog := range catalogs {
			add("rows of "+catalog, fmt.Sprintf(`SELECT count(*)::text FROM pg_catalog.%s`, catalog))
		}

		tableColumns := map[string][]string{}
		result, err = conn.Query(ctx, `
			SELECT
				format('%I.%I', nspname, relname),
				attname,
				atttypid IN ('timestamp'::regtype, 'timestamptz'::regtype)
			FROM pg_attribute
			INNER JOIN pg_class ON pg_class.oid = attrelid
			INNER JOIN pg_namespace ON pg_namespace.oid = relnamespace
			WHERE
				nspname <> 'information_schema' AND nspname NOT LIKE 'pg\_%' AND
				relkind = 'r' AND 0 < attnum AND NOT attisdropped
			ORDER BY attrelid, attnum
		`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var table string
				var column string
				var isTime bool
				Raise(result.Scan(&table, &column, &isTime))
				value := pgx.Identifier{column}.Sanitize()
				if isTime {
					value = fmt.Sprintf(`CASE WHEN %[1]s BETWEEN (now() AT TIME ZONE 'UTC' - interval '1 day') AND (now() AT TIME ZONE 'UTC') THEN 'recent' ELSE %[1]s::text END`, value)
				}
				tableColumns[table] = append(tableColumns[table], value)
			}
		})
		for table, columns := range tableColumns {
			add("row of "+table, fmt.Sprintf(`SELECT ROW(%s)::text FROM %s`, strings.Join(columns, ", "), table))
		}
	}, OptReadWrite())
	return lines
}

// The migrations analyze only an empty table, so their databases have no
// column statistics to compare. This template has a filled and analyzed table,
// and its copy must be planned with the same statistics.
func TestCopiedTestPgDbKeepsItsStatistics(t *testing.T) {
	(&TestEnv{}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), testPgDropBound)
		defer cancel()
		configuration := testPgDbAdminConfiguration(safePool.open().Config().ConnConfig)
		statistics := func(datname string, setupSql string) []string {
			databaseConfiguration := configuration.Copy()
			databaseConfiguration.Database = datname
			connection, err := pgx.ConnectConfig(ctx, databaseConfiguration)
			Raise(err)
			defer closePgConnection(ctx, connection)
			_, err = connection.Exec(ctx, setupSql)
			Raise(err)
			result, err := connection.Query(ctx, testPgStatisticsSql)
			Raise(err)
			lines, err := pgx.CollectRows(result, pgx.RowTo[string])
			Raise(err)
			return lines
		}

		var databases testPgDatabases
		defer databases.close(ctx)
		server := testPgServer{
			user: Vault.RequireSimpleResource(DefaultPgVaultResourceName).RequireString("user"),
		}
		var analyzed []string
		datname, _ := newTestPgDbName(testPgDbNamePrefix)
		databases.createMigrated(ctx, configuration, server, datname, func(template string) {
			analyzed = statistics(template, `
				CREATE TABLE analyzed (id bigint PRIMARY KEY, kind text) WITH (autovacuum_enabled = false);
				CREATE STATISTICS analyzed_id_kind ON id, kind FROM analyzed;
				INSERT INTO analyzed SELECT n, 'kind ' || n % 7 FROM generate_series(1, 5000) n;
				ANALYZE analyzed
			`)
		})
		copied := statistics(datname, "")

		// the table, its index, two columns and the extended statistics
		if len(analyzed) != 5 {
			t.Fatalf("the analyzed database has the statistics %q, want 5", analyzed)
		}
		if missing, added := testPgInventoryExcess(analyzed, copied), testPgInventoryExcess(copied, analyzed); 0 < len(missing)+len(added) {
			t.Fatalf("the copy lacks %q and adds %q", missing, added)
		}
	})
}

// The lines that left holds more often than right.
func testPgInventoryExcess(left []string, right []string) []string {
	counts := map[string]int{}
	for _, line := range right {
		counts[line] += 1
	}
	excess := []string{}
	for _, line := range left {
		if counts[line] == 0 {
			excess = append(excess, line)
		} else {
			counts[line] -= 1
		}
	}
	slices.Sort(excess)
	return excess
}

// A migration with an effect that a copied database lacks fails here: carry it
// over in testPgDatabases, as the role and database settings are. No migration
// may write to Redis, which each test's setup empties.
func TestCopiedTestPgDbEqualsMigrated(t *testing.T) {
	ctx := context.Background()
	for {
		key := currentTestPgTemplateKey()

		var migrated []string
		(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
			migrateTestPgDb(ctx)
			Redis(ctx, func(client RedisClient) {
				keys, err := client.DBSize(ctx).Result()
				Raise(err)
				if keys != 0 {
					t.Errorf("the migrations left %d redis keys", keys)
				}
			})
			migrated = testPgInventory(t, ctx)
		})
		var copied []string
		DefaultTestEnv().Run(t, func(t testing.TB) {
			copied = testPgInventory(t, ctx)
		})
		if key != currentTestPgTemplateKey() {
			// across midnight the two have the partitions of different days
			continue
		}

		if len(migrated) < 1000 {
			t.Fatalf("the inventory of a migrated database has only %d lines", len(migrated))
		}
		for _, line := range testPgInventoryExcess(migrated, copied) {
			t.Errorf("only in the migrated database: %s", line)
		}
		for _, line := range testPgInventoryExcess(copied, migrated) {
			t.Errorf("only in the copied database: %s", line)
		}
		return
	}
}

// A suite's hook has the template's migrations to itself, and one that leaves them out, or runs them twice, ends the
// process before a test runs on such a database.
func TestTestEnvGivesItsTemplatesMigrationsToTheHook(t *testing.T) {
	for name, check := range map[string]struct {
		around func(migrate func())
		steps  []string
		fails  bool
	}{
		"none":  {steps: []string{"migrate"}},
		"once":  {steps: []string{"before", "migrate", "after"}},
		"never": {around: func(func()) {}, fails: true},
		"twice": {around: func(migrate func()) { migrate(); migrate() }, steps: []string{"migrate", "migrate"}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			var steps []string
			if name == "once" {
				check.around = func(migrate func()) {
					steps = append(steps, "before")
					migrate()
					steps = append(steps, "after")
				}
			}
			failure := func() (failure any) {
				defer func() { failure = recover() }()
				(&TestEnv{AroundTemplateMigrations: check.around}).migrateTemplate(func() { steps = append(steps, "migrate") })
				return nil
			}()
			if !slices.Equal(steps, check.steps) || (failure != nil) != check.fails {
				t.Errorf("the hook's steps were %v and it ended with %v, not %v", steps, failure, check.steps)
			}
		})
	}
}
