package work

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// §21's action pass (abuse_action_work.go), on MG5's tables in a build with sidecar_pending. The pass itself is
// controller's (abuse_action_controller_test.go).

// The args of the one pending action pass.
func testAbuseActionPassArgs(t testing.TB, ctx context.Context) *AbuseActionPassArgs {
	t.Helper()
	argsJson, count := "", 0
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT args_json::text FROM pending_task WHERE run_once_key = $1`, `["abuse_action_pass"]`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				server.Raise(result.Scan(&argsJson))
				count += 1
			}
		})
	})
	args := &AbuseActionPassArgs{}
	if err := json.Unmarshal([]byte(argsJson), args); count != 1 || err != nil {
		t.Fatalf("%d pending passes, the last with args %q: %v", count, argsJson, err)
	}
	return args
}

// A pass whose time ended among the owed actions leaves the next one where it ended, which a worker that starts
// meanwhile does not move back to the oldest; one that reached the end leaves the oldest.
func TestAbuseActionPassGoesOnWhereItsTimeEnded(t *testing.T) {
	if !server.SidecarMg5Linked() {
		t.Skip("MG5 is pending: these cases run with -tags sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()
		ended := &model.AbuseActionCursor{CreateTime: server.NowUtc().Add(-time.Hour).Truncate(time.Microsecond), ActionId: server.NewId()}
		schedule := func(result *AbuseActionPassResult) *AbuseActionPassArgs {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, `["abuse_action_pass"]`))
				server.Raise(AbuseActionPassPost(&AbuseActionPassArgs{}, result, clientSession, tx))
			})
			server.Tx(ctx, func(tx server.PgTx) {
				ScheduleAbuseActionPass(clientSession, tx)
			})
			return testAbuseActionPassArgs(t, ctx)
		}
		next := schedule(&AbuseActionPassResult{OwedAfter: ended})
		if next.OwedAfter == nil || !next.OwedAfter.CreateTime.Equal(ended.CreateTime) || next.OwedAfter.ActionId != ended.ActionId {
			t.Fatalf("the pass after one that ended at %+v begins after %+v", ended, next.OwedAfter)
		}
		if next := schedule(&AbuseActionPassResult{}); next.OwedAfter != nil {
			t.Fatalf("the pass after one that reached the end begins after %+v", next.OwedAfter)
		}

		// nothing is owed behind the cursor, so the pass ends at once and the next begins at the oldest
		result, err := AbuseActionPass(&AbuseActionPassArgs{OwedAfter: ended}, clientSession)
		if err != nil || result.OwedAfter != nil || result.OwedCount != 0 {
			t.Fatalf("a pass with nothing owed: %+v, %v", result, err)
		}
	})
}
