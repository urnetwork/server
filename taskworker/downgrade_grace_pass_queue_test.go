//go:build sidecar_pending

package taskworker

// The hourly pass and the deletion job together (storage-grace-pass, storage-grace-delete; DESIGN.md §19.4): a pass
// that finds a network at its grace's end, every warning sent, queues the job's start in its own transaction, only
// where the mode deletes. Under -tags sidecar_pending, since network_quota_state is MG2's.

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarrestore"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/server/taskworker/work"
)

func TestDowngradeGracePassQueuesTheDeletionJob(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := model.DefaultNetworkDowngradeGraceSettings()
		settings.SnapshotTtl = 0
		t.Cleanup(model.Testing_SetNetworkDowngradeGraceSettings(settings))
		t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  downgrade_grace: {mode: warn}\n"))
		pass := func(at time.Time) *work.DowngradeGracePassResult {
			t.Helper()
			result, err := work.DowngradeGracePassAt(ctx, at, &work.DowngradeGracePassArgs{})
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.LookedCount, 1)
			return result
		}
		pendingStarts := func() (count int) {
			for _, claimed := range task.GetTasks(ctx, task.ListPendingTasks(ctx)...) {
				if strings.Contains(claimed.RunOnceKey, `"`+sidecarrestore.DowngradeGraceDeleteJobName+`"`) {
					count += 1
				}
			}
			return
		}

		// a network whose Pro ended an hour ago, with a hosted log and hosted bytes
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "gracequeue", server.NewId())
		fell := server.NowUtc().Add(-time.Hour)
		model.AddTransferBalance(ctx, &model.TransferBalance{
			NetworkId: networkId, StartTime: fell.AddDate(0, -1, 0), EndTime: fell,
			StartBalanceByteCount: model.Tib, BalanceByteCount: model.Tib, NetRevenue: model.UsdToNanoCents(5), Pro: true,
		})
		chain := sha256.Sum256([]byte("a hosted log"))
		advanced, err := model.AdvanceNetworkAclHead(ctx, networkId, 1, chain[:], false)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, advanced, true)
		connect.AssertEqual(t, model.SetNetworkStoredByteCount(ctx, networkId, 4096), nil)
		// whose person moved the log home before the fall (owner decision 1188) and whose own store has proven that it holds
		// everything (owner decision 1585): what is left here is what the pass takes
		server.Tx(ctx, func(tx server.PgTx) {
			model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, fell.Add(-time.Hour))
		})
		t.Cleanup(model.Testing_SetNetworkStorageHome(func(context.Context, server.Id) (time.Time, bool, error) {
			return time.Time{}, true, nil
		}))

		// a lapse: its three warnings go out on time, and nothing is queued before the end
		day := 24 * time.Hour
		connect.AssertEqual(t, pass(server.NowUtc()).StartedCount, 1)
		connect.AssertEqual(t, pass(fell.Add(25*time.Hour)).KindCount, 1)
		grace, err := model.GetNetworkDowngradeGrace(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		end := grace.EndTime
		for _, leadDays := range []int{30, 7, 1} {
			result := pass(end.Add(-time.Duration(leadDays) * day))
			connect.AssertEqual(t, result.WarnedCount, 1)
			connect.AssertEqual(t, result.QueuedCount, 0)
		}

		// at the end a mode that only warns queues nothing, and the mode that deletes queues one start for every pass
		connect.AssertEqual(t, pass(end).QueuedCount, 0)
		connect.AssertEqual(t, pendingStarts(), 0)
		t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  downgrade_grace: {mode: on}\n"))
		connect.AssertEqual(t, pass(end).QueuedCount, 1)
		connect.AssertEqual(t, pass(end.Add(time.Hour)).QueuedCount, 1)
		connect.AssertEqual(t, pendingStarts(), 1)
	})
}
