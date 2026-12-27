package work

// The closed-connection sweep's task (model.SweepClosedConnectionDependents;
// owner decision 65, 2026-12-13). A connection's row is deleted as it closes,
// and this task deletes its location, latency and speed rows after: it runs
// every 30 seconds, each run walks the three tables for at most 20 seconds and
// hands its cursor to the next, so a closed connection's rows go within about
// a minute while a pass takes seconds. The lag gauge is the longest a closed
// connection's row can have waited, at each run's end; the last run's time
// shows a sweep that stopped running.
//
// Every label is a bounded enum: the three tables.

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

const (
	// the wait between the end of one run and the start of the next
	sweepClosedConnectionDependentsInterval = 30 * time.Second
	// bounds a stranded claim if a worker dies mid-run: a run walks for at
	// most its 20 second budget
	sweepClosedConnectionDependentsMaxTime = 2 * time.Minute
)

var closedConnectionDependentsDeletedCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "closed_connection_dependents_deleted_total",
	Help:      "Location, latency and speed rows of closed connections the closed-connection sweep deleted, by table",
}, []string{"table"})

var closedConnectionDependentsLagGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "closed_connection_dependents_sweep_lag_seconds",
	Help:      "The longest a closed connection's location, latency or speed row can have waited for the closed-connection sweep, at its latest run's end: the time since its last complete pass began",
})

var closedConnectionDependentsLastRunGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "closed_connection_dependents_sweep_last_run_timestamp_seconds",
	Help:      "When the closed-connection sweep's latest run on this process ended, in Unix seconds",
})

var closedConnectionDependentsPassGauge = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "taskworker",
	Name:      "closed_connection_dependents_sweep_pass_seconds",
	Help:      "How long the closed-connection sweep's last complete pass over the location, latency and speed tables took",
})

func init() {
	prometheus.MustRegister(
		closedConnectionDependentsDeletedCounter,
		closedConnectionDependentsLagGauge,
		closedConnectionDependentsLastRunGauge,
		closedConnectionDependentsPassGauge,
	)
}

type SweepClosedConnectionDependentsArgs struct {
	// where the previous run stopped; the zero value starts a pass
	Cursor model.ClosedConnectionDependentsCursor `json:"cursor"`
}

type SweepClosedConnectionDependentsResult struct {
	// rows deleted, by table
	DeletedCounts map[string]int64 `json:"deleted_counts,omitempty"`
	// where this run stopped, handed by Post to the next run
	Cursor model.ClosedConnectionDependentsCursor `json:"cursor"`
	// this run finished a pass
	PassDone bool `json:"pass_done"`
	// a lock the sweep could not skip ended this run early
	LockTimedOut bool `json:"lock_timed_out,omitempty"`
	// the pass's length, once done
	PassSeconds float64 `json:"pass_seconds,omitempty"`
	// the longest a closed connection's row can have waited, at this run's end
	LagSeconds float64 `json:"lag_seconds"`
}

// ScheduleSweepClosedConnectionDependents starts the sweep's chain now, from a
// fresh pass. A chain already scheduled keeps its run (task.RunOnce).
func ScheduleSweepClosedConnectionDependents(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleSweepClosedConnectionDependents(clientSession, tx, model.ClosedConnectionDependentsCursor{}, server.NowUtc())
}

func scheduleSweepClosedConnectionDependents(
	clientSession *session.ClientSession,
	tx server.PgTx,
	cursor model.ClosedConnectionDependentsCursor,
	runAt time.Time,
) {
	task.ScheduleTaskInTx(
		tx,
		SweepClosedConnectionDependents,
		&SweepClosedConnectionDependentsArgs{
			Cursor: cursor,
		},
		clientSession,
		task.RunOnce("sweep_closed_connection_dependents"),
		task.RunAt(runAt),
		task.MaxTime(sweepClosedConnectionDependentsMaxTime),
	)
}

// SweepClosedConnectionDependents runs one bounded walk of the sweep and
// records its deletions and lag.
func SweepClosedConnectionDependents(
	args *SweepClosedConnectionDependentsArgs,
	clientSession *session.ClientSession,
) (*SweepClosedConnectionDependentsResult, error) {
	sweep := model.SweepClosedConnectionDependents(
		clientSession.Ctx,
		args.Cursor,
		model.DefaultClosedConnectionDependentsSweepSettings(),
		server.NowUtc,
	)
	for table, count := range sweep.DeletedCounts {
		closedConnectionDependentsDeletedCounter.WithLabelValues(table).Add(float64(count))
	}
	closedConnectionDependentsLagGauge.Set(sweep.Lag.Seconds())
	closedConnectionDependentsLastRunGauge.SetToCurrentTime()
	result := &SweepClosedConnectionDependentsResult{
		DeletedCounts: sweep.DeletedCounts,
		Cursor:        sweep.Cursor,
		PassDone:      sweep.PassDone,
		LockTimedOut:  sweep.LockTimedOut,
		LagSeconds:    sweep.Lag.Seconds(),
	}
	if sweep.PassDone {
		closedConnectionDependentsPassGauge.Set(sweep.PassDuration.Seconds())
		result.PassSeconds = sweep.PassDuration.Seconds()
	}
	return result, nil
}

// SweepClosedConnectionDependentsPost schedules the next run, from where this
// one stopped.
func SweepClosedConnectionDependentsPost(
	args *SweepClosedConnectionDependentsArgs,
	result *SweepClosedConnectionDependentsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	scheduleSweepClosedConnectionDependents(
		clientSession,
		tx,
		result.Cursor,
		server.NowUtc().Add(sweepClosedConnectionDependentsInterval),
	)
	return nil
}
