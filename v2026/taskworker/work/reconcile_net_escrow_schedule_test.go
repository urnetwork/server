package work

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The next run starts 15 minutes after this one started, however short this
// run was, and at once after one that took longer; a run whose start is
// unknown counts as starting at its post. Scheduling 5 minutes after the end
// fails this.
func TestReconcileNetEscrowNextRunStartsFifteenMinutesAfterThisRunStarted(t *testing.T) {
	settings := model.DefaultNetEscrowReconcileSettings()
	if settings.RunStartInterval != 15*time.Minute {
		t.Fatalf("runs start at most every %s, want 15 minutes", settings.RunStartInterval)
	}
	// a run cut off at its limit is over well before the next one is due
	if settings.RunMaxTime <= 0 || settings.RunStartInterval*3/4 < settings.RunMaxTime {
		t.Fatalf("a run may take %s, not well under the %s between two starts", settings.RunMaxTime, settings.RunStartInterval)
	}
	start := time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC)
	cases := []struct {
		result ReconcileNetEscrowResult
		now    time.Time
		want   time.Time
	}{
		// a pass of a minute: 14 minutes after it ended
		{result: ReconcileNetEscrowResult{StartTime: start}, now: start.Add(time.Minute), want: start.Add(15 * time.Minute)},
		// a pass that uses its whole time limit
		{result: ReconcileNetEscrowResult{StartTime: start}, now: start.Add(10 * time.Minute), want: start.Add(15 * time.Minute)},
		// a pass longer than the interval is followed at once
		{result: ReconcileNetEscrowResult{StartTime: start}, now: start.Add(20 * time.Minute), want: start.Add(15 * time.Minute)},
		{result: ReconcileNetEscrowResult{}, now: start.Add(time.Minute), want: start.Add(16 * time.Minute)},
	}
	for i, c := range cases {
		if got := reconcileNetEscrowNextRunAt(&c.result, c.now, settings); !got.Equal(c.want) {
			t.Fatalf("case %d: the next run starts at %s, want %s", i, got, c.want)
		}
	}
}

// Post schedules the next run 15 minutes after this run started, with the run's
// position and its own time limit, and a taskworker scheduling the task again at
// startup changes none of them.
func TestReconcileNetEscrowPostStartsTheNextRunAtMostEvery15Minutes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		key := task.RunOnce("reconcile_net_escrow").String()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, key))
		})
		// a short run that started a minute ago; the database keeps times to
		// the microsecond
		start := server.NowUtc().Add(-time.Minute).Truncate(time.Microsecond)
		after := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(ReconcileNetEscrowPost(&ReconcileNetEscrowArgs{}, &ReconcileNetEscrowResult{After: &after, StartTime: start}, owner, tx))
		})
		read := func() (runAt time.Time, maxTimeSeconds int) {
			var argsJson string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT args_json, run_at, run_max_time_seconds FROM pending_task WHERE run_once_key = $1`, key).Scan(&argsJson, &runAt, &maxTimeSeconds))
			})
			var args ReconcileNetEscrowArgs
			server.Raise(json.Unmarshal([]byte(argsJson), &args))
			if args.After == nil || *args.After != after {
				t.Fatalf("the next run goes on after %v, want %s", args.After, after)
			}
			return
		}
		want := start.Add(15 * time.Minute)
		wantMaxTimeSeconds := int(model.DefaultNetEscrowReconcileSettings().RunMaxTime / time.Second)
		if runAt, maxTimeSeconds := read(); !runAt.Equal(want) || maxTimeSeconds != wantMaxTimeSeconds {
			t.Fatalf("the next run is at %s for at most %d s, want %s for %d s", runAt, maxTimeSeconds, want, wantMaxTimeSeconds)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleReconcileNetEscrow(owner, tx)
		})
		if runAt, maxTimeSeconds := read(); !runAt.Equal(want) || maxTimeSeconds != wantMaxTimeSeconds {
			t.Fatalf("after a startup schedule the next run is at %s for at most %d s, want %s for %d s", runAt, maxTimeSeconds, want, wantMaxTimeSeconds)
		}
	})
}

// A pending run and a result of a build that handed a horizon from run to run
// are read without it, and that build finds none in this build's.
func TestReconcileNetEscrowReadsAPendingRunWithAHorizon(t *testing.T) {
	startTime := time.Date(2026, 12, 15, 1, 30, 0, 0, time.UTC)
	const horizon = `"horizon":{"full_pass_start_time":"2026-12-15T01:12:00Z","ended_before_time":"2026-12-14T01:12:00Z"}`
	var args ReconcileNetEscrowArgs
	server.Raise(json.Unmarshal([]byte(`{`+horizon+`}`), &args))
	if args.After != nil {
		t.Fatalf("a pending run with a horizon goes on after %s, want the start of a round", args.After)
	}
	var result ReconcileNetEscrowResult
	server.Raise(json.Unmarshal([]byte(`{`+horizon+`,"start_time":"2026-12-15T01:30:00Z"}`), &result))
	if !result.StartTime.Equal(startTime) {
		t.Fatalf("the result's start is %s, want %s", result.StartTime, startTime)
	}
	for _, value := range []any{&args, &result} {
		encoded, err := json.Marshal(value)
		server.Raise(err)
		var earlier struct {
			Horizon *struct{} `json:"horizon,omitempty"`
		}
		server.Raise(json.Unmarshal(encoded, &earlier))
		if earlier.Horizon != nil {
			t.Fatalf("%s hands a horizon on", encoded)
		}
	}
}

// The task worker finishes a run that a build with a horizon left pending: it
// checks every current balance and leaves a run of this build's own kind. A run
// with a position checks the balances after it and leaves the start of the next
// round.
func TestReconcileNetEscrowRunsAPendingRunFromItsArguments(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		key := task.RunOnce("reconcile_net_escrow").String()
		clear := func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pending_task WHERE run_once_key = $1`, key))
			})
		}
		now := server.NowUtc()
		balanceIds := []server.Id{}
		for range 2 {
			networkId, contractId := server.NewId(), server.NewId()
			balance := &model.TransferBalance{NetworkId: networkId,
				StartTime: now.Add(-time.Hour), EndTime: now.Add(time.Hour), StartBalanceByteCount: 1000, BalanceByteCount: 1000}
			model.AddTransferBalance(ctx, balance)
			balanceIds = append(balanceIds, balance.BalanceId)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_contract(contract_id,source_id,source_network_id,destination_id,destination_network_id,transfer_byte_count)
					VALUES($1,$2,$2,$3,$3,100)`, contractId, networkId, server.NewId()))
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_escrow(contract_id,balance_id,balance_byte_count) VALUES($1,$2,100)`, contractId, balance.BalanceId))
			})
		}
		slices.SortFunc(balanceIds, server.Id.Cmp)

		for _, c := range []struct {
			name     string
			argsJson string
			// the reservations the run leaves, by balance id
			want []model.ByteCount
		}{
			{"a run with a horizon", `{"horizon":{"full_pass_start_time":"2026-12-15T01:12:00Z","ended_before_time":"2026-12-14T01:12:00Z"}}`, []model.ByteCount{100, 100}},
			{"a run with a position", `{"after":"` + balanceIds[0].String() + `"}`, []model.ByteCount{0, 100}},
			{"a run at the last balance", `{"after":"` + balanceIds[1].String() + `"}`, []model.ByteCount{0, 0}},
		} {
			clear()
			for _, balanceId := range balanceIds {
				model.Testing_DeleteNetEscrow(ctx, balanceId)
			}
			id := task.ScheduleTask(ReconcileNetEscrow, &ReconcileNetEscrowArgs{}, owner, task.RunOnce("reconcile_net_escrow"),
				task.RunAt(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)), task.MaxTime(30*time.Minute))
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE pending_task SET args_json = $2 WHERE task_id = $1`, id, c.argsJson))
			})
			worker := startupClosureWorker(ctx, task.NewTaskTargetWithPost(ReconcileNetEscrow, ReconcileNetEscrowPost))
			finished, retried, posts, err := worker.EvalTasks(1)
			worker.Close()
			if err != nil || len(finished) != 1 || finished[0] != id || len(retried)+len(posts) != 0 {
				t.Fatalf("%s didn't finish: %v %v %v %v", c.name, finished, retried, posts, err)
			}
			for i, balanceId := range balanceIds {
				if byteCount := model.Testing_NetEscrowByteCount(ctx, balanceId); byteCount != c.want[i] {
					t.Fatalf("%s left %d reserved in balance %d, want %d", c.name, byteCount, i, c.want[i])
				}
			}
			var argsJson string
			var maxTimeSeconds int
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT args_json, run_max_time_seconds FROM pending_task WHERE run_once_key = $1`, key).Scan(&argsJson, &maxTimeSeconds))
			})
			if argsJson != "{}" || maxTimeSeconds != int(model.DefaultNetEscrowReconcileSettings().RunMaxTime/time.Second) {
				t.Fatalf("after %s the next run has %s and %d s, want the start of a round with this build's limit", c.name, argsJson, maxTimeSeconds)
			}
		}
		clear()
	})
}
