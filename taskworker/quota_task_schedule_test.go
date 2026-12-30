//go:build sidecar_pending

package taskworker

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/taskworker/work"
)

// A binary that links MG2 arms one run-once row for the spent pass and one per service debit shard,
// however often a worker starts.
func TestInitTasksArmsTheQuotaChains(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		count := func(runOnceKey string) (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT COUNT(*) FROM pending_task WHERE run_once_key = $1`,
					runOnceKey,
				).Scan(&count))
			})
			return
		}
		for range 2 {
			InitTasks(ctx)
			connect.AssertEqual(t, count(`["quota_spent_pass"]`), 1)
			// §19.4's downgrade grace pass, hourly (storage-grace-pass)
			connect.AssertEqual(t, count(`["quota_downgrade_grace_pass"]`), 1)
			for shard := range model.ServiceDebitShardCount {
				connect.AssertEqual(t, count(fmt.Sprintf(`["%s"]`, model.ServiceDebitFlushRunOnceKey(shard))), 1)
			}
		}
	})
}

// QD-1549's downgrade grace detector runs in the spent pass, on the first page of each run: a network that fell from
// Pro a minute ago and whose person moved its log and its storage home has its grace started by the spent pass alone,
// the lapse's end and the kind unknown, with no hourly pass run; a run from a cursor starts nothing
// (storage-grace-pass), nor does any run before the move (owner decision 1188) or before the network's own store has
// proven every repo (owner decision 1585).
func TestQuotaSpentPassStartsADowngradeGrace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := session.NewLocalClientSession(ctx, "", nil)
		defer clientSession.Cancel()

		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("gracedetect%s", networkId), server.NewId())
		now := server.NowUtc()
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId:             networkId,
			StartTime:             now.Add(-time.Minute).AddDate(0, -1, 0),
			EndTime:               now.Add(-time.Minute),
			StartBalanceByteCount: model.Tib,
			BalanceByteCount:      model.Tib,
			NetRevenue:            model.UsdToNanoCents(5),
			Pro:                   true,
		})
		chain := sha256.Sum256(networkId.Bytes())
		_, err := model.AdvanceNetworkAclHead(ctx, networkId, 1, chain[:], false)
		connect.AssertEqual(t, err, nil)
		downgradeTime, _, ok := model.NetworkDowngradeTime(ctx, networkId)
		connect.AssertEqual(t, ok, true)

		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		// its storage is home with its log
		home := true
		defer model.Testing_SetNetworkStorageHome(func(context.Context, server.Id) (time.Time, bool, error) { return time.Time{}, home, nil })()
		// our servers still hold the log: no days run
		_, err = work.QuotaSpentPass(&work.QuotaSpentPassArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)
		grace, err := model.GetNetworkDowngradeGrace(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grace == nil, true)
		server.Tx(ctx, func(tx server.PgTx) {
			model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, now.Add(-time.Hour))
		})
		// nor do they while a repo is still here that the network's own store has not proven (owner decision 1585)
		home = false
		_, err = work.QuotaSpentPass(&work.QuotaSpentPassArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)
		grace, err = model.GetNetworkDowngradeGrace(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grace == nil, true)
		home = true

		_, err = work.QuotaSpentPass(&work.QuotaSpentPassArgs{AfterNetworkId: &networkId}, clientSession)
		connect.AssertEqual(t, err, nil)
		grace, err = model.GetNetworkDowngradeGrace(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grace == nil, true)

		_, err = work.QuotaSpentPass(&work.QuotaSpentPassArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)
		grace, err = model.GetNetworkDowngradeGrace(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grace != nil, true)
		connect.AssertEqual(t, grace.Kind, "")
		connect.AssertEqual(t, grace.EndTime.Equal(downgradeTime.Add(model.GetNetworkDowngradeGraceSettings().LapseGrace)), true)
	})
}
