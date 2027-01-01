// The table of the keys that seal the contracts' user side, and the table of
// its switches (contract_user_key_schema.go).
package server

import (
	"testing"

	"github.com/urnetwork/connect"
)

// The keys' table is unlogged, with every index and part of it, so that no WAL
// record, standby or physical copy holds a key; nothing in it can refuse a row,
// since PostgreSQL would write the refused row, a key, into its log; and
// user_key keeps no statistics.
func TestContractUserKeyTableIsNeverLogged(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		version := ContractUserKeySchemaMigrationVersion()
		if version <= 0 || ContractUserCutSchemaMigrationVersion() != version+1 {
			t.Fatalf("the migrations are at %d and %d", version, ContractUserCutSchemaMigrationVersion())
		}
		ApplyDbMigrationsUpTo(ctx, version+1)
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `
			SELECT count(*) FROM pg_class
			WHERE oid = 'contract_user_key'::regclass AND relpersistence = 'u' AND relkind = 'r'
		`), int64(1))
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `
			SELECT count(*) FROM pg_index INNER JOIN pg_class ON pg_class.oid = pg_index.indexrelid
			WHERE pg_index.indrelid = 'contract_user_key'::regclass AND pg_class.relpersistence <> 'u'
		`), int64(0))
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `
			SELECT count(*) FROM pg_constraint WHERE conrelid = 'contract_user_key'::regclass AND contype NOT IN ('p', 'n')
		`), int64(0))
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `
			SELECT count(*) FROM pg_trigger WHERE tgrelid = 'contract_user_key'::regclass
		`), int64(0))
		connect.AssertEqual(t, testArchiveExec(ctx, `
			INSERT INTO contract_user_key (key_id, purpose, user_key, seal_start_time, seal_end_time, open_end_time)
			SELECT gen_random_uuid(), 1, decode(repeat(to_hex(16 + n), 32), 'hex'), now(), now(), now() FROM generate_series(1, 5) AS n
		`, `ANALYZE contract_user_key`), nil)
		statistics := func(column string) int64 {
			return testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM pg_stats WHERE tablename = 'contract_user_key' AND attname = $1`, column)
		}
		connect.AssertEqual(t, statistics("purpose"), int64(1))
		connect.AssertEqual(t, statistics("user_key"), int64(0))
		connect.AssertEqual(t, testArchiveExec(ctx, `TRUNCATE contract_user_key`), nil)
		// a second application of the same statements changes nothing
		connect.AssertEqual(t, testArchiveExec(ctx, contractUserKeySchemaSql, contractUserCutSchemaSql), nil)
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM contract_user_cut`), int64(0))
	})
}
