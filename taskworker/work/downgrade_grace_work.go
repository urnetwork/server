package work

// The downgrade grace pass (storage-grace-pass; DESIGN.md §19.4's downgrade grace, §20.7, D-OPS-23): hourly, a run
// takes a page of the networks that fell to Community or are in a grace (model.RunDowngradeGracePass). A run that stops
// short hands its cursor to the next, which runs at once. sidecar.yml's downgrade_grace mode, read at each network,
// decides whether warnings go out and deletions are queued. A binary that does not link MG2 neither schedules the
// chain nor, should an older row run, touches anything.

import (
	"context"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The chain's own tunables, beside the pass's (model.DowngradeGraceSettings).
type DowngradeGracePassWorkSettings struct {
	// How often the pass runs: hourly.
	PassInterval time.Duration
	// Each run's task max time.
	MaxTime time.Duration
}

func DefaultDowngradeGracePassWorkSettings() *DowngradeGracePassWorkSettings {
	return &DowngradeGracePassWorkSettings{
		PassInterval: time.Hour,
		MaxTime:      10 * time.Minute,
	}
}

// The run-once key of the chain.
const DowngradeGracePassRunOnceKey = "quota_downgrade_grace_pass"

type DowngradeGracePassArgs struct {
	// Where the run starts; nil for the start.
	AfterNetworkId *server.Id `json:"after_network_id,omitempty"`
}

type DowngradeGracePassResult struct {
	model.DowngradeGracePassResult
}

// Schedules the chain's first run a pass interval from now. A binary that does not link MG2 schedules nothing.
func ScheduleDowngradeGracePass(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleDowngradeGracePass(clientSession, tx, &DowngradeGracePassArgs{}, server.NowUtc().Add(DefaultDowngradeGracePassWorkSettings().PassInterval))
}

func scheduleDowngradeGracePass(clientSession *session.ClientSession, tx server.PgTx, args *DowngradeGracePassArgs, runAt time.Time) {
	if !server.SidecarMg2Linked() {
		return
	}
	task.ScheduleTaskInTx(
		tx,
		DowngradeGracePass,
		args,
		clientSession,
		task.RunOnce(DowngradeGracePassRunOnceKey),
		task.RunAt(runAt),
		task.MaxTime(DefaultDowngradeGracePassWorkSettings().MaxTime),
	)
}

// The pass's dependencies in this process: the market's reason through the controller, the mode from sidecar.yml,
// and no deletion job yet. storage-grace-delete builds the job; until it lands, a network at its end in mode on
// stays overdue (urnetwork_downgrade_grace_overdue{reason="queue"}) and nothing is deleted.
func downgradeGraceDeps() *model.DowngradeGraceDeps {
	return &model.DowngradeGraceDeps{
		ReadEndReason: controller.ReadNetworkFallEndReasonString,
		Mode: func() server.SidecarDowngradeGraceMode {
			return server.CurrentSidecarConfig().DowngradeGraceMode()
		},
		QueueDelete: func(ctx context.Context, tx server.PgTx, networkId server.Id, grace *model.NetworkDowngradeGrace) error {
			return model.ErrDowngradeGraceDeleteUnavailable
		},
	}
}

// One run of the pass at real time.
func DowngradeGracePass(
	downgradeGracePass *DowngradeGracePassArgs,
	clientSession *session.ClientSession,
) (*DowngradeGracePassResult, error) {
	return DowngradeGracePassAt(clientSession.Ctx, server.NowUtc(), downgradeGracePass)
}

// One run of the pass at now, with this process's dependencies. The task runs it at real time, and an end-to-end case at
// its world's.
func DowngradeGracePassAt(ctx context.Context, now time.Time, downgradeGracePass *DowngradeGracePassArgs) (*DowngradeGracePassResult, error) {
	if !server.SidecarMg2Linked() {
		return &DowngradeGracePassResult{}, nil
	}
	result, err := model.RunDowngradeGracePass(
		ctx,
		now,
		downgradeGracePass.AfterNetworkId,
		model.DefaultDowngradeGraceSettings(),
		downgradeGraceDeps(),
	)
	if err != nil {
		return nil, err
	}
	if glog.V(1) {
		glog.Infof("[quota][grace]pass looked at %d: %d started, %d warned, %d cleared, %d queued\n", result.LookedCount, result.StartedCount, result.WarnedCount, result.ClearedCount, result.QueuedCount)
	}
	return &DowngradeGracePassResult{DowngradeGracePassResult: result}, nil
}

// Schedules the next run: at once from this run's cursor when it stopped short, else a pass interval from now.
func DowngradeGracePassPost(
	downgradeGracePass *DowngradeGracePassArgs,
	downgradeGracePassResult *DowngradeGracePassResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if downgradeGracePassResult.LastNetworkId != nil {
		scheduleDowngradeGracePass(clientSession, tx, &DowngradeGracePassArgs{AfterNetworkId: downgradeGracePassResult.LastNetworkId}, server.NowUtc())
		return nil
	}
	ScheduleDowngradeGracePass(clientSession, tx)
	return nil
}

// QD-1549's detector, once a minute inside the spent pass (QuotaSpentPass, on the first page of each of its runs):
// starts the grace of each network that fell to Community within model.DowngradeGraceSettings.DetectWindow and keeps
// a hosted log, so the over-limit list names it within about a minute of its fall rather than at this pass's next run
// (§20.7's downgrade row; model.StartFallenNetworkDowngradeGraces). A failure is logged and changes nothing for the
// spent pass, and the hourly pass starts any grace the detector missed.
func DetectDowngradeGraces(ctx context.Context, now time.Time) (result model.DowngradeGraceDetectResult) {
	server.HandleError(func() {
		var err error
		result, err = model.StartFallenNetworkDowngradeGraces(ctx, now, model.DefaultDowngradeGraceSettings())
		if err != nil {
			glog.Infof("[quota][grace]detector did not run: %s\n", err)
			return
		}
		if 0 < result.StartedCount {
			glog.Infof("[quota][grace]detector started %d of %d fallen networks' graces\n", result.StartedCount, result.LookedCount)
		}
	})
	return
}
