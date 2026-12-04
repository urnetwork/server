// tls-3's roll-up chain on a private database (TLS-M5-12): scheduled only in a
// binary that links MG5, and each run rolling up and dropping the hours past
// 24 h, keeping a held one, and sweeping the days past 13 months.
package work

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// How many runs of the chain wait in the queue.
func tlsConnectionRollupPendingCount(ctx context.Context) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT count(*) FROM pending_task WHERE run_once_key = $1`,
			task.RunOnce("tls_connection_rollup").String(),
		).Scan(&count))
	})
	return
}

// The chain is queued once, however often the schedule runs, and not at all in
// a binary that does not link MG5.
func TestTlsConnectionRollupScheduledOnlyWithMg5(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()
		for range 2 {
			server.Tx(ctx, func(tx server.PgTx) {
				ScheduleTlsConnectionRollup(clientSession, tx)
			})
		}
		want := 0
		if server.SidecarMg5Linked() {
			want = 1
		}
		if count := tlsConnectionRollupPendingCount(ctx); count != want {
			t.Fatalf("%d runs queued, want %d", count, want)
		}
		// a run without the group touches nothing and asks for no rerun
		if !server.SidecarMg5Linked() {
			result, err := TlsConnectionRollup(&TlsConnectionRollupArgs{}, clientSession)
			if err != nil || len(result.RolledUp) != 0 || result.More {
				t.Fatalf("a run without MG5: %+v, %v", result, err)
			}
		}
	})
}

// A record of network ending at endTime, from a synthetic visitor hash.
func tlsConnectionRollupTestRecord(networkId server.Id, host string, endTime time.Time) *model.TlsConnectionRecord {
	return &model.TlsConnectionRecord{
		ConnectionId: server.NewId(),
		NetworkId:    networkId,
		Host:         host,
		StartTime:    endTime.Add(-time.Minute),
		EndTime:      endTime,
		ByteCount:    1000,
		VisitorHash:  []byte("fedcba9876543210"),
	}
}

// A run drops the hour that ended more than 23 h ago, which a network holds no
// hold on, with its counts landing in the day, keeps the hour a live hold
// covers, and warns of it; the newer hour waits its turn. The day past 13
// months goes.
func TestTlsConnectionRollupRetiresHoursAndSweepsDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := context.Background()
		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()
		now := server.NowUtc()
		oldHour := server.PartitionGranularityHourly.RangeStart(now.Add(-26 * time.Hour))
		heldHour := oldHour.Add(time.Hour)
		newHour := server.PartitionGranularityHourly.RangeStart(now.Add(-2 * time.Hour))
		networkId := server.NewId()
		heldNetworkId := server.NewId()
		write := func(records ...*model.TlsConnectionRecord) {
			result, err := model.Testing_WriteTlsConnectionRecordsAt(ctx, records, records[0].EndTime.Add(time.Minute))
			if err != nil || result.WrittenCount != len(records) {
				t.Fatalf("write %+v, %v", result, err)
			}
		}
		write(tlsConnectionRollupTestRecord(networkId, "@", oldHour.Add(5*time.Minute)), tlsConnectionRollupTestRecord(networkId, "@", oldHour.Add(6*time.Minute)))
		write(tlsConnectionRollupTestRecord(heldNetworkId, "www", heldHour.Add(5*time.Minute)))
		write(tlsConnectionRollupTestRecord(networkId, "@", newHour.Add(5*time.Minute)))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO abuse_legal_hold (network_id, case_id, part, kind, scope, place_time, expire_time)
				VALUES ($1, $2, 0, 'preserve_2703f', '"network"', $3, $4)
				`,
				heldNetworkId,
				server.NewId(),
				heldHour.Add(30*time.Minute),
				now.AddDate(0, 3, 0),
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO tls_connection_day (network_id, host, day, connection_count, byte_count) VALUES ($1, '@', $2, 9, 9)`,
				networkId,
				server.PartitionGranularityDaily.RangeStart(now).AddDate(0, -14, 0),
			))
		})

		result, err := TlsConnectionRollup(&TlsConnectionRollupArgs{}, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		oldLeaf := "tls_connection_record_h" + oldHour.Format("2006010215")
		heldLeaf := "tls_connection_record_h" + heldHour.Format("2006010215")
		if !slices.Contains(result.RolledUp, oldLeaf) || slices.Contains(result.RolledUp, heldLeaf) {
			t.Fatalf("rolled up %v", result.RolledUp)
		}
		if _, ok := result.Kept[heldLeaf]; !ok {
			t.Fatalf("the held hour is not reported kept: %v", result.Kept)
		}
		if result.RemovedDayCount != 1 {
			t.Fatalf("removed %d days past 13 months", result.RemovedDayCount)
		}
		days := model.GetTlsConnectionDays(ctx, networkId, server.PartitionGranularityDaily.RangeStart(oldHour))
		if len(days) != 1 || days[0].Host != "@" || days[0].ConnectionCount != 2 || days[0].ByteCount != 2000 {
			t.Fatalf("days %+v", days)
		}
		if days := model.GetTlsConnectionDays(ctx, heldNetworkId, server.PartitionGranularityDaily.RangeStart(oldHour)); len(days) != 0 {
			t.Fatalf("the held hour's counts landed before its drop: %+v", days)
		}
	})
}

// Each bounded run resumes from its predecessor and ends at its original limit even while new revocations arrive.
func TestTlsConnectionRollupResumesChargeMarkRecovery(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		if !server.SidecarMg5Linked() {
			return
		}
		ctx := t.Context()
		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()

		grantIds := []server.Id{server.NewId(), server.NewId(), server.NewId()}
		slices.SortFunc(grantIds, server.Id.Cmp)
		now := server.NowUtc()
		expireTime := now.Truncate(time.Second).Add(time.Hour)
		visitorUserId, visitorNetworkId, endpointNetworkId := server.NewId(), server.NewId(), server.NewId()
		insertRevoked := func(grantIds []server.Id, grantExpireTime time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_tls_charge_grant
						(grant_id, visitor_user_id, visitor_network_id, endpoint_network_id, host, port,
						 visitor_pays, issue_time, renew_time, expire_time, revoke_time)
					SELECT grant_id, $2, $3, $4, 'shop.site.example', 443, 'ask', $5, $5, $6, statement_timestamp() AT TIME ZONE 'UTC'
					FROM unnest($1::uuid[]) AS grant_ids(grant_id)`,
					grantIds, visitorUserId, visitorNetworkId, endpointNetworkId, now, grantExpireTime,
				))
			})
		}
		insertRevoked(grantIds, expireTime)
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleTlsConnectionRollup(clientSession, tx)
		})
		markKey := func(grantId server.Id) string { return sidecar.TlsChargeRevokedKey(sidecar.Id(grantId)) }
		server.Redis(ctx, func(redisClient server.RedisClient) {
			for _, grantId := range grantIds[:len(grantIds)-1] {
				server.Raise(redisClient.SetArgs(ctx, markKey(grantId), "1", redis.SetArgs{ExpireAt: expireTime}).Err())
			}
		})
		assertMark := func(grantId server.Id, present bool) {
			t.Helper()
			server.Redis(ctx, func(redisClient server.RedisClient) {
				expiry, err := redisClient.PExpireTime(ctx, markKey(grantId)).Result()
				server.Raise(err)
				if (!present && expiry != -2) || (present && expiry.Milliseconds() != expireTime.UnixMilli()) {
					t.Fatalf("mark for grant %s has Redis expiry %d, want present=%t with expiry %d", grantId, expiry.Milliseconds(), present, expireTime.UnixMilli())
				}
			})
		}

		settings := DefaultTlsConnectionRollupSettings()
		settings.ChargeGrants.RemarkBatchSize = 1
		settings.ChargeGrants.RemarkRunBudget = 0
		workerSettings := task.DefaultTaskWorkerSettings()
		workerSettings.ClaimRegisteredTargetsOnly = true
		worker := task.NewTaskWorker(ctx, workerSettings)
		defer worker.Close()
		worker.AddTargets(task.NewTaskTargetWithPost(
			func(args *TlsConnectionRollupArgs, clientSession *session.ClientSession) (*TlsConnectionRollupResult, error) {
				return tlsConnectionRollup(args, clientSession, settings)
			},
			TlsConnectionRollupPost,
			task.NewTaskTarget(TlsConnectionRollup).TargetFunctionName(),
		))
		loadPending := func() (taskId server.Id, runAt time.Time, args TlsConnectionRollupArgs) {
			var argsJson string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT task_id, run_at, args_json FROM pending_task WHERE run_once_key = $1`,
					task.RunOnce("tls_connection_rollup").String()).Scan(&taskId, &runAt, &argsJson))
			})
			server.Raise(json.Unmarshal([]byte(argsJson), &args))
			return
		}
		runTask := func(wantDelay time.Duration) *model.TlsChargeRevocationCursor {
			t.Helper()
			taskId, _, _ := loadPending()
			server.Tx(ctx, func(tx server.PgTx) {
				// Make the successor claimable without waiting for its scheduled time or the queue's time bucket.
				server.RaisePgResult(tx.Exec(ctx, `UPDATE pending_task SET run_at = $2, release_time = $2 WHERE task_id = $1`,
					taskId, time.Unix(1, 0).UTC()))
			}, server.TxReadCommitted)
			before := server.NowUtc()
			finished, retried, posts, err := worker.EvalTasks(1)
			after := server.NowUtc()
			if err != nil || len(finished) != 1 || finished[0] != taskId || len(retried)+len(posts) != 0 {
				t.Fatalf("roll-up did not finish its queued task: %v, %v, %v, %v", finished, retried, posts, err)
			}
			_, runAt, args := loadPending()
			if runAt.Before(before.Add(wantDelay).Truncate(time.Microsecond)) || after.Add(wantDelay).Before(runAt) {
				t.Fatalf("next run set for %s, want delay %s after [%s, %s]", runAt, wantDelay, before, after)
			}
			return args.ChargeRevocationCursor
		}

		lateGrantId := grantIds[len(grantIds)-1]
		newGrantIds := make([]server.Id, len(grantIds)-1)
		for index, grantId := range grantIds[:len(grantIds)-1] {
			cursor := runTask(settings.RetryInterval)
			if cursor == nil || cursor.After.GrantId != grantId || !cursor.After.ExpireTime.Equal(expireTime) ||
				cursor.Through.GrantId != lateGrantId || !cursor.Through.ExpireTime.Equal(expireTime) {
				t.Fatalf("continuation cursor %+v, want grant %s at %s", cursor, grantId, expireTime)
			}
			assertMark(lateGrantId, false)
			newGrantIds[index] = server.NewId()
			insertRevoked([]server.Id{newGrantIds[index]}, expireTime.Add(time.Duration(index+1)*time.Hour))
			if index == 0 {
				server.Redis(ctx, func(redisClient server.RedisClient) {
					server.Raise(redisClient.Del(ctx, markKey(grantIds[0])).Err())
				})
			}
		}
		if cursor := runTask(settings.RunInterval); cursor != nil {
			t.Fatalf("finished sweep kept cursor %+v", cursor)
		}
		assertMark(lateGrantId, true)
		assertMark(grantIds[0], false)
		for _, grantId := range newGrantIds {
			assertMark(grantId, false)
		}
		if cursor := runTask(settings.RetryInterval); cursor == nil || cursor.After.GrantId != grantIds[0] ||
			cursor.Through.GrantId != newGrantIds[len(newGrantIds)-1] {
			t.Fatalf("next sweep did not restart at the first grant: %+v", cursor)
		}
		assertMark(grantIds[0], true)
	})
}
