package work

import (
	"time"

	"github.com/urnetwork/server/v2026"
	// "github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/task"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
)

// The initial product-updates sync runs as one task at a time, each run
// continuing the pass where the last stopped (controller
// SyncInitialProductUpdatesTask): its post queues the next run with the pass
// in the args and at the delay the run asks for.

type SyncInitialProductUpdatesArgs struct {
	// where the pass stands; a task queued without it starts a pass
	Pass controller.ProductUpdatesInitialSyncPass `json:"pass"`
}

type SyncInitialProductUpdatesResult struct {
	// the next run's pass, and when it starts
	Pass      controller.ProductUpdatesInitialSyncPass `json:"pass"`
	NextRunAt time.Time                                `json:"next_run_at"`
	Synced    int                                      `json:"synced"`
	Failed    int                                      `json:"failed"`
	Refused   int                                      `json:"refused"`
	Skipped   int                                      `json:"skipped"`
	Calls     int                                      `json:"calls"`
}

// Queues the sync's task at the worker's start, an idle run's delay out. A
// task already queued keeps its pass and its earlier start.
func ScheduleSyncInitialProductUpdates(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleSyncInitialProductUpdatesAt(
		clientSession,
		tx,
		&SyncInitialProductUpdatesArgs{},
		server.NowUtc().Add(controller.DefaultProductUpdatesInitialSyncSettings().IdleRunDelay),
	)
}

// One task under one run-once key. A queued task keeps its args when queued
// again (the worker's start), so its pass stays.
func scheduleSyncInitialProductUpdatesAt(clientSession *session.ClientSession, tx server.PgTx, args *SyncInitialProductUpdatesArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		SyncInitialProductUpdates,
		args,
		clientSession,
		task.RunOnce("sync_initial_product_updates"),
		task.RunAt(runAt),
	)
}

// these set the initial product updates for new networks and users
func SyncInitialProductUpdates(
	syncInitialProductUpdates *SyncInitialProductUpdatesArgs,
	clientSession *session.ClientSession,
) (*SyncInitialProductUpdatesResult, error) {
	run, err := controller.SyncInitialProductUpdatesTask(clientSession.Ctx, syncInitialProductUpdates.Pass)
	if err != nil {
		return nil, err
	}
	return &SyncInitialProductUpdatesResult{
		Pass:      run.Pass,
		NextRunAt: server.NowUtc().Add(run.NextRunDelay),
		Synced:    run.Synced,
		Failed:    run.Failed,
		Refused:   run.Refused,
		Skipped:   run.Skipped,
		Calls:     run.Calls,
	}, nil
}

func SyncInitialProductUpdatesPost(
	syncInitialProductUpdates *SyncInitialProductUpdatesArgs,
	syncInitialProductUpdatesResult *SyncInitialProductUpdatesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if syncInitialProductUpdatesResult == nil {
		ScheduleSyncInitialProductUpdates(clientSession, tx)
		return nil
	}
	scheduleSyncInitialProductUpdatesAt(
		clientSession,
		tx,
		&SyncInitialProductUpdatesArgs{Pass: syncInitialProductUpdatesResult.Pass},
		syncInitialProductUpdatesResult.NextRunAt,
	)
	return nil
}
