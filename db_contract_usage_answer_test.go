// The migrations of the settlement's answers (contract_usage_answer_schema.go)
// on filled tables, beside a release that knows neither.
package server

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The column is added empty and nullable: contracts closed before it keep every
// value, and the outcome write of a release that does not know it still
// passes, on both sides of the migration, and leaves no answer.
func TestContractUsageAnswerMigrationOnFilledTables(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		version := ContractUsageAnswerSchemaMigrationVersion()
		if version <= 0 || StMeasurementNetworksSchemaMigrationVersion() != version+1 {
			t.Fatalf("the migrations are at %d and %d", version, StMeasurementNetworksSchemaMigrationVersion())
		}
		ApplyDbMigrationsUpTo(ctx, version-1)
		closeTime := NowUtc().Add(-time.Hour).Truncate(time.Microsecond)
		closed := testContractIdAt(closeTime.Add(-time.Hour))
		testArchiveInsertContract(t, ctx, closed, "settled", &closeTime, testArchiveUsage(1024))
		open := func() Id {
			contractId := testContractIdAt(NowUtc())
			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `
					INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id, transfer_byte_count, usage_origin_is_source)
					VALUES ($1, $2, $3, $4, $5, 1024, true)
				`, contractId, NewId(), NewId(), NewId(), NewId()))
			})
			return contractId
		}
		// the outcome write as the release before this one sends it
		oldClose := func(contractId Id) {
			Tx(ctx, func(tx PgTx) {
				tag := RaisePgResult(tx.Exec(ctx, `
					UPDATE transfer_contract
					SET outcome = $2, close_time = clock_timestamp() AT TIME ZONE 'UTC', provider_usage = $3
					WHERE contract_id = $1 AND outcome IS NULL
				`, contractId, "settled", *testArchiveUsage(7)))
				connect.AssertEqual(t, tag.RowsAffected(), int64(1))
			})
		}
		before, across := open(), open()
		oldClose(before)
		rowOf := func(contractId Id) string {
			return testContractPartitionScalar[string](t, ctx, `SELECT (to_jsonb(contract) - 'usage_answer')::text FROM transfer_contract AS contract WHERE contract_id = $1`, contractId)
		}
		rows := map[Id]string{closed: rowOf(closed), before: rowOf(before), across: rowOf(across)}

		ApplyDbMigrationsUpTo(ctx, version+1)
		for contractId, row := range rows {
			connect.AssertEqual(t, rowOf(contractId), row)
		}
		oldClose(across)
		oldClose(open())
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM transfer_contract WHERE usage_answer IS NOT NULL`), int64(0))
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM transfer_contract WHERE outcome = 'settled'`), int64(4))
		connect.AssertEqual(t, testContractPartitionScalar[int64](t, ctx, `SELECT count(*) FROM st_measurement_networks`), int64(0))
		// one row at most
		if err := testArchiveExec(ctx, `INSERT INTO st_measurement_networks (singleton_id, network_ids, update_time) VALUES (2, '{}', now())`); err == nil {
			t.Fatal("a second set was accepted")
		}
	})
}
