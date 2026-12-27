package taskworker

// storage-grace-delete's job in taskworker (DESIGN.md §11.13.1's delete row, §19.4's downgrade grace, D-OPS-23;
// FS-136): quota.downgrade_grace_delete, one chain per metadata cluster that shreds a due network's hosted repos one
// network at a time, then removes its hosted log (sidecarrestore/network_evs_delete.go). It runs on the process's evs
// host, as evs's own jobs do, its writes P0 on the host's write budget; a process with no host retries it on
// server/task's backoff. Each taskworker start queues its start, which queues each cluster's chain, all once-keyed so
// starts coalesce, and each chain queues itself again, so the deletion runs whether or not anything else queues it.
// The grace pass's QueueDelete is model.QueueDowngradeGraceDelete, which queues the start again, in the pass's own
// transaction, through what this file sets at init, so a pass that queues a network many times queues one start; in a
// process that does not link this package nothing is set, and the pass counts the network overdue. In a binary that
// does not link MG2 every run ends at once, so no chain goes on. Where the rows of a plan's end are linked, the same
// chain takes the networks whose files go after it, which keep their log and the repos with their settings (owner decision 1504).
// The mails before that day count what a network has with us through this file too, and the grace pass asks here whether a
// network's storage is home, since only this process has an evs host (model.SetNetworkPlanEndContent,
// model.SetNetworkStorageHome).

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecarrestore"
	"github.com/urnetwork/server/task"
)

func init() {
	evsJobs = append(evsJobs, &evsJob{name: sidecarrestore.DowngradeGraceDeleteJobName, run: runDowngradeGraceDelete, first: firstDowngradeGraceDelete})
	model.SetDowngradeGraceDeleteQueue(queueDowngradeGraceDeleteInTx)
	model.SetNetworkPlanEndContent(networkPlanEndContentBytes)
	model.SetNetworkStorageHome(networkStorageHome)
}

// Whether everything of the network left for its own store. An error while the process has no evs host, and while a reseed
// or restore hold is on, since the stores may then lack a repo that is still here.
func networkStorageHome(ctx context.Context, networkId server.Id) (time.Time, bool, error) {
	host := evsJobHost.Load()
	config := server.CurrentSidecarConfig()
	if host == nil || config.Reseed() || config.RestoreHold() {
		return time.Time{}, false, model.ErrNetworkStorageHomeUnavailable
	}
	return sidecarrestore.NetworkStorageHome(ctx, host.Blobs, nil, networkId)
}

// What the network has with us beside its settings, counted on the process's evs host. An error while it has none.
func networkPlanEndContentBytes(ctx context.Context, networkId server.Id) (int64, error) {
	host := evsJobHost.Load()
	if host == nil {
		return 0, model.ErrNetworkPlanEndContentUnavailable
	}
	return sidecarrestore.NetworkContentBytes(ctx, &sidecarrestore.NetworkContentDeps{Host: host, Evs: evsJobSettings(ctx)}, networkId)
}

// The due networks whose log did not read, for every run of this process.
var downgradeGraceUnreadLogs = &sidecarrestore.DowngradeGraceUnreadLogs{}

// One run's deps on host, as the process's config reads, its P0 writes priced at the block size of the engine
// settings bound to the run, the block's config's (evs_block_config.go).
func downgradeGraceDeleteDeps(ctx context.Context, host *sidecar.ServiceHost) *sidecarrestore.DowngradeGraceDeleteDeps {
	settings := sidecarrestore.DefaultDowngradeGraceDeleteSettings()
	evs := evsJobSettings(ctx)
	settings.PriceBlockByteCount = evs.PriceBlockByteCount
	var planEnd *sidecarrestore.PlanEndDeleteDeps
	if model.NetworkPlanEndNoticeLinked() {
		planEnd = &sidecarrestore.PlanEndDeleteDeps{Host: host, Evs: evs}
	}
	return &sidecarrestore.DowngradeGraceDeleteDeps{
		PlanEnd:  planEnd,
		Blobs:    host.Blobs,
		Tasks:    host.Tasks,
		Budget:   host.Budget,
		Clock:    host.ClockOrReal(),
		Unread:   downgradeGraceUnreadLogs,
		Settings: settings,
		Mode: func() server.SidecarDowngradeGraceMode {
			return server.CurrentSidecarConfig().DowngradeGraceMode()
		},
		Paused: func() bool {
			config := server.CurrentSidecarConfig()
			return config.Reseed() || config.RestoreHold()
		},
	}
}

// One run of the job on host. Args that name no stage, cluster or network are dropped, said once: a retry could never
// succeed, and the run touched nothing.
func runDowngradeGraceDelete(ctx context.Context, host *sidecar.ServiceHost, args []byte) error {
	if !server.SidecarMg2Linked() {
		// the rows it reads are MG2's: nothing runs, and a chain another binary queued ends
		return nil
	}
	err := sidecarrestore.RunDowngradeGraceDeleteJob(ctx, downgradeGraceDeleteDeps(ctx, host), args)
	if errors.Is(err, sidecarrestore.ErrDowngradeGraceDeleteArgs) {
		glog.Errorf("[quota][grace]%s with args that name no stage, dropped: %v\n", sidecarrestore.DowngradeGraceDeleteJobName, err)
		return nil
	}
	return err
}

// The start each taskworker start queues, at once.
func firstDowngradeGraceDelete(host *sidecar.ServiceHost) *sidecar.TaskRequest {
	return sidecarrestore.DowngradeGraceDeleteStartRequest(host.ClockOrReal().Now())
}

// What the pass's QueueDelete queues through (model.QueueDowngradeGraceDelete): the start, in the pass's transaction,
// under the sidecar registry's own once key, so it coalesces with every other start and the pass's hourly repeats.
// The start names no network: each chain finds the due networks itself.
func queueDowngradeGraceDeleteInTx(ctx context.Context, tx server.PgTx, networkId server.Id, grace *model.NetworkDowngradeGrace) error {
	request := sidecarrestore.DowngradeGraceDeleteStartRequest(server.NowUtc())
	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	task.ScheduleTaskInTx(
		tx,
		sidecarhost.RunSidecarTask,
		&sidecarhost.SidecarTaskArgs{Name: request.Name, Args: request.Args},
		clientSession,
		task.RunOnce("sidecar", request.Name, request.OnceKey),
		task.RunAt(request.RunAt),
	)
	return nil
}
