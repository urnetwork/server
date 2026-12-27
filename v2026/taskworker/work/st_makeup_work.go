package work

// st_makeup_work.go — StMakeup, the automatic make-up of a pool's lost share
// (controller/st_makeup.go; owner decision D5). The sync turn starts its chain
// when none is pending, and each run schedules the next: one run at a time per
// deployment, every stMakeupInterval. A run that stops on an error is logged
// and resumes from the durable transactions on the next run; nothing in it can
// stop the sync turn or the epoch steps.

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

const (
	// A top-up's funding starts a day before its epoch ends at the latest, so
	// half-hourly runs leave many chances.
	stMakeupInterval = 30 * time.Minute
	// One run funds for at most 45 minutes (controller stMakeupFundDeadline),
	// then transfers and tops up.
	stMakeupMaxTime = 60 * time.Minute
)

type StMakeupArgs struct {
	DeploymentKey string `json:"deployment_key"`
}

type StMakeupResult struct {
}

func stMakeupRunOnce(deploymentKey string) *task.RunOnceOption {
	return task.RunOnce("st_makeup", deploymentKey)
}

// scheduleStMakeup starts the make-up's chain if none is pending. A pending run
// keeps its own schedule.
func scheduleStMakeup(clientSession *session.ClientSession, deploymentKey model.StDeploymentKey) {
	task.ScheduleTaskIfAbsent(
		StMakeup,
		&StMakeupArgs{DeploymentKey: string(deploymentKey)},
		clientSession,
		stMakeupRunOnce(string(deploymentKey)),
		task.RunAt(server.NowUtc()),
		task.MaxTime(stMakeupMaxTime),
	)
}

func StMakeup(
	stMakeup *StMakeupArgs,
	clientSession *session.ClientSession,
) (*StMakeupResult, error) {
	if _, current := stTaskDeploymentCurrent(stMakeup.DeploymentKey); !current {
		return &StMakeupResult{}, nil
	}
	ctx := clientSession.Ctx
	state, err := controller.StSyncChainState(ctx)
	if err != nil {
		glog.Infof("[st]makeup: sync chain state failed: %s\n", err)
		return &StMakeupResult{}, nil
	}
	if err := controller.StMakeup(ctx, state); err != nil {
		glog.Errorf("[st]makeup run stopped: %s\n", err)
	}
	return &StMakeupResult{}, nil
}

func StMakeupPost(
	stMakeup *StMakeupArgs,
	stMakeupResult *StMakeupResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if _, current := stTaskDeploymentCurrent(stMakeup.DeploymentKey); !current {
		return nil
	}
	task.ScheduleTaskInTx(
		tx,
		StMakeup,
		&StMakeupArgs{DeploymentKey: stMakeup.DeploymentKey},
		clientSession,
		stMakeupRunOnce(stMakeup.DeploymentKey),
		task.RunAt(server.NowUtc().Add(stMakeupInterval)),
		task.MaxTime(stMakeupMaxTime),
	)
	return nil
}
