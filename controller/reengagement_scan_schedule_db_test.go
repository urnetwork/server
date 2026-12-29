package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The scan visits every stream's candidates one network at a time, so with the
// default limit of a task a day with many candidates could cut it short before
// the last streams. Each way the scan is scheduled gives
// it its own limit, also a scan that an earlier build left pending, whose time
// stays.
func TestReengagementScanIsScheduledWithItsOwnTimeLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		key := task.RunOnce("reengagement_scan").String()
		clear := func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, key))
			})
		}
		pending := func() (runAt time.Time, maxTime time.Duration) {
			server.Db(ctx, func(conn server.PgConn) {
				var seconds int
				server.Raise(conn.QueryRow(ctx, `SELECT run_at, run_max_time_seconds FROM pending_task WHERE run_once_key = $1`, key).Scan(&runAt, &seconds))
				maxTime = time.Duration(seconds) * time.Second
			})
			return
		}
		at := NextReengagementScanAt(server.NowUtc())

		for _, schedule := range []struct {
			name string
			run  func(tx server.PgTx)
		}{
			{"a first scan", func(tx server.PgTx) {
				ScheduleReengagementScan(owner, tx, at)
			}},
			{"the scan after a finished one", func(tx server.PgTx) {
				server.Raise(ReengagementScanPost(&ReengagementScanArgs{}, &ReengagementScanResult{}, owner, tx))
			}},
			{"a scan an earlier build left pending", func(tx server.PgTx) {
				task.ScheduleTaskInTx(tx, ReengagementScan, &ReengagementScanArgs{}, owner, task.RunOnce("reengagement_scan"), task.RunAt(at))
				ScheduleReengagementScan(owner, tx, at.Add(day))
			}},
		} {
			clear()
			server.Tx(ctx, schedule.run)
			runAt, maxTime := pending()
			if maxTime != reengagementScanMaxTime || maxTime <= task.DefaultMaxTime {
				t.Fatalf("%s may take %s, want %s", schedule.name, maxTime, reengagementScanMaxTime)
			}
			// the scan after a finished one is the next 02:30, at or a day after at
			if !runAt.Equal(at) && !runAt.Equal(at.Add(day)) || schedule.name != "the scan after a finished one" && !runAt.Equal(at) {
				t.Fatalf("%s runs at %s, want %s", schedule.name, runAt, at)
			}
		}
		clear()
	})
}

// A scan that stops early, as one cut off at its time limit does, names in one
// line the group it was in and those it did not reach; a finished one does not.
func TestReengagementScanThatStopsNamesTheGroupsItDidNotReach(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		const stopped = "[reengagement]scan stopped in "
		scan := func(ctx context.Context, streams model.ReengagementStreamsConfig) (text string, err error) {
			defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{Enabled: true, Streams: streams})()
			owner := session.NewLocalClientSession(ctx, "", nil)
			defer owner.Cancel()
			text = captureStripeErrorTextTestLog(t, func() {
				server.HandleError(func() { _, err = ReengagementScan(&ReengagementScanArgs{}, owner) }, func(e error) { err = e })
			})
			return
		}
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		for _, c := range []struct {
			streams model.ReengagementStreamsConfig
			want    string
		}{
			{
				model.ReengagementStreamsConfig{Lapsed: true, NeverActivated: true, Fix: true, Winback: true, Trial: true},
				`"lapsed" after 0s, groups not reached: [never_activated fix winback trial lift_suppressions]`,
			},
			{model.ReengagementStreamsConfig{Fix: true, Trial: true}, `"fix" after 0s, groups not reached: [trial lift_suppressions]`},
			{model.ReengagementStreamsConfig{}, `"lift_suppressions" after 0s, groups not reached: []`},
		} {
			text, err := scan(ended, c.streams)
			if err == nil || strings.Count(text, stopped) != 1 || !strings.Contains(text, stopped+c.want) {
				t.Fatalf("a scan stopped by %v logs %q, want one line with %q", err, text, stopped+c.want)
			}
		}
		if text, err := scan(t.Context(), model.ReengagementStreamsConfig{Lapsed: true}); err != nil || strings.Contains(text, stopped) {
			t.Fatalf("a finished scan (%v) logs %q", err, text)
		}
	})
}
