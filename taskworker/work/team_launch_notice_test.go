// SPDX-License-Identifier: MPL-2.0

package work

import (
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Launch ends collection without any campaign running. The normal account
// expiry clears the single notice alone, leaving separate action retention.
func TestTeamLaunchNoticeHourlyClosure(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		id := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO account_preferences (network_id, product_updates, team_launch_notice_time)
				VALUES ($1, true, $2)
			`, id, server.NowUtc()))
		})
		model.RecordAccountActionAttempt(ctx, id, model.AccountActionTeamLaunchNotice)
		defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{
			Outbound: model.ReengagementOutboundConfig{TeamLaunchNotice: "launched"},
		})()
		client := session.NewLocalClientSession(ctx, "", nil)
		defer client.Cancel()
		if _, err := RemoveExpiredAuthCodes(&RemoveExpiredAuthCodesArgs{}, client); err != nil {
			t.Fatal(err)
		}
		var cleared bool
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `
				SELECT 1 FROM account_preferences
				WHERE network_id = $1 AND team_launch_notice_time IS NULL AND product_updates
			`, id)
			server.WithPgResult(rows, err, func() { cleared = rows.Next() })
		})
		if !cleared || model.CountAccountActionAttempts(ctx, id, model.AccountActionTeamLaunchNotice,
			server.NowUtc().Add(-model.AccountActionAttemptRetention), 1) != 1 {
			t.Fatal("hourly account cleanup kept a notice or changed other state")
		}
	})
}
