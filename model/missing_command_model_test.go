//go:build sidecar_pending

package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

// DB-backed tests of the missing commands' tally, on a build that links it.

func missingCommandTestText(ctx context.Context, minDay time.Time, maxDay time.Time) string {
	parts := []string{}
	for _, tally := range GetMissingCommandTallies(ctx, minDay, maxDay) {
		parts = append(parts, fmt.Sprintf("%s=%d/%d", tally.Name, tally.MissingCount, tally.ReportCount))
	}
	return strings.Join(parts, " ")
}

// Two reports of a day add up, whatever the time of the day, and an empty one adds nothing; a range of days sums each
// name, the most asked for first, both its ends included.
func TestMissingCommandReportsAddUp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
		// the day is the UTC one, also for a time in another zone
		lateEvening := time.Date(2026, 12, 28, 19, 0, 0, 0, time.FixedZone("synthetic", -5*60*60))
		AddMissingCommands(ctx, day, map[string]int64{"ffmpeg": 3, "jq": 1, MissingCommandOther: 12})
		AddMissingCommands(ctx, day.Add(24*time.Hour-time.Second), map[string]int64{"ffmpeg": 4, "make": 1})
		AddMissingCommands(ctx, day.Add(time.Hour), map[string]int64{})
		AddMissingCommands(ctx, lateEvening, map[string]int64{"jq": 20})

		nextDay := day.AddDate(0, 0, 1)
		for _, c := range []struct {
			minDay time.Time
			maxDay time.Time
			want   string
		}{
			{minDay: day, maxDay: day, want: "other=12/1 ffmpeg=7/2 jq=1/1 make=1/1"},
			{minDay: day.Add(23 * time.Hour), maxDay: day.Add(time.Hour), want: "other=12/1 ffmpeg=7/2 jq=1/1 make=1/1"},
			{minDay: nextDay, maxDay: nextDay, want: "jq=20/1"},
			{minDay: day, maxDay: nextDay, want: "jq=21/2 other=12/1 ffmpeg=7/2 make=1/1"},
			{minDay: day.AddDate(0, 0, -30), maxDay: day.AddDate(0, 0, -1), want: ""},
		} {
			if got := missingCommandTestText(ctx, c.minDay, c.maxDay); got != c.want {
				t.Errorf("%s to %s: %q, want %q", c.minDay, c.maxDay, got, c.want)
			}
		}

		// nothing else is kept of a report
		server.Db(ctx, func(conn server.PgConn) {
			columns := []string{}
			result, err := conn.Query(ctx, `
				SELECT column_name FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'missing_command_tally'
				ORDER BY ordinal_position
			`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var column string
					server.Raise(result.Scan(&column))
					columns = append(columns, column)
				}
			})
			if !slices.Equal(columns, []string{"tally_day", "command_name", "missing_count", "report_count"}) {
				t.Errorf("the tally's columns are %v", columns)
			}
		})
	})
}

// Reports that come at once, naming the same commands in different orders, all count, and none waits on another for good.
func TestMissingCommandReportsAtOnceAllCount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
		const reportCount = 16
		errs := make(chan error, reportCount)
		for range reportCount {
			go func() {
				server.HandleError(func() {
					AddMissingCommands(ctx, day, map[string]int64{"ffmpeg": 1, "jq": 2, "make": 3, MissingCommandOther: 4})
					errs <- nil
				}, func(err error) { errs <- err })
			}()
		}
		for range reportCount {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		if got := missingCommandTestText(ctx, day, day); got != "other=64/16 make=48/16 jq=32/16 ffmpeg=16/16" {
			t.Fatalf("the day holds %q", got)
		}
	})
}

// A day stays through its 400th day after and then goes, in batches, counted under its table; a run whose time is up
// leaves the rest to the next.
func TestRemoveExpiredMissingCommandTalliesKeeps400Days(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultMissingCommandTallySettings()
		if settings.RetentionDays != 400 {
			t.Fatalf("the tally stays %d days", settings.RetentionDays)
		}
		now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
		keptDay := now.AddDate(0, 0, -400)
		names := map[string]int64{"ffmpeg": 1, "jq": 1, "make": 1}
		AddMissingCommands(ctx, now, names)
		AddMissingCommands(ctx, keptDay, names)
		AddMissingCommands(ctx, keptDay.AddDate(0, 0, -1), names)
		AddMissingCommands(ctx, keptDay.AddDate(-1, 0, 0), names)

		counted := testutil.ToFloat64(retentionDeletedRowsCounter.WithLabelValues(RetentionTableMissingCommandTally))
		settings.RetentionBatchSize = 2
		settings.RetentionRunBudget = 0
		if removedCount, more := RemoveExpiredMissingCommandTallies(ctx, now, settings); removedCount != 2 || !more {
			t.Fatalf("a run with no time removed %d, more = %t", removedCount, more)
		}
		settings.RetentionRunBudget = time.Minute
		if removedCount, more := RemoveExpiredMissingCommandTallies(ctx, now, settings); removedCount != 4 || more {
			t.Fatalf("the next run removed %d, more = %t", removedCount, more)
		}
		if removedCount, more := RemoveExpiredMissingCommandTallies(ctx, now, settings); removedCount != 0 || more {
			t.Fatalf("a run with nothing due removed %d, more = %t", removedCount, more)
		}
		if got := testutil.ToFloat64(retentionDeletedRowsCounter.WithLabelValues(RetentionTableMissingCommandTally)) - counted; got != 6 {
			t.Fatalf("%v deletes were counted, want 6", got)
		}
		if got := missingCommandTestText(ctx, keptDay.AddDate(-2, 0, 0), now); got != "ffmpeg=2/2 jq=2/2 make=2/2" {
			t.Fatalf("left: %q", got)
		}
	})
}
