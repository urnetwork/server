package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/reengagement"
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
			{model.ReengagementStreamsConfig{Trial: true, Outbound: true}, `"trial" after 0s, groups not reached: [outbound lift_suppressions]`},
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

// A scan that is cut off while it opens a network's episode leaves the network
// as it was, and the next scan opens it: one episode with one step, however
// often the scan runs again. An episode left open without its step would never
// send, and would keep the network out of every later one. A network that turns
// product updates off after the scan gets no mail.
func TestReengagementScanCutOffWhileItOpensLeavesTheNetworkToTheNext(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		defer model.Testing_SetReengagementConfig(neverActivatedScanTestConfig())()
		setNeverActivatedStopForTest(false)
		defer model.SetPausedVariantsForTest(nil)
		networkId := neverActivatedScanTestNetwork(ctx, "cut-off", true)

		scan := func(ctx context.Context) (opened int, err error) {
			owner := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
			defer owner.Cancel()
			server.HandleError(func() {
				var result *ReengagementScanResult
				result, err = ReengagementScan(&ReengagementScanArgs{}, owner)
				if err == nil {
					opened = result.Opened[reengagement.StreamNeverActivated]
				}
			}, func(e error) { err = e })
			return
		}
		steps := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM pending_task WHERE function_name LIKE '%ReengagementStep' AND args_json LIKE '%' || $1 || '%'`, networkId.String()).Scan(&count))
			})
			return
		}

		// the scan ends exactly while it schedules the first step
		cutCtx, cut := context.WithCancel(ctx)
		defer cut()
		done := make(chan error, 1)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE pending_task IN ACCESS EXCLUSIVE MODE`))
			go func() {
				_, err := scan(cutCtx)
				done <- err
			}()
			for waiting := false; !waiting; {
				select {
				case err := <-done:
					t.Fatalf("the scan ended before it scheduled a step: %v", err)
				case <-ctx.Done():
					t.Fatal("the scan never scheduled a step")
				case <-time.After(10 * time.Millisecond):
				}
				server.Raise(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = 'pending_task'::regclass AND NOT granted)`).Scan(&waiting))
			}
			cut()
			if err := <-done; err == nil {
				t.Fatal("the cut-off scan finished")
			}
		}, server.OptNoRetry())
		if row := model.GetNetworkReengagement(ctx, networkId); row != nil || steps() != 0 {
			t.Fatalf("the cut-off scan left the episode %+v with %d steps", row, steps())
		}

		for i, want := range []int{1, 0} {
			opened, err := scan(ctx)
			if err != nil || opened != want {
				t.Fatalf("scan %d after the cut opened %d episodes, want %d (%v)", i, opened, want, err)
			}
			if row := model.GetNetworkReengagement(ctx, networkId); row == nil || row.Episode != 1 || steps() != 1 {
				t.Fatalf("scan %d after the cut left the episode %+v with %d steps, want one with one", i, row, steps())
			}
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE account_preferences SET product_updates = false WHERE network_id = $1`, networkId))
		})
		owner := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer owner.Cancel()
		step, err := ReengagementStep(&ReengagementStepArgs{NetworkId: networkId, Episode: 1, Step: reengagement.StepN1}, owner)
		if err != nil || step.Action != reengagement.ActionExit || step.ExitReason != reengagement.ExitOptOut {
			t.Fatalf("the step after product updates went off: %+v, %v", step, err)
		}
		if emails := model.ListNetworkReengagementEmails(ctx, networkId); len(emails) != 0 {
			t.Fatalf("%d emails after product updates went off", len(emails))
		}
		if opened, err := scan(ctx); err != nil || opened != 0 {
			t.Fatalf("a scan opened %d episodes for a network that turned product updates off (%v)", opened, err)
		}
	})
}
