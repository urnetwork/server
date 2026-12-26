package work

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/task"

	// "github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
)

type ExportStatsArgs struct {
}

type ExportStatsResult struct {
}

// exportStatsDisabled halts the audit stats export loop. Re-enabled
// 2026-08-08 (user decision) together with the real provider event feed
// (SweepProviderAuditEvents / STATS3.md): the public /stats/last-90 blob now
// refreshes continuously instead of requiring a manual
// `bringyourctl stats export`.
//
// The original gating reason was CADENCE, not the export itself:
// ComputeStats90 runs its 90-day aggregate passes (four, since the
// extender/packets/superspeed series were removed -- see STATS3.md), and the
// old loop ran them every 30 SECONDS against the primary (ReplicaDb still
// lands on the primary until a replica is attached). The series has daily
// granularity, so the loop now runs every exportStatsInterval instead -- the
// same load argument that gated it, answered by cadence rather than by
// disabling.
const exportStatsDisabled = false

// exportStatsInterval is how often the public stats blob recomputes. Daily
// granularity data + a 15-minute provider sweep cadence means anything
// tighter than minutes is waste; hourly keeps the primary load negligible
// (4 aggregate passes/hour vs the old 30-second loop) while the public feed
// stays fresh well within a day's resolution.
const exportStatsInterval = 1 * time.Hour

// exportStatsMaxTime gives the four 90-day aggregate passes enough headroom
// for normal primary-load variance. The generic task default is two minutes;
// production exports commonly take 60-80s and occasionally crossed that
// boundary, causing a healthy export to be canceled and recomputed from the
// beginning. Keep this bounded well below the hourly cadence.
const exportStatsMaxTime = 10 * time.Minute

func ScheduleExportStats(clientSession *session.ClientSession, tx server.PgTx) {
	if exportStatsDisabled {
		return
	}
	task.ScheduleTaskInTx(
		tx,
		ExportStats,
		&ExportStatsArgs{},
		clientSession,
		task.RunOnce("export_stats"),
		task.RunAt(server.NowUtc().Add(exportStatsInterval)),
		task.MaxTime(exportStatsMaxTime),
	)
}

func ExportStats(
	exportStats *ExportStatsArgs,
	clientSession *session.ClientSession,
) (*ExportStatsResult, error) {
	if exportStatsDisabled {
		// an already-pending task row runs once as a no-op; the post hook
		// does not reschedule, which ends the chain
		return &ExportStatsResult{}, nil
	}
	stats := model.ComputeStats90(clientSession.Ctx)
	model.ExportStats(clientSession.Ctx, stats)
	return &ExportStatsResult{}, nil
}

func ExportStatsPost(
	exportStats *ExportStatsArgs,
	exportStatsResult *ExportStatsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleExportStats(clientSession, tx)
	return nil
}

// SweepProviderAuditEvents appends real provider online/offline transitions
// to the audit_provider_event feed by diffing the live provider set (public
// provide key + connected connection) against the last emitted state
// (audit_provider_state). Transitions-only, so a quiet sweep writes nothing;
// the cadence bounds transition detection latency, which only needs to be
// well under a day (the stats resolution). The first run seeds the feed with
// the current provider snapshot. See model.SweepProviderAuditEvents.

type SweepProviderAuditEventsArgs struct {
}

type SweepProviderAuditEventsResult struct {
	OnlineCount        int `json:"online_count"`
	OfflineCount       int `json:"offline_count"`
	DeviceAddedCount   int `json:"device_added_count"`
	DeviceRemovedCount int `json:"device_removed_count"`
}

func ScheduleSweepProviderAuditEvents(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		SweepProviderAuditEvents,
		&SweepProviderAuditEventsArgs{},
		clientSession,
		task.RunOnce("sweep_provider_audit_events"),
		task.RunAt(server.NowUtc().Add(15*time.Minute)),
		task.MaxTime(1*time.Hour),
	)
}

func SweepProviderAuditEvents(
	sweepProviderAuditEvents *SweepProviderAuditEventsArgs,
	clientSession *session.ClientSession,
) (*SweepProviderAuditEventsResult, error) {
	onlineCount, offlineCount := model.SweepProviderAuditEvents(clientSession.Ctx)
	if 0 < onlineCount || 0 < offlineCount {
		glog.Infof("[audit]provider sweep: %d online, %d offline\n", onlineCount, offlineCount)
	}
	// the devices series (connected-per-day, ALL connected clients) rides the
	// same cadence
	deviceAddedCount, deviceRemovedCount := model.SweepDeviceAuditEvents(clientSession.Ctx)
	if 0 < deviceAddedCount || 0 < deviceRemovedCount {
		glog.Infof("[audit]device sweep: %d added, %d removed\n", deviceAddedCount, deviceRemovedCount)
	}
	return &SweepProviderAuditEventsResult{
		OnlineCount:        onlineCount,
		OfflineCount:       offlineCount,
		DeviceAddedCount:   deviceAddedCount,
		DeviceRemovedCount: deviceRemovedCount,
	}, nil
}

func SweepProviderAuditEventsPost(
	sweepProviderAuditEvents *SweepProviderAuditEventsArgs,
	sweepProviderAuditEventsResult *SweepProviderAuditEventsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleSweepProviderAuditEvents(clientSession, tx)
	return nil
}

// RollupTransferAuditEvents maintains the daily settled-transfer rollup rows
// in audit_contract_event (one aggregate row per complete UTC day, from
// transfer_contract x contract_close). Re-rolling the last few days each run
// picks up late closes; each day is idempotent by replacement.
//
// One run reads at most transferAuditRollupChunkCount bounded chunks of one
// day (see model.TransferCloseByteSum). A day that needs more runs is
// checkpointed in the args and continued immediately, so no run, statement or
// transaction holds a snapshot for the day's scan, and a canceled run resumes
// from its last checkpoint instead of rescanning the day.

type RollupTransferAuditEventsArgs struct {
	// Carry the first deferred lower bound across backup delays so a day cannot
	// age out of the ordinary three-day refresh window without being rolled up.
	MinTime *time.Time `json:"min_time,omitempty"`
	// The partial sum of the day at MinTime when an earlier run did not finish
	// it. Its name says which rule its bytes were summed by
	// (model/contract_counted_byte_count.go): a build reads only sums of its own
	// rule, and starts the day of any other over.
	Day *model.TransferCloseByteSum `json:"counted_day,omitempty"`
}

type RollupTransferAuditEventsResult struct {
	DayCount int  `json:"day_count"`
	Deferred bool `json:"deferred,omitempty"`
	// Earliest remaining day after a backup deferral or bounded catch-up batch.
	MinTime *time.Time `json:"min_time,omitempty"`
	// The partial sum of the day at MinTime, resumed by the continuation.
	Day *model.TransferCloseByteSum `json:"counted_day,omitempty"`
}

const transferAuditBackupRetry = 30 * time.Minute

// Rollup runs whose lower bound was raised to the first day the contract
// horizon reaper cannot reach. Any is a chain that fell weeks behind.
var transferAuditRollupClamps = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_transfer_audit_rollup_clamped_total",
	Help: "Transfer audit rollup runs whose lower bound was raised to the first day the contract horizon reaper cannot reach (model.TransferAuditRollupFirstDay), keeping the rows of the days before",
})

func init() {
	prometheus.MustRegister(transferAuditRollupClamps)
}

// One run reads at most this many chunks, a million contracts: under ten
// minutes at the slowest daily rate observed on Main (3,469 s for about seven
// million contracts), well inside the one-hour task budget.
const transferAuditRollupChunkCount = 500

func ScheduleRollupTransferAuditEvents(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleRollupTransferAuditEvents(clientSession, tx, &RollupTransferAuditEventsArgs{}, server.NowUtc().Add(6*time.Hour))
}

func scheduleRollupTransferAuditEvents(
	clientSession *session.ClientSession,
	tx server.PgTx,
	args *RollupTransferAuditEventsArgs,
	runAt time.Time,
) {
	task.ScheduleTaskInTx(
		tx,
		RollupTransferAuditEvents,
		args,
		clientSession,
		task.RunOnce("rollup_transfer_audit_events"),
		task.RunAt(runAt),
		task.MaxTime(1*time.Hour),
	)
}

func RollupTransferAuditEvents(
	args *RollupTransferAuditEventsArgs,
	clientSession *session.ClientSession,
) (*RollupTransferAuditEventsResult, error) {
	return rollupTransferAuditEvents(
		clientSession.Ctx, args, server.NowUtc(), model.TransferAuditRollupResumeDay,
		model.PostgresLogicalBackupSnapshotActive, model.AdvanceTransferAuditRollupDay,
	), nil
}

// Gate only the recurring refresh before its first read. Explicit model/CLI
// backfills keep their requested behavior, and this never interrupts a rollup
// or backup already running. Keep the range and the partial day durable
// through the post hook rather than reporting skipped work as completed.
func rollupTransferAuditEvents(
	ctx context.Context,
	args *RollupTransferAuditEventsArgs,
	now time.Time,
	resumeDay func(ctx context.Context, minTime time.Time, now time.Time) time.Time,
	backupActive func(context.Context) bool,
	advanceDay func(context.Context, *model.TransferCloseByteSum, int) bool,
) *RollupTransferAuditEventsResult {
	minTime := now.Add(-3 * 24 * time.Hour)
	if args != nil && args.MinTime != nil && args.MinTime.Before(now) {
		minTime = *args.MinTime
	}
	// a chain left behind for weeks resumes where the contract horizon reaper
	// cannot have reached, or at a later day it never wrote whose contracts are
	// still whole, and keeps the rows of the days before
	if firstDay := resumeDay(ctx, minTime, now); minTime.Before(firstDay) {
		transferAuditRollupClamps.Inc()
		glog.V(1).Infof("[audit]transfer rollup chain from %s resumes at %s: the contract horizon reaper can reach the days before\n", minTime.UTC().Format(time.RFC3339), firstDay.Format(time.DateOnly))
		minTime = firstDay
	}
	dayStart := minTime.UTC().Truncate(24 * time.Hour)
	// resume only a checkpoint of this exact day
	var day *model.TransferCloseByteSum
	if args != nil && model.IsTransferAuditRollupDay(args.Day, dayStart) {
		checkpoint := *args.Day
		day = &checkpoint
	}
	if backupActive(ctx) {
		glog.Infof("[audit]defer optional transfer rollup while logical-backup snapshot is active; preserving lower bound %s\n", minTime.UTC().Format(time.RFC3339))
		return &RollupTransferAuditEventsResult{Deferred: true, MinTime: &minTime, Day: day}
	}
	// Commit and hand off one completed UTC day per task. A later day's
	// cancellation must not replay an already committed prefix, and a day's
	// cancellation resumes from its last checkpoint.
	today := now.UTC().Truncate(24 * time.Hour)
	if !dayStart.Before(today) {
		// still accumulating
		return &RollupTransferAuditEventsResult{}
	}
	if day == nil {
		day = model.NewTransferAuditRollupDay(dayStart)
	}
	if !advanceDay(ctx, day, transferAuditRollupChunkCount) {
		return &RollupTransferAuditEventsResult{MinTime: &dayStart, Day: day}
	}
	result := &RollupTransferAuditEventsResult{DayCount: 1}
	if nextDay := dayStart.Add(24 * time.Hour); nextDay.Before(today) {
		result.MinTime = &nextDay
	}
	return result
}

func nextTransferAuditRollup(now time.Time, result *RollupTransferAuditEventsResult) (*RollupTransferAuditEventsArgs, time.Time) {
	if result.MinTime != nil {
		minTime := *result.MinTime
		args := &RollupTransferAuditEventsArgs{MinTime: &minTime}
		if result.Day != nil {
			day := *result.Day
			args.Day = &day
		}
		if result.Deferred {
			return args, now.Add(transferAuditBackupRetry)
		}
		return args, now
	}
	return &RollupTransferAuditEventsArgs{}, now.Add(6 * time.Hour)
}

func RollupTransferAuditEventsPost(
	rollupTransferAuditEvents *RollupTransferAuditEventsArgs,
	rollupTransferAuditEventsResult *RollupTransferAuditEventsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	args, runAt := nextTransferAuditRollup(server.NowUtc(), rollupTransferAuditEventsResult)
	scheduleRollupTransferAuditEvents(clientSession, tx, args, runAt)
	return nil
}

type RemoveOldAuditNetworkEventsArgs struct {
}

type RemoveOldAuditNetworkEventsResult struct {
}

func ScheduleRemoveOldAuditNetworkEvents(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveOldAuditNetworkEvents,
		&RemoveOldAuditNetworkEventsArgs{},
		clientSession,
		task.RunOnce("remove_old_audit_network_events"),
		task.RunAt(server.NowUtc().Add(1*time.Hour)),
		task.MaxTime(1*time.Hour),
	)
}

func RemoveOldAuditNetworkEvents(
	removeOldAuditNetworkEvents *RemoveOldAuditNetworkEventsArgs,
	clientSession *session.ClientSession,
) (*RemoveOldAuditNetworkEventsResult, error) {
	// batched so the initial backlog drains without one giant delete
	limit := 50000
	var totalRemovedCount int64
	for {
		removedCount := model.RemoveOldAuditNetworkEvents(clientSession.Ctx, server.NowUtc(), limit)
		totalRemovedCount += removedCount
		if removedCount < int64(limit) {
			break
		}
	}
	if 0 < totalRemovedCount {
		glog.Infof("[audit]removed %d old audit network events.\n", totalRemovedCount)
	}
	return &RemoveOldAuditNetworkEventsResult{}, nil
}

func RemoveOldAuditNetworkEventsPost(
	removeOldAuditNetworkEvents *RemoveOldAuditNetworkEventsArgs,
	removeOldAuditNetworkEventsResult *RemoveOldAuditNetworkEventsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveOldAuditNetworkEvents(clientSession, tx)
	return nil
}

type RemoveOldAuditEventsArgs struct {
}

type RemoveOldAuditEventsResult struct {
}

func ScheduleRemoveOldAuditEvents(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveOldAuditEvents,
		&RemoveOldAuditEventsArgs{},
		clientSession,
		task.RunOnce("remove_old_audit_events"),
		task.RunAt(server.NowUtc().Add(1*time.Hour)),
		task.MaxTime(1*time.Hour),
	)
}

// RemoveOldAuditEvents reaps the provider/extender/device/contract audit feeds
// (audit_network_event has its own task). Each is batched so the initial backlog
// drains without one giant delete.
func RemoveOldAuditEvents(
	removeOldAuditEvents *RemoveOldAuditEventsArgs,
	clientSession *session.ClientSession,
) (*RemoveOldAuditEventsResult, error) {
	limit := 50000
	reap := func(name string, remove func(context.Context, time.Time, int) int64) {
		var total int64
		for {
			removedCount := remove(clientSession.Ctx, server.NowUtc(), limit)
			total += removedCount
			if removedCount < int64(limit) {
				break
			}
		}
		if 0 < total {
			glog.Infof("[audit]removed %d old audit %s events.\n", total, name)
		}
	}
	reap("provider", model.RemoveOldAuditProviderEvents)
	reap("extender", model.RemoveOldAuditExtenderEvents)
	reap("device", model.RemoveOldAuditDeviceEvents)
	reap("contract", model.RemoveOldAuditContractEvents)
	return &RemoveOldAuditEventsResult{}, nil
}

func RemoveOldAuditEventsPost(
	removeOldAuditEvents *RemoveOldAuditEventsArgs,
	removeOldAuditEventsResult *RemoveOldAuditEventsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveOldAuditEvents(clientSession, tx)
	return nil
}
