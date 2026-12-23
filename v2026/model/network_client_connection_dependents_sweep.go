package model

// The closed-connection sweep (owner decision 65, 2026-12-13: "build a server
// fix so a closing connection's location/latency/speed rows go in a background
// sweep instead of on every disconnect"). A connection's row is deleted as it
// closes (deleteClosedConnectionsInTx), and its location, latency and speed
// rows, keyed by its connection_id, stay until this sweep finds them without
// their connection: within about a minute on Main, as the taskworker runs it
// every 30 seconds and a pass over the three tables takes seconds, so a row
// waits at most the 30 seconds between runs and about two passes. A
// connection keeps no row once it closes (owner, 2026-12-10); its dependents
// now outlive it by that minute, and in it nothing reads them: every reader of
// a dependent row reaches it through its connection's row, which is gone, and
// a location or measurement write for a closed connection leaves a row only
// this sweep reads. The weekly orphan sweep (SweepOrphanNetworkClientDataFrom)
// still pages the same tables as the safety net it was.
//
// The sweep walks each table in its primary key's order, a slice at a time,
// and deletes the slice's rows whose connection has no row: each slice its own
// short transaction, its rows taken FOR UPDATE SKIP LOCKED under a short lock
// bound, so it never waits on a write of a live connection, and never queues
// writes behind it. One run walks for at most its budget and hands its cursor
// to the next; a lock it cannot skip ends the run, and the next reads the
// slice again.

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The tables of a connection's rows, keyed by its connection_id, in the
// sweep's order. A cursor names a table by its position: keep them stable.
var closedConnectionDependentTables = []string{
	"network_client_location",
	"network_client_latency",
	"network_client_speed",
}

// A slice of a dependent table: its next rows in key order, at most $1 of
// them, from its first row or after the key $2, of which those whose
// connection has no row are locked, skipping any another transaction holds,
// and deleted. Answers the slice's size, how many rows it deleted and its last
// key, NULL for an empty slice.
//
// Every plan stays inside the slice, as the orphan sweeps' do (3747fc63a,
// subscription_orphan_sweep.go): the first slice and the rest are distinct
// statements, so a generic plan keeps the key range rather than filtering
// every earlier key through a boolean cursor test; each slice row is probed
// by its primary key in a fenced lateral, and so is its connection; and the
// delete takes its keys as an array, an index probe whatever the planner
// guesses of the slice's size (TestClosedConnectionDependentsSlicePlansStayInsidePage).
const closedConnectionDependentsSliceSql = `
	WITH slice AS MATERIALIZED (
		SELECT connection_id
		FROM %[1]s
		%[2]s
		ORDER BY connection_id
		LIMIT $1
	), orphan AS MATERIALIZED (
		SELECT matched.connection_id
		FROM slice
		CROSS JOIN LATERAL (
			SELECT sweep_target.connection_id
			FROM %[1]s AS sweep_target
			WHERE
				sweep_target.connection_id = slice.connection_id AND
				NOT EXISTS (
					SELECT 1 FROM network_client_connection
					WHERE network_client_connection.connection_id = sweep_target.connection_id
					LIMIT 1 OFFSET 0
				)
			LIMIT 1 OFFSET 0
			FOR UPDATE OF sweep_target SKIP LOCKED
		) AS matched
	), removed AS (
		DELETE FROM %[1]s AS sweep_delete
		WHERE sweep_delete.connection_id = ANY(ARRAY(SELECT connection_id FROM orphan))
		RETURNING 1
	)
	SELECT
		(SELECT count(*) FROM slice),
		(SELECT count(*) FROM removed),
		(SELECT connection_id FROM slice ORDER BY connection_id DESC LIMIT 1)
`

// The cursor bound of a slice after the first.
const closedConnectionDependentsResumedSliceBound = `WHERE connection_id > $2`

// ClosedConnectionDependentsSweepSettings bound the sweep's runs.
type ClosedConnectionDependentsSweepSettings struct {
	// rows a slice reads, in key order
	SliceSize int
	// the longest a run walks; it starts no slice after this but its first,
	// and hands its cursor to the next run
	RunBudget time.Duration
	// the lock bound of each slice's transaction. Its rows are taken SKIP
	// LOCKED, so a wait is only for a lock the slice cannot skip.
	LockTimeout time.Duration
}

// DefaultClosedConnectionDependentsSweepSettings is Main's: a slice of 2,000
// keys is milliseconds, and a run's 20 seconds is far more than a pass of the
// three tables needs at Main's live connections.
func DefaultClosedConnectionDependentsSweepSettings() *ClosedConnectionDependentsSweepSettings {
	return &ClosedConnectionDependentsSweepSettings{
		SliceSize:   2000,
		RunBudget:   20 * time.Second,
		LockTimeout: time.Second,
	}
}

// ClosedConnectionDependentsCursor is where a pass stands between runs. The
// zero value starts a pass.
type ClosedConnectionDependentsCursor struct {
	// the position of the table in closedConnectionDependentTables
	Table int `json:"table"`
	// the table's last key a slice read; nil at the table's first row
	After *server.Id `json:"after,omitempty"`
	// when the pass began; zero before it did
	PassStartTime time.Time `json:"pass_start_time,omitzero"`
	// when the last complete pass began; zero until one completes
	LastPassStartTime time.Time `json:"last_pass_start_time,omitzero"`
}

// ClosedConnectionDependentsSweepResult is what one run did.
type ClosedConnectionDependentsSweepResult struct {
	// rows deleted, by table
	DeletedCounts map[string]int64
	// where the next run starts; once a pass is done, a new pass
	Cursor ClosedConnectionDependentsCursor
	// the run finished a pass
	PassDone bool
	// a slice's lock bound ended the run before its budget
	LockTimedOut bool
	// how long the pass took, from its first slice to its last, once done
	PassDuration time.Duration
	// the longest a closed connection's row can have waited for the sweep, at
	// the run's end: the time since the last complete pass began, as that pass
	// deleted every row it reached whose connection had closed. Before a pass
	// completes, the time since the first pass began, which does not bound a
	// row left before the sweep started.
	Lag time.Duration
}

// SweepClosedConnectionDependents runs one bounded walk of the closed-
// connection sweep from start, deleting the location, latency and speed rows
// whose connection has no row (see the file header). now is the clock the run
// budget and the pass times read.
func SweepClosedConnectionDependents(
	ctx context.Context,
	start ClosedConnectionDependentsCursor,
	settings *ClosedConnectionDependentsSweepSettings,
	now func() time.Time,
) *ClosedConnectionDependentsSweepResult {
	result := &ClosedConnectionDependentsSweepResult{
		DeletedCounts: map[string]int64{},
	}
	cursor := start
	if cursor.Table < 0 || len(closedConnectionDependentTables) <= cursor.Table {
		// a cursor of another table list starts a pass
		cursor = ClosedConnectionDependentsCursor{
			LastPassStartTime: start.LastPassStartTime,
		}
	}
	if cursor.PassStartTime.IsZero() {
		cursor.PassStartTime = now()
	}
	lagAt := func(at time.Time) time.Duration {
		if cursor.LastPassStartTime.IsZero() {
			return max(0, at.Sub(cursor.PassStartTime))
		}
		return max(0, at.Sub(cursor.LastPassStartTime))
	}
	sliceSize := max(1, settings.SliceSize)
	lockTimeout := max(time.Millisecond, settings.LockTimeout)
	deadline := now().Add(settings.RunBudget)
	for sliceCountOfRun := 0; cursor.Table < len(closedConnectionDependentTables); sliceCountOfRun += 1 {
		// every run reads at least one slice, so a pass always moves on
		if 0 < sliceCountOfRun && !now().Before(deadline) {
			result.Cursor = cursor
			result.Lag = lagAt(now())
			return result
		}
		table := closedConnectionDependentTables[cursor.Table]
		query := fmt.Sprintf(closedConnectionDependentsSliceSql, table, "")
		args := []any{sliceSize}
		if cursor.After != nil {
			query = fmt.Sprintf(closedConnectionDependentsSliceSql, table, closedConnectionDependentsResumedSliceBound)
			args = append(args, *cursor.After)
		}
		var sliceCount int64
		var deletedCount int64
		var lastKey *server.Id
		lockTimedOut := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					if err, ok := r.(error); ok && server.IsLockTimeout(err) {
						lockTimedOut = true
						return
					}
					panic(r)
				}
			}()
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				sliceCount = 0
				deletedCount = 0
				lastKey = nil
				server.Raise(tx.QueryRow(ctx, query, args...).Scan(&sliceCount, &deletedCount, &lastKey))
			}, server.TxReadCommitted, server.TxLockTimeout(lockTimeout))
		}()
		if lockTimedOut {
			// a lock the slice could not skip, such as a schema change's: the
			// next run reads the slice again
			result.LockTimedOut = true
			result.Cursor = cursor
			result.Lag = lagAt(now())
			return result
		}
		result.DeletedCounts[table] += deletedCount
		if sliceCount < int64(sliceSize) || lastKey == nil {
			// the table's end: the next table, from its first row
			cursor = ClosedConnectionDependentsCursor{
				Table:             cursor.Table + 1,
				PassStartTime:     cursor.PassStartTime,
				LastPassStartTime: cursor.LastPassStartTime,
			}
			continue
		}
		cursor.After = lastKey
	}
	end := now()
	result.PassDone = true
	result.PassDuration = max(0, end.Sub(cursor.PassStartTime))
	result.Lag = lagAt(end)
	result.Cursor = ClosedConnectionDependentsCursor{
		LastPassStartTime: cursor.PassStartTime,
	}
	return result
}
