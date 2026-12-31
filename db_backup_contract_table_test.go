// The rule that finds the tables that hold contracts, for the database backups
// (backup_contract_table_schema.go), against the whole migrated schema.
package server

import (
	"maps"
	"slices"
	"testing"

	"github.com/urnetwork/connect"
)

// The tables whose name or columns speak of contracts, escrows, sweeps or
// streams and that hold no contract, each with what it holds instead. A new
// table that this test names is either one the rule should find, or belongs
// here with its reason.
var backupContractTableReviewed = map[string]string{
	"account_payment":                      "a payment's totals; min_sweep_time is a time",
	"account_payment_bonus":                "a payment's totals; latest_contract_close_time is a time",
	"contract_hot_close_state":             "one row: whether the side tables of a close are in use",
	"contract_origin_linger_state":         "one row: whether the return list is complete",
	"contract_user_cut":                    "one row: the switches that keep a user out of a record",
	"contract_user_key":                    "keys, in no backup at all: PostgreSQL does not log the table",
	"crypto_address_sweep":                 "coin receivers",
	"crypto_address_sweep_position":        "coin receivers",
	"network_client":                       "a client; contract_time is when it last opened a contract, without the contract or its other party",
	"payin_sweep_event":                    "coin receivers",
	"payin_sweep_state":                    "coin receivers",
	"solana_receiver_sweep_cursor":         "coin receivers",
	"st_ledger_v2_epoch_rows":              "an epoch's totals; extender_contracts is a count",
	"provider_transfer_hour":               "a provider's hourly totals; contract_count is a count",
	"provider_zero_carry":                  "a provider's totals; contract_count is a count",
	"provider_work_authority":              "an epoch's approval, no contract",
	"provider_work_owner":                  "a provider's key registration",
	"provider_work_request":                "a request for a provider's cut, no contract",
	"provider_work_session_event":          "a client's connections",
	"provider_work_session_head":           "a client's connections",
	"provider_work_session_receipt":        "a client's connections",
	"redis_contract_admission_policy":      "one row of policy",
	"transfer_balance_net_escrow_revision": "a balance's revision",
	"transfer_balance_net_escrow_snapshot": "a balance's reserved bytes",
}

func readBackupContractTables(t testing.TB) (tables map[string]bool) {
	t.Helper()
	ctx := t.Context()
	tables = map[string]bool{}
	MaintenanceDb(ctx, func(conn PgConn) {
		clear(tables)
		result, err := conn.Query(ctx, `SELECT schema_name, table_name FROM backup_contract_table`)
		WithPgResult(result, err, func() {
			for result.Next() {
				var schema, table string
				Raise(result.Scan(&schema, &table))
				if schema != "public" {
					table = schema + "." + table
				}
				if tables[table] {
					t.Errorf("%s is listed twice", table)
				}
				tables[table] = true
			}
		})
	})
	return
}

// Every table of the schema that could hold a contract is found by the rule or
// reviewed: one that is neither would put contracts into the file that should
// hold none. The tables every contract writes are found.
func TestBackupContractTablesCoverTheSchema(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		found := readBackupContractTables(t)
		for _, table := range []string{
			"transfer_contract", "contract_close", "contract_close_report", "contract_close_report_evidence", "contract_extender",
			"contract_participant", "contract_origin_linger", "contract_open_set", "contract_close_set", "contract_close_unstamped",
			"transfer_escrow", "transfer_escrow_sweep", "transfer_debit_journal", "st_provider_usage_archive", "provider_transfer_unresolved",
			"provider_work_reservation_original", "provider_work_open_original", "provider_work_outcome_original", "provider_work_cut", "provider_work_window",
		} {
			if !found[table] {
				t.Errorf("the rule does not find %s", table)
			}
		}
		suspects := map[string]bool{}
		MaintenanceDb(ctx, func(conn PgConn) {
			clear(suspects)
			result, err := conn.Query(ctx, `
				SELECT DISTINCT relation.relname::text
				FROM pg_class AS relation
				INNER JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
				INNER JOIN pg_attribute AS field ON field.attrelid = relation.oid AND 0 < field.attnum AND NOT field.attisdropped
				WHERE namespace.nspname = 'public' AND relation.relkind IN ('r', 'p') AND NOT relation.relispartition
					AND (relation.relname || ' ' || field.attname) ~ 'contract|escrow|sweep|stream_id|close_report|provider_work'
			`)
			WithPgResult(result, err, func() {
				for result.Next() {
					var table string
					Raise(result.Scan(&table))
					suspects[table] = true
				}
			})
		})
		for _, table := range slices.Sorted(maps.Keys(suspects)) {
			if !found[table] && backupContractTableReviewed[table] == "" {
				t.Errorf("%s may hold contracts: let the rule find it, or say in backupContractTableReviewed what it holds", table)
			}
		}
		for table := range backupContractTableReviewed {
			if found[table] {
				t.Errorf("%s is reviewed as holding no contract, and the rule finds it", table)
			}
		}
	})
}

// The rule follows the schema by itself: a new table that names a contract is
// found, in any schema, partitioned or not, a detached partition too; an
// attached partition counts with its parent, and an unlogged table is in no
// backup.
func TestBackupContractTablesFollowNewTables(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		before := readBackupContractTables(t)
		connect.AssertEqual(t, testArchiveExec(ctx,
			`CREATE SCHEMA backup_test_schema`,
			`CREATE TABLE backup_test_schema.kept_aside (origin_contract_id uuid NOT NULL)`,
			`CREATE TABLE backup_test_plain (contract_id uuid NOT NULL)`,
			`CREATE TABLE backup_test_ids (contract_ids uuid[] NOT NULL)`,
			`CREATE TABLE backup_test_count (contract_count bigint NOT NULL)`,
			`CREATE UNLOGGED TABLE backup_test_unlogged (contract_id uuid NOT NULL)`,
			`CREATE TABLE backup_test_parted (contract_id uuid NOT NULL) PARTITION BY RANGE (contract_id)`,
			`CREATE TABLE backup_test_parted_attached PARTITION OF backup_test_parted DEFAULT`,
			`CREATE TABLE backup_test_detached PARTITION OF backup_test_parted FOR VALUES FROM ('00000000-0000-0000-0000-000000000000') TO ('00000000-0000-0000-0000-0000000000ff')`,
			`ALTER TABLE backup_test_parted DETACH PARTITION backup_test_detached`,
		), nil)
		added := map[string]bool{}
		for table := range readBackupContractTables(t) {
			if !before[table] {
				added[table] = true
			}
		}
		connect.AssertEqual(t, added, map[string]bool{
			"backup_test_schema.kept_aside": true,
			"backup_test_plain":             true,
			"backup_test_ids":               true,
			"backup_test_parted":            true,
			"backup_test_detached":          true,
		})
	})
}

// The kept file is a database of its own: without the contracts' file its
// foreign keys still hold. A key from a table in the kept file to one whose
// rows are in the contracts' file would refuse to be made in a restore.
func TestBackupContractTablesAreNamedByNoForeignKeyOfAnotherTable(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		found := readBackupContractTables(t)
		if len(found) == 0 {
			t.Fatal("the rule finds no table")
		}
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT key.conname::text, key.conrelid::regclass::text, key.confrelid::regclass::text
				FROM pg_constraint AS key
				INNER JOIN pg_class AS relation ON relation.oid = key.conrelid AND NOT relation.relispartition
				WHERE key.contype = 'f'
			`)
			WithPgResult(result, err, func() {
				for result.Next() {
					var name, from, to string
					Raise(result.Scan(&name, &from, &to))
					if found[to] && !found[from] {
						t.Errorf("%s: %s is in the kept file and names %s, whose rows are not", name, from, to)
					}
				}
			})
		})
	})
}
