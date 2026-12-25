package work

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/task"

	// "github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/session"
)

type RemoveOldClientReliabilityStatsArgs struct {
}

type RemoveOldClientReliabilityStatsResult struct {
}

func ScheduleRemoveOldClientReliabilityStats(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveOldClientReliabilityStats,
		&RemoveOldClientReliabilityStatsArgs{},
		clientSession,
		task.RunOnce("remove_old_client_reliability_stats"),
		task.RunAt(server.NowUtc().Add(1*time.Minute)),
		task.MaxTime(1*time.Hour),
	)
}

func RemoveOldClientReliabilityStats(
	removeOldClientReliabilityStats *RemoveOldClientReliabilityStatsArgs,
	clientSession *session.ClientSession,
) (*RemoveOldClientReliabilityStatsResult, error) {
	// Once client_reliability is partitioned by block range (the
	// `bringyourctl model migrate client-reliability-partition` cutover),
	// retention is partition maintenance: create day partitions ahead of the
	// drain and drop expired ones — no row deletes, no vacuum debt. Before the
	// cutover this falls back to the legacy batch-delete loop, so this build
	// is safe to deploy on either side of the cutover.
	if model.IsClientReliabilityPartitioned(clientSession.Ctx) {
		created, dropped := model.MaintainClientReliabilityPartitions(clientSession.Ctx, server.NowUtc())
		if 0 < len(created) || 0 < len(dropped) {
			glog.Infof("[ncr]partitions created %v, dropped %v\n", created, dropped)
		}
		return &RemoveOldClientReliabilityStatsResult{}, nil
	}

	// client_reliability accumulates one row per connected client per block:
	// a single limit-sized batch per run cannot drain a backlog faster than it
	// grows. Keep deleting batches until the expired backlog is gone or the
	// time budget for this run is spent (the task reschedules a minute after
	// each run either way).
	limit := 50000
	budget := 5 * time.Minute
	endTime := server.NowUtc().Add(budget)
	var totalRemovedCount int64
	for {
		removedCount := model.RemoveOldClientReliabilityStats(clientSession.Ctx, server.NowUtc(), limit)
		totalRemovedCount += removedCount
		if removedCount < int64(limit) || endTime.Before(server.NowUtc()) {
			break
		}
	}
	if 0 < totalRemovedCount {
		glog.Infof("[ncr]removed %d expired client_reliability rows\n", totalRemovedCount)
	}
	return &RemoveOldClientReliabilityStatsResult{}, nil
}

func RemoveOldClientReliabilityStatsPost(
	removeOldClientReliabilityStats *RemoveOldClientReliabilityStatsArgs,
	removeOldClientReliabilityStatsResult *RemoveOldClientReliabilityStatsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveOldClientReliabilityStats(clientSession, tx)
	return nil
}

type UpdateClientReliabilityScoresArgs struct {
}

type UpdateClientReliabilityScoresResult struct {
}

// moved into `UpdateReliabilities`
func ScheduleUpdateClientReliabilityScores(clientSession *session.ClientSession, tx server.PgTx) {
	// task.ScheduleTaskInTx(
	// 	tx,
	// 	UpdateClientReliabilityScores,
	// 	&UpdateClientReliabilityScoresArgs{},
	// 	clientSession,
	// 	task.RunOnce("update_client_reliability_scores"),
	// 	task.RunAt(server.NowUtc().Add(1*time.Minute)),
	// 	task.MaxTime(60*time.Minute),
	// 	task.Priority(task.TaskPriorityFastest),
	// )
}

func UpdateClientReliabilityScores(
	updateClientReliabilityScores *UpdateClientReliabilityScoresArgs,
	clientSession *session.ClientSession,
) (*UpdateClientReliabilityScoresResult, error) {
	// the use case for these stats is match making, which values near term data over long term data
	// minTime := server.NowUtc().Add(-15 * time.Minute)
	// maxTime := server.NowUtc()
	// model.UpdateClientReliabilityScores(clientSession.Ctx, minTime, maxTime, false)
	return &UpdateClientReliabilityScoresResult{}, nil
}

func UpdateClientReliabilityScoresPost(
	updateClientReliabilityScores *UpdateClientReliabilityScoresArgs,
	updateClientReliabilityScoresResult *UpdateClientReliabilityScoresResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	// ScheduleUpdateClientReliabilityScores(clientSession, tx)
	return nil
}

type UpdateNetworkReliabilityWindowArgs struct {
}

type UpdateNetworkReliabilityWindowResult struct {
}

// moved into `UpdateReliabilities` and from there into
// `UpdateNetworkReliabilities`, which has its own name: this one completes as a
// no-op, so a worker of an earlier build would end a chain that used it
func ScheduleUpdateNetworkReliabilityWindow(clientSession *session.ClientSession, tx server.PgTx) {
	// task.ScheduleTaskInTx(
	// 	tx,
	// 	UpdateNetworkReliabilityWindow,
	// 	&UpdateNetworkReliabilityWindowArgs{},
	// 	clientSession,
	// 	task.RunOnce("update_network_reliability_window"),
	// 	task.RunAt(server.NowUtc().Add(1*time.Minute)),
	// 	task.MaxTime(30*time.Minute),
	// 	task.Priority(task.TaskPriorityFastest),
	// )
}

func UpdateNetworkReliabilityWindow(
	updateNetworkReliabilityWindow *UpdateNetworkReliabilityWindowArgs,
	clientSession *session.ClientSession,
) (*UpdateNetworkReliabilityWindowResult, error) {
	// minTime := server.NowUtc().Add(-1 * time.Hour)
	// maxTime := server.NowUtc()
	// model.UpdateNetworkReliabilityWindow(clientSession.Ctx, minTime, maxTime, false)
	return &UpdateNetworkReliabilityWindowResult{}, nil
}

func UpdateNetworkReliabilityWindowPost(
	updateNetworkReliabilityWindow *UpdateNetworkReliabilityWindowArgs,
	updateNetworkReliabilityWindowResult *UpdateNetworkReliabilityWindowResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	// ScheduleUpdateNetworkReliabilityWindow(clientSession, tx)
	return nil
}

type UpdateReliabilitiesArgs struct {
	// the start of the location pass's range
	MinTime time.Time `json:"min_time"`
	// the first of the runs in a row whose client scores were disrupted; zero
	// when the last run's were not
	DisruptTime time.Time `json:"disrupt_time,omitzero"`
}

type UpdateReliabilitiesResult struct {
	MaxTime     time.Time `json:"max_time"`
	DisruptTime time.Time `json:"disrupt_time,omitzero"`
	// when the scores this run held can be judged; zero for the usual schedule
	JudgeableTime time.Time `json:"judgeable_time,omitzero"`
}

// Settings of the client reliability task.
type UpdateReliabilitiesSettings struct {
	// The next run comes this long after completion, not after start, so
	// whatever a run does delays the next refresh of the provider list. Client
	// windows are 5 minutes, 1 hour and 12 hours.
	RunInterval time.Duration
	// A run that held scores runs again once they can be judged, but no sooner
	// than this after it completed, two rounds of the rollup: each run starts
	// with a whole location pass.
	MinRerunDelay time.Duration
	// The next run comes early for at most this long from the first run in a
	// row that found client scores disrupted. One gap is an hour at most: past
	// that, scores are held again and again, by a drain that keeps losing
	// blocks or an environment with idle minutes, and the runs go back to
	// their usual schedule until one is settled. Non-positive never runs early.
	MaxDisruptTime time.Duration
	// The location pass reads the connections closed since the last run and
	// this overlap, at least MinLocationWindow.
	LocationWindowOverlap time.Duration
	MinLocationWindow     time.Duration
	// The task's execution bound.
	MaxTime time.Duration
}

func DefaultUpdateReliabilitiesSettings() *UpdateReliabilitiesSettings {
	return &UpdateReliabilitiesSettings{
		RunInterval:           30 * time.Minute,
		MinRerunDelay:         2 * time.Minute,
		MaxDisruptTime:        3 * time.Hour,
		LocationWindowOverlap: 5 * time.Minute,
		MinLocationWindow:     1 * time.Hour,
		MaxTime:               120 * time.Minute,
	}
}

// The next run of a run that completes at completeTime: RunInterval later, or
// as soon before that as the scores it held can be judged.
func (self *UpdateReliabilitiesSettings) nextRunTime(completeTime time.Time, result *UpdateReliabilitiesResult) time.Time {
	nextRunTime := completeTime.Add(self.RunInterval)
	if result.JudgeableTime.IsZero() {
		return nextRunTime
	}
	return server.MinTime(
		nextRunTime,
		server.MaxTime(completeTime.Add(self.MinRerunDelay), result.JudgeableTime),
	)
}

var updateReliabilitiesDisruptedRunsCounter = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_update_reliabilities_disrupted_runs_total",
	Help: "UpdateReliabilities runs that left client scores held, or judged across a gap in the drain, for a next run that can come early",
})

func init() {
	prometheus.MustRegister(updateReliabilitiesDisruptedRunsCounter)
}

func ScheduleUpdateReliabilities(clientSession *session.ClientSession, tx server.PgTx, minTime time.Time) {
	settings := DefaultUpdateReliabilitiesSettings()
	scheduleUpdateReliabilities(
		clientSession,
		tx,
		&UpdateReliabilitiesArgs{MinTime: minTime},
		settings,
		server.NowUtc().Add(settings.RunInterval),
	)
}

func scheduleUpdateReliabilities(
	clientSession *session.ClientSession,
	tx server.PgTx,
	args *UpdateReliabilitiesArgs,
	settings *UpdateReliabilitiesSettings,
	runAt time.Time,
) {
	task.ScheduleTaskInTx(
		tx,
		UpdateReliabilities,
		args,
		clientSession,
		task.RunOnce("update_reliabilities"),
		task.RunAt(runAt),
		task.MaxTime(settings.MaxTime),
		task.Priority(task.TaskPriorityFastest),
	)
}

// Updates the location reliabilities and the client scores, in that order: one
// run at a time, so every score has one writer. They are what the provider list
// reads, and the next refresh waits for this run to complete, so nothing of
// another reader or of another length runs here: the network reliabilities are
// UpdateNetworkReliabilities. After a gap in the drain
// (model.ClientReliabilityPass) the next run comes as soon as the scores this
// one held can be judged.
func UpdateReliabilities(
	updateReliabilities *UpdateReliabilitiesArgs,
	clientSession *session.ClientSession,
) (*UpdateReliabilitiesResult, error) {
	settings := DefaultUpdateReliabilitiesSettings()
	maxTime := server.NowUtc()
	minTime := server.MinTime(
		maxTime.Add(-settings.MinLocationWindow),
		updateReliabilities.MinTime.Add(-settings.LocationWindowOverlap),
	)
	// as of this run, should it be disrupted
	disruptTime := updateReliabilities.DisruptTime
	if disruptTime.IsZero() {
		disruptTime = maxTime
	}
	runEarly := maxTime.Sub(disruptTime) < settings.MaxDisruptTime

	// the location reliabilities read the live connection tables, not the
	// drained blocks, so they update regardless of the rollup state
	model.UpdateClientLocationReliabilities(clientSession.Ctx, minTime, maxTime)

	result := &UpdateReliabilitiesResult{
		MaxTime: maxTime,
	}

	// the window and score computations read the drained blocks: wait for the
	// redis->pg rollup to be live rather than recompute over windows that
	// drift away from the present while the drain is down
	if !model.ClientReliabilityRollupSynced(clientSession.Ctx, maxTime) {
		glog.Infof("[ncr]reliability rollup is stale; waiting to update the reliability stats\n")
		result.DisruptTime = disruptTime
		if runEarly {
			// every score is held; look again once the drain could be back
			result.JudgeableTime = maxTime.Add(model.ReliabilityRollupStaleAfter)
		}
		return result, nil
	}

	// Each running window remains checkpointed; all client scores commit together.
	pass := model.UpdateClientReliabilityScoresCheckpointed(clientSession.Ctx, maxTime)
	if pass.Disrupted() {
		result.DisruptTime = disruptTime
		if runEarly {
			glog.Infof("[ncr]client scores disrupted since %s\n", disruptTime.Format(time.RFC3339))
			updateReliabilitiesDisruptedRunsCounter.Inc()
			result.JudgeableTime = pass.JudgeableTime()
		}
	}
	return result, nil
}

func UpdateReliabilitiesPost(
	updateReliabilities *UpdateReliabilitiesArgs,
	updateReliabilitiesResult *UpdateReliabilitiesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	settings := DefaultUpdateReliabilitiesSettings()
	scheduleUpdateReliabilities(
		clientSession,
		tx,
		&UpdateReliabilitiesArgs{
			MinTime:     updateReliabilitiesResult.MaxTime,
			DisruptTime: updateReliabilitiesResult.DisruptTime,
		},
		settings,
		settings.nextRunTime(server.NowUtc(), updateReliabilitiesResult),
	)
	return nil
}

type UpdateNetworkReliabilitiesArgs struct {
	// the start of the range of blocks whose buckets are updated
	MinTime time.Time `json:"min_time"`
}

type UpdateNetworkReliabilitiesResult struct {
	MaxTime time.Time `json:"max_time"`
}

// Settings of the network reliability task.
type UpdateNetworkReliabilitiesSettings struct {
	// The next run comes this long after completion, not after start: a run
	// that re-anchors the seven days takes over an hour
	// (model.ClientReliabilitySettings), any other a few minutes.
	RunInterval time.Duration
	// The buckets are updated over the time since the last run and this
	// overlap, at least MinWindow.
	WindowOverlap time.Duration
	MinWindow     time.Duration
	// A new chain's first run comes this long after the worker start that seeds
	// it. Until the roll is over a worker of an earlier build can still update
	// the same windows within UpdateReliabilities, and does not wait for this
	// chain's writes.
	SeedDelay time.Duration
	// A new chain's first range starts this long before it was seeded: back
	// over the last network stage of an earlier build, whose run could take two
	// hours and be cut short by the roll.
	SeedWindow time.Duration
	// The task's execution bound. Only the network's own charts wait for it.
	MaxTime time.Duration
}

func DefaultUpdateNetworkReliabilitiesSettings() *UpdateNetworkReliabilitiesSettings {
	return &UpdateNetworkReliabilitiesSettings{
		RunInterval:   30 * time.Minute,
		WindowOverlap: 5 * time.Minute,
		MinWindow:     1 * time.Hour,
		SeedDelay:     3 * time.Hour,
		SeedWindow:    3 * time.Hour,
		MaxTime:       4 * time.Hour,
	}
}

// Seeds the chain at a worker start. A queued run keeps its args and its time.
func ScheduleUpdateNetworkReliabilities(clientSession *session.ClientSession, tx server.PgTx) {
	settings := DefaultUpdateNetworkReliabilitiesSettings()
	now := server.NowUtc()
	scheduleUpdateNetworkReliabilities(
		clientSession,
		tx,
		&UpdateNetworkReliabilitiesArgs{MinTime: now.Add(-settings.SeedWindow)},
		settings,
		now.Add(settings.SeedDelay),
	)
}

func scheduleUpdateNetworkReliabilities(
	clientSession *session.ClientSession,
	tx server.PgTx,
	args *UpdateNetworkReliabilitiesArgs,
	settings *UpdateNetworkReliabilitiesSettings,
	runAt time.Time,
) {
	task.ScheduleTaskInTx(
		tx,
		UpdateNetworkReliabilities,
		args,
		clientSession,
		task.RunOnce("update_network_reliabilities"),
		task.RunAt(runAt),
		task.MaxTime(settings.MaxTime),
	)
}

// Updates the seven-day network window, its scores and the network buckets.
// Its own chain, because the provider list waits for UpdateReliabilities and
// must not wait for the re-anchor of seven days of blocks. The two chains write
// different windows and different tables, so they run side by side.
func UpdateNetworkReliabilities(
	updateNetworkReliabilities *UpdateNetworkReliabilitiesArgs,
	clientSession *session.ClientSession,
) (*UpdateNetworkReliabilitiesResult, error) {
	settings := DefaultUpdateNetworkReliabilitiesSettings()
	maxTime := server.NowUtc()
	// a stale rollup has nothing new to read; the next run covers the range
	if !model.ClientReliabilityRollupSynced(clientSession.Ctx, maxTime) {
		glog.Infof("[ncr]reliability rollup is stale; waiting to update the network reliabilities\n")
		return &UpdateNetworkReliabilitiesResult{MaxTime: updateNetworkReliabilities.MinTime}, nil
	}
	minTime := server.MinTime(
		maxTime.Add(-settings.MinWindow),
		updateNetworkReliabilities.MinTime.Add(-settings.WindowOverlap),
	)
	model.UpdateNetworkReliabilityRunningCheckpointed(clientSession.Ctx, maxTime)
	model.UpdateNetworkReliabilityWindow(clientSession.Ctx, minTime, maxTime, false)
	return &UpdateNetworkReliabilitiesResult{MaxTime: maxTime}, nil
}

func UpdateNetworkReliabilitiesPost(
	updateNetworkReliabilities *UpdateNetworkReliabilitiesArgs,
	updateNetworkReliabilitiesResult *UpdateNetworkReliabilitiesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	settings := DefaultUpdateNetworkReliabilitiesSettings()
	scheduleUpdateNetworkReliabilities(
		clientSession,
		tx,
		&UpdateNetworkReliabilitiesArgs{MinTime: updateNetworkReliabilitiesResult.MaxTime},
		settings,
		server.NowUtc().Add(settings.RunInterval),
	)
	return nil
}

// RollupClientReliabilityStats drains the per-block redis reliability
// counters (written by the connection announce hot path) into
// `client_reliability` and advances the drain high-water mark. It runs
// continuously (rescheduled a minute after each completion) so pg lags the
// hot path by only a couple of blocks.

type RollupClientReliabilityStatsArgs struct {
}

type RollupClientReliabilityStatsResult struct {
}

func ScheduleRollupClientReliabilityStats(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RollupClientReliabilityStats,
		&RollupClientReliabilityStatsArgs{},
		clientSession,
		task.RunOnce("rollup_client_reliability_stats"),
		task.RunAt(server.NowUtc().Add(1*time.Minute)),
		task.MaxTime(15*time.Minute),
		task.Priority(task.TaskPriorityFastest),
	)
}

func RollupClientReliabilityStats(
	rollupClientReliabilityStats *RollupClientReliabilityStatsArgs,
	clientSession *session.ClientSession,
) (*RollupClientReliabilityStatsResult, error) {
	model.RollupClientReliabilityStats(
		clientSession.Ctx,
		server.NowUtc(),
	)
	return &RollupClientReliabilityStatsResult{}, nil
}

func RollupClientReliabilityStatsPost(
	rollupClientReliabilityStats *RollupClientReliabilityStatsArgs,
	rollupClientReliabilityStatsResult *RollupClientReliabilityStatsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRollupClientReliabilityStats(clientSession, tx)
	return nil
}

type RemoveOldNetworkReliabilityWindowArgs struct {
}

type RemoveOldNetworkReliabilityWindowResult struct {
}

func ScheduleRemoveOldNetworkReliabilityWindow(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveOldNetworkReliabilityWindow,
		&RemoveOldNetworkReliabilityWindowArgs{},
		clientSession,
		task.RunOnce("remove_old_network_reliability_window"),
		task.RunAt(server.NowUtc().Add(1*time.Minute)),
		task.MaxTime(1*time.Hour),
	)
}

func RemoveOldNetworkReliabilityWindow(
	removeOldNetworkReliabilityWindow *RemoveOldNetworkReliabilityWindowArgs,
	clientSession *session.ClientSession,
) (*RemoveOldNetworkReliabilityWindowResult, error) {
	limit := 500000
	model.RemoveOldNetworkReliabilityWindow(clientSession.Ctx, server.NowUtc(), limit)
	return &RemoveOldNetworkReliabilityWindowResult{}, nil
}

func RemoveOldNetworkReliabilityWindowPost(
	removeOldNetworkReliabilityWindow *RemoveOldNetworkReliabilityWindowArgs,
	removeOldNetworkReliabilityWindowResult *RemoveOldNetworkReliabilityWindowResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveOldNetworkReliabilityWindow(clientSession, tx)
	return nil
}

type RefreshCountryReliabilityMultipliersArgs struct {
}

type RefreshCountryReliabilityMultipliersResult struct {
}

// Seeds the weekly chain only when it has no task, so a deploy never moves a
// queued refresh: a new chain's first run starts after FirstRunDelay, and
// every later run is queued by its predecessor.
func ScheduleRefreshCountryReliabilityMultipliers(clientSession *session.ClientSession, tx server.PgTx) {
	settings := model.DefaultCountryReliabilityMultiplierSettings()
	task.ScheduleTaskInTxIfAbsent(
		tx,
		RefreshCountryReliabilityMultipliers,
		&RefreshCountryReliabilityMultipliersArgs{},
		clientSession,
		task.RunOnce("refresh_country_reliability_multipliers"),
		task.RunAt(server.NowUtc().Add(settings.FirstRunDelay)),
		task.MaxTime(settings.MaxTime),
	)
}

// The country reliability multipliers' owner since USDC payouts ended
// (model.RefreshCountryReliabilityMultipliers).
func RefreshCountryReliabilityMultipliers(
	refreshCountryReliabilityMultipliers *RefreshCountryReliabilityMultipliersArgs,
	clientSession *session.ClientSession,
) (*RefreshCountryReliabilityMultipliersResult, error) {
	if _, err := model.RefreshCountryReliabilityMultipliers(clientSession.Ctx, server.NowUtc(), model.DefaultCountryReliabilityMultiplierSettings()); err != nil {
		return nil, err
	}
	return &RefreshCountryReliabilityMultipliersResult{}, nil
}

// Queues the next refresh a period later.
func RefreshCountryReliabilityMultipliersPost(
	refreshCountryReliabilityMultipliers *RefreshCountryReliabilityMultipliersArgs,
	refreshCountryReliabilityMultipliersResult *RefreshCountryReliabilityMultipliersResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	settings := model.DefaultCountryReliabilityMultiplierSettings()
	task.ScheduleTaskInTx(
		tx,
		RefreshCountryReliabilityMultipliers,
		&RefreshCountryReliabilityMultipliersArgs{},
		clientSession,
		task.RunOnce("refresh_country_reliability_multipliers"),
		task.RunAt(server.NowUtc().Add(settings.Period)),
		task.MaxTime(settings.MaxTime),
	)
	return nil
}

// The rows of network_client_location_reliability past their windows go
// (model.RemoveOldClientLocationReliabilities; owner 2026-11-16, "11 days
// except top-level"): every row 31 days after its last refresh, and the rows
// of children and gone clients after 11 days, the latter at the pace and under
// the off switch of the brake `{client_location_reliability_retention}control`.
// Each run continues the walk from where the last stopped, with the cursor in
// its args; a pending run keeps its args when a taskworker start schedules the
// chain again. The schedule is the model settings'.
type RemoveOldClientLocationReliabilitiesArgs struct {
	Cursor model.ClientLocationReliabilityRetentionCursor `json:"cursor"`
}

type RemoveOldClientLocationReliabilitiesResult struct {
	Cursor model.ClientLocationReliabilityRetentionCursor `json:"cursor"`
	More   bool                                           `json:"more"`
}

func ScheduleRemoveOldClientLocationReliabilities(clientSession *session.ClientSession, tx server.PgTx) {
	settings := model.DefaultClientLocationReliabilityRetentionSettings()
	scheduleRemoveOldClientLocationReliabilities(clientSession, tx, &RemoveOldClientLocationReliabilitiesArgs{}, settings, server.NowUtc().Add(settings.StartDelay))
}

func scheduleRemoveOldClientLocationReliabilities(
	clientSession *session.ClientSession,
	tx server.PgTx,
	args *RemoveOldClientLocationReliabilitiesArgs,
	settings *model.ClientLocationReliabilityRetentionSettings,
	runAt time.Time,
) {
	task.ScheduleTaskInTx(
		tx,
		RemoveOldClientLocationReliabilities,
		args,
		clientSession,
		task.RunOnce("remove_old_client_location_reliabilities"),
		task.RunAt(runAt),
		task.MaxTime(settings.TaskMaxTime),
	)
}

func RemoveOldClientLocationReliabilities(
	removeOldClientLocationReliabilities *RemoveOldClientLocationReliabilitiesArgs,
	clientSession *session.ClientSession,
) (*RemoveOldClientLocationReliabilitiesResult, error) {
	report, cursor := model.RemoveOldClientLocationReliabilities(
		clientSession.Ctx,
		server.NowUtc(),
		removeOldClientLocationReliabilities.Cursor,
		model.DefaultClientLocationReliabilityRetentionSettings(),
	)
	if 0 < report.TrimmedCount || 0 < report.RemovedCount {
		glog.Infof(
			"[nclr]trimmed %d rows past 31 days; removed %d of %d rows examined past 11 days (ended %s)\n",
			report.TrimmedCount,
			report.RemovedCount,
			report.ExaminedCount,
			report.Stop,
		)
	}
	return &RemoveOldClientLocationReliabilitiesResult{
		Cursor: cursor,
		More:   report.More,
	}, nil
}

// A run that left work behind continues after the settings' MoreInterval.
func RemoveOldClientLocationReliabilitiesPost(
	removeOldClientLocationReliabilities *RemoveOldClientLocationReliabilitiesArgs,
	removeOldClientLocationReliabilitiesResult *RemoveOldClientLocationReliabilitiesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	settings := model.DefaultClientLocationReliabilityRetentionSettings()
	runAt := server.NowUtc().Add(settings.RunInterval)
	if removeOldClientLocationReliabilitiesResult.More {
		runAt = server.NowUtc().Add(settings.MoreInterval)
	}
	scheduleRemoveOldClientLocationReliabilities(
		clientSession,
		tx,
		&RemoveOldClientLocationReliabilitiesArgs{Cursor: removeOldClientLocationReliabilitiesResult.Cursor},
		settings,
		runAt,
	)
	return nil
}
