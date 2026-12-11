package work

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The hourly upload retention removes the feedback log upload rows past their
// 7 days, which nothing removed before, and keeps the newer ones; with log
// storage off it reaps no files. Its post schedules the next run an hour out.
func TestRemoveExpiredUploadsRemovesFeedbackLogUploadRowsPastSevenDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		// a MinIO configuration that names no feedback log bucket: log storage
		// is off, and no request is sent
		pop := server.Vault.PushSimpleResource("minio.yml", []byte("authority: minio.invalid:9000\nbucket: blob\naccess_key: access\nsecret_key: secret\n"))
		defer pop()
		upload := func(age time.Duration) server.Id {
			networkId := server.NewId()
			if _, allowed := model.CreateFeedbackLogUpload(ctx, model.CreateFeedbackLogUploadArgs{
				FeedbackId:  server.NewId(),
				NetworkId:   networkId,
				UserId:      server.NewId(),
				ContentType: "application/zip",
				Now:         now.Add(-age),
			}); !allowed {
				t.Fatalf("upload %s ago was rate limited", age)
			}
			return networkId
		}
		expired := upload(8 * 24 * time.Hour)
		kept := upload(6 * 24 * time.Hour)

		clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer clientSession.Cancel()
		args := &RemoveExpiredUploadsArgs{}
		result, err := RemoveExpiredUploads(args, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if result.FeedbackLogUploadRows != 1 || len(result.RemovedObjects) != 0 {
			t.Fatalf("result = %+v", result)
		}
		if len(model.GetFeedbackLogUploads(ctx, expired)) != 0 || len(model.GetFeedbackLogUploads(ctx, kept)) != 1 {
			t.Fatal("the run did not remove exactly the row past 7 days")
		}

		beforePost := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			if err := RemoveExpiredUploadsPost(args, result, clientSession, tx); err != nil {
				t.Fatal(err)
			}
		})
		var count int
		var runAt time.Time
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT count(*), coalesce(max(run_at), 'epoch') FROM pending_task WHERE function_name = $1`,
				task.NewTaskTarget(RemoveExpiredUploads).TargetFunctionName(),
			).Scan(&count, &runAt))
		})
		cadence := DefaultRemoveExpiredUploadsSettings().Cadence
		if count != 1 || runAt.Before(beforePost.Add(cadence).Add(-time.Second)) || server.NowUtc().Add(cadence).Before(runAt) {
			t.Fatalf("the post left %d runs at %s, want one %s after %s", count, runAt, cadence, beforePost)
		}
	})
}
