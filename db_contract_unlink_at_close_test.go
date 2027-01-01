// The return list's own columns and its capture (contract_unlink_at_close_schema.go)
// on filled tables, beside a release that knows neither.
package server

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// Rows captured before the migration stay as they are, without networks; rows
// captured after it hold them, whether the write that closed the contract kept
// the names, as a running release's does, or took them out in the same
// statement; and a later write on a row without names captures nothing.
func TestContractOriginLingerCapturesTheNamesACloseRemoves(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		version := ContractOriginLingerNamesSchemaMigrationVersion()
		ApplyDbMigrationsUpTo(ctx, version-1)
		type parties struct{ source, sourceNetwork, destination, destinationNetwork, payer Id }
		open := func() (contractId Id, p parties) {
			contractId, p = testContractIdAt(NowUtc()), parties{NewId(), NewId(), NewId(), NewId(), Id{}}
			p.payer = p.sourceNetwork
			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `
					INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id, payer_network_id, transfer_byte_count, usage_origin_is_source, create_time)
					VALUES ($1, $2, $3, $4, $5, $6, 1024, true, $7)
				`, contractId, p.sourceNetwork, p.source, p.destinationNetwork, p.destination, p.payer, NowUtc()))
			})
			return
		}
		closeContract := func(contractId Id, unlinks string) {
			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `
					UPDATE transfer_contract SET outcome = 'settled', close_time = clock_timestamp() AT TIME ZONE 'UTC', provider_usage = $2`+unlinks+` WHERE contract_id = $1
				`, contractId, *testArchiveUsage(7)))
			})
		}
		type row struct{ source, destination, sourceNetwork, destinationNetwork, payer *Id }
		listed := func(contractId Id) (rows []row) {
			Db(ctx, func(conn PgConn) {
				result, err := conn.Query(ctx, `SELECT source_id, destination_id, source_network_id, destination_network_id, payer_network_id FROM contract_origin_linger WHERE contract_id = $1`, contractId)
				WithPgResult(result, err, func() {
					for result.Next() {
						var r row
						Raise(result.Scan(&r.source, &r.destination, &r.sourceNetwork, &r.destinationNetwork, &r.payer))
						rows = append(rows, r)
					}
				})
			})
			return
		}
		before, _ := open()
		closeContract(before, "")
		across, acrossParties := open()

		ApplyDbMigrationsUpTo(ctx, version)
		if rows := listed(before); len(rows) != 1 || rows[0].sourceNetwork != nil || rows[0].destinationNetwork != nil || rows[0].payer != nil {
			t.Fatalf("a row from before the migration: %+v", rows)
		}
		const unlinks = `, source_id = '00000000-0000-0000-0000-000000000000', source_network_id = '00000000-0000-0000-0000-000000000000', payer_network_id = '00000000-0000-0000-0000-000000000000'`
		unlinked, unlinkedParties := open()
		closeContract(across, "")
		closeContract(unlinked, unlinks)
		for contractId, p := range map[Id]parties{across: acrossParties, unlinked: unlinkedParties} {
			rows := listed(contractId)
			connect.AssertEqual(t, len(rows), 1)
			connect.AssertEqual(t, []Id{*rows[0].source, *rows[0].sourceNetwork, *rows[0].destination, *rows[0].destinationNetwork, *rows[0].payer},
				[]Id{p.source, p.sourceNetwork, p.destination, p.destinationNetwork, p.payer})
		}
		// a later write on the closed rows: the deadline moves on the named one
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET expiration_time = $2 WHERE contract_id = ANY($1)`, []Id{across, unlinked}, NowUtc().Add(30*time.Minute)))
		})
		connect.AssertEqual(t, len(listed(across)), 1)
		if rows := listed(unlinked); len(rows) != 1 || *rows[0].source != unlinkedParties.source {
			t.Fatalf("a write on a row without names: %+v", rows)
		}
		// a contract that nobody paid for has no payer in the list either
		unpaid, _ := open()
		Tx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET payer_network_id = NULL WHERE contract_id = $1`, unpaid))
		})
		closeContract(unpaid, "")
		if rows := listed(unpaid); len(rows) != 1 || rows[0].sourceNetwork == nil || rows[0].payer != nil {
			t.Fatalf("an unpaid contract: %+v", rows)
		}
	})
}
