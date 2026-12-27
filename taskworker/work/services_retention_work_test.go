package work

import (
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// DB-backed: the run removes a lead past its 12 months and keeps one of 11; Post
// schedules the next run after the settings' MoreInterval while requests were left
// and a day later otherwise; the startup schedule starts the chain after
// StartDelay.
func TestRemoveExpiredServicesRequestsChain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		settings := model.DefaultServicesRetentionSettings()
		if settings.RunInterval != 24*time.Hour {
			t.Fatalf("the retention runs every %v, want daily", settings.RunInterval)
		}
		const runOnceKey = `["remove_expired_services_requests"]`

		now := server.NowUtc()
		keptId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO services_lead (lead_id, create_time, name, email, company, monthly_active_users, monthly_data_budget_byte_count, message)
				VALUES
					($1, $2, 'Ada Lovelace', 'ada@example.com', 'Analytical Engines', 1, 0, ''),
					($3, $4, 'Ada Lovelace', 'ada@example.com', 'Analytical Engines', 1, 0, '')
			`, server.NewId(), now.AddDate(0, -12, -1), keptId, now.AddDate(0, -11, 0)))
		})
		result, err := RemoveExpiredServicesRequests(&RemoveExpiredServicesRequestsArgs{}, clientSession)
		if err != nil || result.More || result.LeadCount != 1 || result.InquiryCount != 0 {
			t.Fatalf("the run = %+v, %v; want one lead removed and caught up", result, err)
		}
		server.Db(ctx, func(conn server.PgConn) {
			var count, kept int
			server.Raise(conn.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE lead_id = $1) FROM services_lead`, keptId).Scan(&count, &kept))
			if count != 1 || kept != 1 {
				t.Fatalf("the run left %d leads, %d of them the one of 11 months", count, kept)
			}
		})

		for _, more := range []bool{true, false} {
			before := server.NowUtc()
			server.Tx(ctx, func(tx server.PgTx) {
				err := RemoveExpiredServicesRequestsPost(
					&RemoveExpiredServicesRequestsArgs{},
					&RemoveExpiredServicesRequestsResult{More: more},
					clientSession,
					tx,
				)
				if err != nil {
					t.Fatal(err)
				}
				var args RemoveExpiredServicesRequestsArgs
				runAt := readIdentityRetentionPending(ctx, t, tx, runOnceKey, &args)
				wantDelay := settings.RunInterval
				if more {
					wantDelay = settings.MoreInterval
				}
				if delay := runAt.Sub(before); delay < wantDelay-10*time.Second || wantDelay+10*time.Second < delay {
					t.Fatalf("Post with more=%t scheduled %v out, want %v", more, delay, wantDelay)
				}
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, runOnceKey))
			})
		}

		before := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleRemoveExpiredServicesRequests(clientSession, tx)
			var args RemoveExpiredServicesRequestsArgs
			runAt := readIdentityRetentionPending(ctx, t, tx, runOnceKey, &args)
			if delay := runAt.Sub(before); delay < settings.StartDelay-10*time.Second || settings.StartDelay+10*time.Second < delay {
				t.Fatalf("the startup schedule runs %v out, want %v", delay, settings.StartDelay)
			}
		})
	})
}
