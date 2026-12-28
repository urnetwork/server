package server

import (
	"slices"
	"strings"
	"testing"
)

// Pure: the side tables' migration is in the list, bounds its lock waits,
// creates only new tables, indexes and the capture function, and never a
// trigger: the triggers are the operator's alone, in one transaction with the
// state row.
func TestContractHotCloseMigrationShape(t *testing.T) {
	version := ContractHotCloseMigrationVersion()
	if !(0 < version && version <= MigrationCount()) {
		t.Fatalf("the side tables' migration is at version %d of %d", version, MigrationCount())
	}
	sql := contractHotCloseSchemaSql
	if !strings.HasPrefix(strings.TrimSpace(sql), "SET LOCAL lock_timeout = '5s';") {
		t.Fatal("the migration does not bound its lock waits")
	}
	if strings.Contains(sql, "CREATE TRIGGER") {
		t.Fatal("the migration creates a trigger")
	}
	for _, statement := range []string{"DROP ", "ALTER TABLE", "UPDATE transfer_contract", "TRUNCATE", "CONCURRENTLY"} {
		if strings.Contains(sql, statement) {
			t.Fatalf("the migration runs %q", statement)
		}
	}
	for _, table := range []string{"contract_open_set", "contract_close_set", "contract_close_set_default", "contract_close_unstamped", "contract_hot_close_state"} {
		if !strings.Contains(sql, "CREATE TABLE IF NOT EXISTS "+table+" ") && !strings.Contains(sql, "CREATE TABLE IF NOT EXISTS "+table+"\n") {
			t.Fatalf("the migration does not create %s only when absent", table)
		}
	}
	for _, trigger := range []string{ContractHotCloseInsertTriggerSql, ContractHotCloseUpdateTriggerSql, ContractHotCloseDeleteTriggerSql} {
		if strings.Count(ContractHotCloseOperatorSql, trigger) != 1 {
			t.Fatalf("the operator's statements do not create %q once", trigger)
		}
	}
	if !strings.Contains(ContractHotCloseOperatorSql, "INSERT INTO contract_hot_close_state") ||
		!strings.Contains(ContractHotCloseOperatorSql, "+ interval '15 minutes'") ||
		strings.Contains(ContractHotCloseOperatorSql, "open_set_complete_time") {
		t.Fatalf("the operator's statements do not write a state row with the close set's 15-minute margin and an incomplete open set: %q", ContractHotCloseOperatorSql)
	}
	if !strings.HasPrefix(ContractHotCloseRollbackStateSql, "DELETE FROM contract_hot_close_state") ||
		strings.Count(ContractHotCloseRollbackTriggersSql, "DROP TRIGGER IF EXISTS") != 3 {
		t.Fatal("the rollback does not delete the state row and drop the three triggers")
	}
}

// The side tables' indexes and the operator's triggers render on a migrated
// database exactly as the published definitions the monitor pins, and the
// close set is a RANGE (close_time) parent with its DEFAULT partition. A
// database built by migrations has no trigger until the operator's step.
func TestContractHotCloseCatalogRendersAsPublished(t *testing.T) {
	env := DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		rendered := func(sql string, args ...any) []string {
			values := []string{}
			Db(ctx, func(conn PgConn) {
				result, err := conn.Query(ctx, sql, args...)
				WithPgResult(result, err, func() {
					for result.Next() {
						var value string
						Raise(result.Scan(&value))
						values = append(values, value)
					}
				})
			})
			return values
		}
		triggers := func() []string {
			return rendered(`
				SELECT pg_get_triggerdef(oid) FROM pg_trigger
				WHERE tgrelid = 'public.transfer_contract'::regclass AND tgname LIKE 'transfer_contract_hot_close_%' AND NOT tgisinternal
				ORDER BY tgname
			`)
		}
		if got := triggers(); len(got) != 0 {
			t.Fatalf("a migrated database has the operator's triggers: %v", got)
		}
		for _, index := range ContractHotCloseIndexDefinitions {
			got := rendered(`SELECT pg_get_indexdef(to_regclass('public.' || $1))`, index.Name)
			if !slices.Equal(got, []string{index.Definition}) {
				t.Errorf("%s renders %v, published %q", index.Name, got, index.Definition)
			}
		}
		if got := rendered(`SELECT pg_get_partkeydef('public.contract_close_set'::regclass)`); !slices.Equal(got, []string{"RANGE (close_time)"}) {
			t.Errorf("contract_close_set is partitioned by %v", got)
		}
		if got := rendered(`SELECT pg_get_expr(relpartbound, oid) FROM pg_class WHERE oid = 'public.contract_close_set_default'::regclass`); !slices.Equal(got, []string{"DEFAULT"}) {
			t.Errorf("contract_close_set_default bounds %v", got)
		}

		Db(ctx, func(conn PgConn) {
			RaisePgResult(conn.Exec(ctx, ContractHotCloseOperatorSql))
		})
		want := []string{}
		for _, name := range []string{ContractHotCloseDeleteTriggerName, ContractHotCloseInsertTriggerName, ContractHotCloseUpdateTriggerName} {
			want = append(want, ContractHotCloseTriggerDefinitions[name])
		}
		if got := triggers(); !slices.Equal(got, want) {
			t.Fatalf("the operator's triggers render\n %q\npublished\n %q", got, want)
		}
	})
}
