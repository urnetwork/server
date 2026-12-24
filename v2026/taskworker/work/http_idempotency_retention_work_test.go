package work

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// DB-backed: the run removes the durable idempotency records past their
// expiry and keeps a live one; Post schedules the next run after the settings'
// MoreInterval while records were left and after RunInterval otherwise; the
// startup schedule starts the chain after StartDelay.
func TestRemoveExpiredHttpIdempotencyRecordsChain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		settings := model.DefaultHttpIdempotencyRecordRetentionSettings()
		const runOnceKey = `["remove_expired_http_idempotency_records"]`

		expiredKey := sha256.Sum256([]byte("synthetic expired record"))
		liveKey := sha256.Sum256([]byte("synthetic live record"))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO http_idempotency_record (record_key, value, create_time, expire_time)
				VALUES
					($1, 'synthetic', clock_timestamp() AT TIME ZONE 'UTC' - interval '1 day', clock_timestamp() AT TIME ZONE 'UTC' - interval '1 minute'),
					($2, 'synthetic', clock_timestamp() AT TIME ZONE 'UTC', clock_timestamp() AT TIME ZONE 'UTC' + interval '1 day')
			`, expiredKey[:], liveKey[:]))
		})
		result, err := RemoveExpiredHttpIdempotencyRecords(&RemoveExpiredHttpIdempotencyRecordsArgs{}, clientSession)
		if err != nil || result.More || result.RemovedCount != 1 {
			t.Fatalf("the run = %+v, %v; want one record removed and caught up", result, err)
		}
		server.Db(ctx, func(conn server.PgConn) {
			var expired, kept int
			server.Raise(conn.QueryRow(ctx, `
				SELECT
					count(*) FILTER (WHERE expire_time <= clock_timestamp() AT TIME ZONE 'UTC'),
					count(*) FILTER (WHERE clock_timestamp() AT TIME ZONE 'UTC' < expire_time)
				FROM http_idempotency_record
			`).Scan(&expired, &kept))
			if expired != 0 || kept != 1 {
				t.Fatalf("the run left %d expired records and %d live ones, want 0 and 1", expired, kept)
			}
		})

		for _, more := range []bool{true, false} {
			before := server.NowUtc()
			server.Tx(ctx, func(tx server.PgTx) {
				err := RemoveExpiredHttpIdempotencyRecordsPost(
					&RemoveExpiredHttpIdempotencyRecordsArgs{},
					&RemoveExpiredHttpIdempotencyRecordsResult{More: more},
					clientSession,
					tx,
				)
				if err != nil {
					t.Fatal(err)
				}
				var args RemoveExpiredHttpIdempotencyRecordsArgs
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
			ScheduleRemoveExpiredHttpIdempotencyRecords(clientSession, tx)
			var args RemoveExpiredHttpIdempotencyRecordsArgs
			runAt := readIdentityRetentionPending(ctx, t, tx, runOnceKey, &args)
			if delay := runAt.Sub(before); delay < settings.StartDelay-10*time.Second || settings.StartDelay+10*time.Second < delay {
				t.Fatalf("the startup schedule runs %v out, want %v", delay, settings.StartDelay)
			}
		})
	})
}
