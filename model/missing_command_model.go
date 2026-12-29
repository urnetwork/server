package model

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// The commands that scripts asked `ur bash` for and that it doesn't have, so that we know what to add (sidecar
// DESIGN-COMPUTE §61.4, CO-235). missing_command_tally counts them by day and name, and nothing in it says who
// reported. A name gets here only if it is on the public list of known commands; the caller
// (controller/missing_command_controller.go) counts any other as MissingCommandOther and drops it.

// The row that counts every name that isn't on the list.
const MissingCommandOther = "other"

// Tunables of the tally.
type MissingCommandTallySettings struct {
	// A day's counts go this many days after it: 400, so that a year can be compared with the one before. Positive.
	RetentionDays int
	// Rows one maintenance transaction deletes. Positive.
	RetentionBatchSize int
	// How long one run deletes before it leaves the rest to the next one. Positive.
	RetentionRunBudget time.Duration
}

// A new instance on every call.
func DefaultMissingCommandTallySettings() *MissingCommandTallySettings {
	return &MissingCommandTallySettings{
		RetentionDays:      400,
		RetentionBatchSize: 10000,
		RetentionRunBudget: 30 * time.Second,
	}
}

func missingCommandDay(t time.Time) time.Time {
	return t.UTC().Truncate(24 * time.Hour)
}

// Adds one report to now's day: to each name its count, and one report.
func AddMissingCommands(ctx context.Context, now time.Time, nameCounts map[string]int64) {
	if len(nameCounts) == 0 {
		return
	}
	// in one order, so that two reports at once don't wait on each other's rows
	names := slices.Sorted(maps.Keys(nameCounts))
	counts := make([]int64, 0, len(names))
	for _, name := range names {
		counts = append(counts, nameCounts[name])
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			INSERT INTO missing_command_tally (tally_day, command_name, missing_count, report_count)
			SELECT $1::date, command_name, missing_count, 1
			FROM unnest($2::text[], $3::bigint[]) AS report(command_name, missing_count)
			ON CONFLICT (tally_day, command_name) DO UPDATE SET
				missing_count = missing_command_tally.missing_count + EXCLUDED.missing_count,
				report_count = missing_command_tally.report_count + EXCLUDED.report_count
			`,
			missingCommandDay(now),
			names,
			counts,
		))
	}, server.TxReadCommitted)
}

// One name's counts, summed over days.
type MissingCommandTally struct {
	// a known command, or MissingCommandOther
	Name string
	// how often scripts asked for it
	MissingCount int64
	// in how many reports, of which a device sends one a day
	ReportCount int64
}

// The names missing from minDay to maxDay, both included, the most asked for first.
func GetMissingCommandTallies(ctx context.Context, minDay time.Time, maxDay time.Time) []*MissingCommandTally {
	tallies := []*MissingCommandTally{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT command_name, sum(missing_count)::bigint, sum(report_count)::bigint
			FROM missing_command_tally
			WHERE $1::date <= tally_day AND tally_day <= $2::date
			GROUP BY command_name
			ORDER BY 2 DESC, 1
			`,
			missingCommandDay(minDay),
			missingCommandDay(maxDay),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				tally := &MissingCommandTally{}
				server.Raise(result.Scan(&tally.Name, &tally.MissingCount, &tally.ReportCount))
				tallies = append(tallies, tally)
			}
		})
	})
	return tallies
}

// Deletes the days more than the settings' days before now's, and says whether it left some to the next run. A binary
// without the table deletes nothing.
func RemoveExpiredMissingCommandTallies(ctx context.Context, now time.Time, settings *MissingCommandTallySettings) (removedCount int64, more bool) {
	if !server.MissingCommandLinked() {
		return 0, false
	}
	minDay := missingCommandDay(now).AddDate(0, 0, -settings.RetentionDays)
	return removeRetentionBatches(
		ctx,
		RetentionTableMissingCommandTally,
		settings.RetentionBatchSize,
		time.Now().Add(settings.RetentionRunBudget),
		func(tx server.PgTx) int64 {
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
				DELETE FROM missing_command_tally
				WHERE (tally_day, command_name) IN (
					SELECT tally_day, command_name
					FROM missing_command_tally
					WHERE tally_day < $1::date
					ORDER BY tally_day, command_name
					LIMIT $2
				)
				`,
				minDay,
				settings.RetentionBatchSize,
			))
			return tag.RowsAffected()
		},
	)
}
