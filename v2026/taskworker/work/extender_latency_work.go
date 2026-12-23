package work

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// Retention of the provider latency attestations
// (connect/DESIGNNOTES4.md §3). A row is a measurement of a path on a day;
// after the retention it describes nothing current and goes. The table lives
// only as long as the latency report does, one release beside the ping report
// (connect/GEOMAP.md D14); the pings' own day-long sweep is
// ping_retention_work.go.

// Tunables of the sweep.
type RemoveOldExtenderLatenciesSettings struct {
	// how often the sweep runs
	RunTimeout time.Duration
}

// Hourly.
func DefaultRemoveOldExtenderLatenciesSettings() *RemoveOldExtenderLatenciesSettings {
	return &RemoveOldExtenderLatenciesSettings{
		RunTimeout: 1 * time.Hour,
	}
}

// The sweep takes no arguments: its cut is the report's retention from now.
type RemoveOldExtenderLatenciesArgs struct {
}

// What one sweep removed.
type RemoveOldExtenderLatenciesResult struct {
	RemovedCount int `json:"removed"`
	// the session uses whose kept place this run removed
	// (session.ReplaceKeptSessionUsePlacesAfterTheMigration)
	ReplacedSessionUseCount int64 `json:"replaced_session_uses"`
	// what the extender directory's history retention cut
	// (model.RemoveExpiredNetworkExtenderHistory)
	ExtenderHistory *model.NetworkExtenderHistoryCuts `json:"extender_history,omitempty"`
}

// Schedules the next sweep one run timeout from now, once per chain.
func ScheduleRemoveOldExtenderLatencies(clientSession *session.ClientSession, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveOldExtenderLatencies,
		&RemoveOldExtenderLatenciesArgs{},
		clientSession,
		task.RunOnce("remove_old_extender_latencies"),
		task.RunAt(server.NowUtc().Add(DefaultRemoveOldExtenderLatenciesSettings().RunTimeout)),
	)
}

// Removes the attestations older than the latency report's retention, the
// gated tier's release ledger rows past their tables' windows and the
// extender directory's history past its readers' (owner 2026-12-12), and
// replaces the ledger rows that keep a client's country, and the places the
// session uses kept in Redis.
func RemoveOldExtenderLatencies(
	_ *RemoveOldExtenderLatenciesArgs,
	clientSession *session.ClientSession,
) (*RemoveOldExtenderLatenciesResult, error) {
	now := server.NowUtc()
	minCreateTime := now.Add(-controller.DefaultExtenderLatencyReportSettings().Retention)
	removedCount := model.RemoveOldNetworkExtenderLatencies(clientSession.Ctx, minCreateTime)
	// the gated tier's release ledger, each table past the window its reader
	// counts it in; its deleted rows are counted by table
	model.RemoveExpiredNetworkExtenderReleases(clientSession.Ctx, now)
	// and its rows the release before kept with a client's country, replaced
	// by the split's counts once that release may no longer run
	model.ReplaceKeptExtenderCountriesAfterTheMigration(clientSession.Ctx)
	// the directory's history: activations, inactive addresses, the publish
	// queue and revoked extenders' places, each past its readers' window, and
	// what the history rows of the release before kept beyond their country
	extenderHistory := model.RemoveExpiredNetworkExtenderHistory(clientSession.Ctx, now)
	// and, once, the places the release before kept with the session uses in
	// Redis, a bounded slice each run until every master is done (owner
	// decision 27, 2026-12-11). A failed slice is retried by the next run,
	// from where it stopped, and fails nothing else here.
	replacedSessionUseCount, err := session.ReplaceKeptSessionUsePlacesAfterTheMigration(clientSession.Ctx, session.DefaultSessionUsePlacesSettings())
	if err != nil {
		glog.Errorf("[extender]the places of the session uses were not all removed this run: %s\n", err)
	}
	return &RemoveOldExtenderLatenciesResult{
		RemovedCount:            removedCount,
		ReplacedSessionUseCount: replacedSessionUseCount,
		ExtenderHistory:         extenderHistory,
	}, nil
}

// Re-arms the chain: the next sweep is scheduled in the same transaction that
// finishes this one.
func RemoveOldExtenderLatenciesPost(
	_ *RemoveOldExtenderLatenciesArgs,
	_ *RemoveOldExtenderLatenciesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	ScheduleRemoveOldExtenderLatencies(clientSession, tx)
	return nil
}
