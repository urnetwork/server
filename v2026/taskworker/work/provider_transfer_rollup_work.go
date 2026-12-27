package work

// The provider list's hourly transfer rollup (model/provider_transfer_rollup.go).
// Each run takes back what moved among the disputed contracts the hours
// counted, rolls the due hours not yet rolled, newest first, within its
// budget, and removes what is past retention. A run that left due hours starts
// the next at once, so the first runs after a deploy are the backfill, one
// hour's walk at a time; otherwise the next run starts when the next hour falls
// due or after the repair interval. While a logical backup's snapshot is open
// only the newest due hour is rolled, and the backfill waits.

import (
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

type RollupProviderTransferArgs struct {
}

type RollupProviderTransferResult struct {
	Run *model.ProviderTransferRollupResult `json:"run,omitempty"`
}

func ScheduleRollupProviderTransfer(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleRollupProviderTransfer(clientSession, tx, server.NowUtc())
}

func scheduleRollupProviderTransfer(clientSession *session.ClientSession, tx server.PgTx, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		RollupProviderTransfer,
		&RollupProviderTransferArgs{},
		clientSession,
		task.RunOnce("rollup_provider_transfer"),
		task.RunAt(runAt),
		// a run starts no hour past its 20-minute budget, and an hour's walk
		// takes minutes
		task.MaxTime(1*time.Hour),
	)
}

func RollupProviderTransfer(
	rollupProviderTransfer *RollupProviderTransferArgs,
	clientSession *session.ClientSession,
) (*RollupProviderTransferResult, error) {
	ctx := clientSession.Ctx
	backfill := !model.PostgresLogicalBackupSnapshotActive(ctx)
	run := model.RollupProviderTransfer(ctx, server.NowUtc(), backfill, model.DefaultProviderTransferRollupSettings())
	return &RollupProviderTransferResult{Run: run}, nil
}

func RollupProviderTransferPost(
	rollupProviderTransfer *RollupProviderTransferArgs,
	rollupProviderTransferResult *RollupProviderTransferResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	now := server.NowUtc()
	settings := model.DefaultProviderTransferRollupSettings()
	runAt := now.Add(settings.RepairInterval)
	if run := rollupProviderTransferResult.Run; run != nil {
		runAt = model.NextProviderTransferRollupRunAt(now, run, settings)
	}
	scheduleRollupProviderTransfer(clientSession, tx, runAt)
	return nil
}
