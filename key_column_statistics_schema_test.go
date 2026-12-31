// The key columns' statistics migration (key_column_statistics_schema.go), read
// back from the database.
package server

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"
)

// The two tables and their key columns, each with a statement that adds the
// synthetic row $1 with the value $2.
var keyColumnStatisticsTestColumns = []struct {
	table, column, insert string
}{
	{"verify_egress_epoch_key", "egress_key",
		`INSERT INTO verify_egress_epoch_key (key_window, egress_key, start_time, expire_time) VALUES ('synthetic' || $1::int, $2, now(), now())`},
	{"extender_release_epoch_key", "epoch_key",
		`INSERT INTO extender_release_epoch_key (epoch, epoch_key, expire_time) VALUES ($1::int, $2, now())`},
}

// A synthetic value of a key column: 32 equal bytes, told apart by the row.
func keyColumnStatisticsTestKey(row int) []byte {
	return bytes.Repeat([]byte{byte(0xa0 + row)}, 32)
}

func addKeyColumnStatisticsTestRows(ctx context.Context, firstRow int, endRow int) {
	Tx(ctx, func(tx PgTx) {
		for _, c := range keyColumnStatisticsTestColumns {
			for row := firstRow; row < endRow; row++ {
				RaisePgResult(tx.Exec(ctx, c.insert, row, keyColumnStatisticsTestKey(row)))
			}
		}
	})
}

func analyzeKeyColumnStatisticsTestTables(ctx context.Context) {
	MaintenanceDb(ctx, func(conn PgConn) {
		for _, c := range keyColumnStatisticsTestColumns {
			RaisePgResult(conn.Exec(ctx, fmt.Sprintf(`ANALYZE %s`, c.table)))
		}
	}, OptReadWrite(), OptNoRetry())
}

// The statistics rows of the key column, and those of the table's other columns.
func readKeyColumnStatistics(ctx context.Context, table string, column string) (rows int, others int) {
	Db(ctx, func(conn PgConn) {
		Raise(conn.QueryRow(ctx, `
			SELECT COUNT(*) FILTER (WHERE attname = $2), COUNT(*) FILTER (WHERE attname <> $2)
			FROM pg_stats WHERE schemaname = 'public' AND tablename = $1
		`, table, column).Scan(&rows, &others))
	})
	return
}

// The migration removes the key columns' statistics rows, and an ANALYZE after
// it adds none while the other columns keep theirs. It goes through while a
// transaction holds writes on both tables.
func TestKeyColumnStatisticsMigrationKeepsNoStatistics(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		version := KeyColumnStatisticsMigrationVersion()
		if version == 0 {
			t.Fatal("the key columns' statistics migration is not in the list")
		}
		ApplyDbMigrationsUpTo(ctx, version-1)
		addKeyColumnStatisticsTestRows(ctx, 0, 3)
		analyzeKeyColumnStatisticsTestTables(ctx)
		for _, c := range keyColumnStatisticsTestColumns {
			if rows, _ := readKeyColumnStatistics(ctx, c.table, c.column); rows != 1 {
				t.Fatalf("%s.%s has %d statistics rows before the migration, the test needs 1", c.table, c.column, rows)
			}
		}

		Tx(ctx, func(tx PgTx) {
			for _, c := range keyColumnStatisticsTestColumns {
				RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET expire_time = now()`, c.table)))
			}
			ApplyDbMigrationsUpTo(ctx, version)
		}, OptNoRetry())
		for _, c := range keyColumnStatisticsTestColumns {
			if rows, _ := readKeyColumnStatistics(ctx, c.table, c.column); rows != 0 {
				t.Errorf("%s.%s has %d statistics rows after the migration, want none", c.table, c.column, rows)
			}
		}

		addKeyColumnStatisticsTestRows(ctx, 3, 6)
		analyzeKeyColumnStatisticsTestTables(ctx)
		for _, c := range keyColumnStatisticsTestColumns {
			rows, others := readKeyColumnStatistics(ctx, c.table, c.column)
			if rows != 0 {
				t.Errorf("%s.%s has %d statistics rows after an ANALYZE, want none", c.table, c.column, rows)
			}
			if others == 0 {
				t.Errorf("%s has no statistics at all: the ANALYZE did not run", c.table)
			}
		}
	})
}

// At the head, no unlogged table keeps statistics of a bytea column: its target
// is zero, and neither a statistics object nor an index expression reads it.
func TestUnloggedTableKeyColumnsKeepNoStatistics(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		seen := map[string]bool{}
		Db(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT relation.relname::text, attribute.attname::text,
				       coalesce(attribute.attstattarget::int, -1),
				       EXISTS (
				           SELECT 1 FROM pg_depend dependency
				           JOIN pg_statistic_ext statistic ON statistic.oid = dependency.objid
				           WHERE dependency.classid = 'pg_statistic_ext'::regclass
				             AND dependency.refclassid = 'pg_class'::regclass
				             AND dependency.refobjid = relation.oid
				             AND dependency.refobjsubid = attribute.attnum
				       ),
				       EXISTS (
				           SELECT 1 FROM pg_index index
				           JOIN pg_depend dependency ON dependency.objid = index.indexrelid
				           WHERE index.indrelid = relation.oid AND index.indexprs IS NOT NULL
				             AND dependency.classid = 'pg_class'::regclass
				             AND dependency.refclassid = 'pg_class'::regclass
				             AND dependency.refobjid = relation.oid
				             AND dependency.refobjsubid = attribute.attnum
				       )
				FROM pg_class relation
				JOIN pg_attribute attribute ON attribute.attrelid = relation.oid
				WHERE relation.relnamespace = 'public'::regnamespace
				  AND relation.relkind = 'r' AND relation.relpersistence = 'u'
				  AND 0 < attribute.attnum AND NOT attribute.attisdropped
				  AND attribute.atttypid = 'bytea'::regtype
			`)
			WithPgResult(result, err, func() {
				for result.Next() {
					var table, column string
					var target int
					var statisticsObject, indexExpression bool
					Raise(result.Scan(&table, &column, &target, &statisticsObject, &indexExpression))
					seen[table+"."+column] = true
					if target != 0 {
						t.Errorf("%s.%s has the statistics target %d, want 0", table, column, target)
					}
					if statisticsObject || indexExpression {
						t.Errorf("%s.%s is read by a statistics object (%t) or an index expression (%t)", table, column, statisticsObject, indexExpression)
					}
				}
			})
		})
		for _, c := range keyColumnStatisticsTestColumns {
			if !seen[c.table+"."+c.column] {
				t.Errorf("%s.%s is not a bytea column of an unlogged table", c.table, c.column)
			}
		}
	})
}
