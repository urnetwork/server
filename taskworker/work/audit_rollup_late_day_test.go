package work

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The rollup task writes a day it never wrote although the chain fell behind the
// reaper's floor, while the reaper's horizon still leaves the day's contracts
// whole. Before, the chain resumed at the floor, and a day whose runs had failed
// until then stayed without a row for good.
func TestTransferAuditRollupTaskWritesALateDay(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		server.Raise(model.SetContractHorizonControl(ctx, map[string]string{model.ContractHorizonControlFieldHorizonDays: "16"}))

		lateDay := model.TransferAuditRollupFirstDay(server.NowUtc()).Add(-24 * time.Hour)
		contractId, closeTime := server.NewId(), lateDay.Add(time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO transfer_contract (
					contract_id, source_network_id, source_id, destination_network_id, destination_id,
					transfer_byte_count, create_time, close_time
				)
				VALUES ($1, $1, $1, $1, $1, 1000, $2, $2)
				`,
				contractId, closeTime,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO contract_close (contract_id, close_time, party, used_transfer_byte_count) VALUES ($1, $2, 'destination', 700)`,
				contractId, closeTime,
			))
		})

		if _, err := RollupTransferAuditEvents(&RollupTransferAuditEventsArgs{MinTime: &lateDay}, clientSession); err != nil {
			t.Fatal(err)
		}
		var days int
		var byteCount int64
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
				SELECT count(*), COALESCE(sum(transfer_byte_count), 0)::bigint FROM audit_contract_event
				WHERE event_details = $1 AND $2 <= event_time AND event_time < $3
				`,
				model.AuditEventDetailsTransferRollup, lateDay, lateDay.Add(24*time.Hour),
			).Scan(&days, &byteCount))
		})
		if days != 1 || byteCount != 700 {
			t.Fatalf("the late day has %d rows and %d bytes, want one row of 700", days, byteCount)
		}
	})
}
