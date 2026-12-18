// Deterministic UTC draws against isolated tables and independent worker
// transactions. No sleep or assumption about which worker commits first.
package model

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// One operation creates real accounts with bound sign-ins and a stable order.
func earlyAccessDrawFixture(t testing.TB, mode string, daily, share, cap, count int) (string, time.Time, []server.Id) {
	t.Helper()
	ctx := t.Context()
	program := earlyAccessTestProgram()
	config, err := ParseEarlyAccessConfig([]byte(fmt.Sprintf(`
programs:
  %s:
    mode: %s
    daily_admit: %d
    random_share_bps: %d
    max_members: %d
    run_at_utc: "15:00"
`, program, mode, daily, share, cap)), DefaultEarlyAccessSettings())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Testing_SetEarlyAccessConfig(config))
	now := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	ids := []server.Id{}
	for i := range count {
		id := server.NewId()
		Testing_CreateNetwork(ctx, id, fmt.Sprintf("participant%d", i), server.NewId())
		earlyAccessTestRequest(t, id, program, now.Add(-time.Hour+time.Duration(i)*time.Minute))
		ids = append(ids, id)
	}
	return program, now, ids
}

// Verify the exact people selected on each path, including the hash input,
// and the no-op on a second worker after the day is complete.
func TestEarlyAccessDailyDrawAndRerun(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program, now, ids := earlyAccessDrawFixture(t, EarlyAccessModeOn, 4, 2500, 12, 7)
		guest, deleted := server.NewId(), server.NewId()
		Testing_CreateLegacyGuestNetwork(ctx, guest, server.NewId())
		for _, id := range []server.Id{guest, deleted} {
			earlyAccessTestRequest(t, id, program, now)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, "UPDATE network_early_access SET request_time=$1 WHERE network_id=$2", now.Add(-2*time.Hour), id))
			})
		}
		run, err := AdmitEarlyAccessDay(ctx, program, now)
		if err != nil || run.Fifo != 3 || run.Random != 1 || run.Finished {
			t.Fatalf("draw %+v, %v", run, err)
		}
		winner := slices.MinFunc(ids[3:], func(a, b server.Id) int {
			hash := func(id server.Id) [32]byte {
				return sha256.Sum256(append(append(id.Bytes(), 0), now.Format(time.DateOnly)...))
			}
			x, y := hash(a), hash(b)
			return slices.Compare(x[:], y[:])
		})
		again, err := AdmitEarlyAccessDay(ctx, program, now.Add(time.Hour))
		if err != nil || !again.Finished || again.Fifo != 3 || again.Random != 1 {
			t.Fatalf("rerun %+v, %v", again, err)
		}
		for i, id := range append(ids, guest, deleted) {
			want := ""
			if i < 3 {
				want = EarlyAccessAdmitPathDailyFifo
			} else if id == winner {
				want = EarlyAccessAdmitPathDailyRandom
			}
			if row := GetNetworkEarlyAccess(ctx, id, program); row.AdmitPath != want {
				t.Errorf("position %d: %q, want %q", i+1, row.AdmitPath, want)
			}
		}
	})
}

// Simulate a worker that left an incomplete run row and one admission.
// Two contenders can finish that day only once and neither exceeds the cap.
func TestEarlyAccessUnfinishedDayAndTwoWorkers(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program, now, ids := earlyAccessDrawFixture(t, EarlyAccessModeOn, 3, 0, 4, 6)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO early_access_run(program,run_date,mode,config_digest,start_time)
                VALUES ($1,$2::timestamp::date,'on',$3,$2)`, program, now, EarlyAccess().Program(program).Digest()))
		})
		earlyAccessTestAdmit(t, ids[0], program, EarlyAccessAdmitPathDailyFifo, now, now)
		start := make(chan struct{})
		runs := make(chan *EarlyAccessRun, 2)
		for range 2 {
			go func() {
				<-start
				result, err := AdmitEarlyAccessDay(ctx, program, now)
				if err != nil {
					t.Errorf("worker: %v", err)
				}
				runs <- result
			}()
		}
		close(start)
		first, second := <-runs, <-runs
		if first == nil || second == nil || first.Finished == second.Finished || first.Fifo != 3 || second.Fifo != 3 {
			t.Fatalf("workers %+v, %+v", first, second)
		}
		for i, id := range ids {
			if GetNetworkEarlyAccess(ctx, id, program).Admitted() != (i < 3) {
				t.Fatalf("wrong admission at %d", i)
			}
		}
		later := now.AddDate(0, 0, 3)
		run, err := AdmitEarlyAccessDay(ctx, program, later)
		if err != nil || run.Fifo != 1 || run.Random != 0 {
			t.Fatalf("capped draw %+v, %v", run, err)
		}
		pause, ok := GetEarlyAccessPause(ctx, program, later)
		if !ok || !pause.Paused || pause.Reason != EarlyAccessPauseReasonCapacity {
			t.Fatalf("capacity pause %+v", pause)
		}
		run, err = AdmitEarlyAccessDay(ctx, program, later.AddDate(0, 0, 1))
		if err != nil || run.Fifo != 0 || !run.Paused {
			t.Fatalf("full draw %+v, %v", run, err)
		}
		server.Db(ctx, func(conn server.PgConn) {
			var count int
			server.Raise(conn.QueryRow(ctx, "SELECT count(*) FROM early_access_run WHERE program=$1", program).Scan(&count))
			if count != 3 {
				t.Fatalf("expected three run dates, got %d", count)
			}
		})
	})
}

// A locked request is skipped. A manual pause and dry-run mode both prevent
// admissions, but only the latter records the would-be draw.
func TestEarlyAccessSkipLockedPauseAndDryRun(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program, now, ids := earlyAccessDrawFixture(t, EarlyAccessModeDryRun, 2, 5000, 5, 4)
		run, err := AdmitEarlyAccessDay(ctx, program, now)
		if err != nil || run.Fifo != 1 || run.Random != 1 {
			t.Fatalf("dry draw %+v, %v", run, err)
		}
		again, err := AdmitEarlyAccessDay(ctx, program, now)
		if err != nil || !again.Finished || again.Fifo != 1 || again.Random != 1 {
			t.Fatalf("stored counts %+v, %v", again, err)
		}
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOn)
		if err := PauseEarlyAccess(ctx, program, EarlyAccessPauseReasonFixing, now); err != nil {
			t.Fatal(err)
		}
		run, err = AdmitEarlyAccessDay(ctx, program, now.AddDate(0, 0, 1))
		if err != nil || !run.Paused || run.Fifo+run.Random != 0 {
			t.Fatalf("paused draw %+v, %v", run, err)
		}
		for _, id := range ids {
			if GetNetworkEarlyAccess(ctx, id, program).Admitted() {
				t.Fatal("dry or paused draw admitted someone")
			}
		}
		if err := ResumeEarlyAccess(ctx, program, now); err != nil {
			t.Fatal(err)
		}
		held := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, "SELECT 1 FROM network_early_access WHERE network_id=$1 FOR UPDATE", ids[0]))
				close(held)
				<-release
			})
		}()
		<-held
		run, err = AdmitEarlyAccessDay(ctx, program, now.AddDate(0, 0, 2))
		close(release)
		<-done
		if err != nil || run.Fifo != 3 || GetNetworkEarlyAccess(ctx, ids[0], program).Admitted() {
			t.Fatalf("locked draw %+v, %v", run, err)
		}
	})
}

// An injected failure on the final run update must roll back both the
// selected row and the claim. A subsequent worker can still finish the day.
func TestEarlyAccessAdmissionRollback(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program, now, ids := earlyAccessDrawFixture(t, EarlyAccessModeOn, 1, 0, 3, 1)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "ALTER TABLE early_access_run ADD CONSTRAINT reject_finish CHECK(finish_time IS NULL) NOT VALID"))
		})
		failure := server.HandleError(func() { _, _ = AdmitEarlyAccessDay(ctx, program, now) })
		if failure == nil {
			t.Fatal("failed finish was reported as success")
		}
		if GetNetworkEarlyAccess(ctx, ids[0], program).Admitted() {
			t.Fatal("admission survived failed finish")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			var count int
			server.Raise(tx.QueryRow(ctx, "SELECT count(*) FROM early_access_run WHERE program=$1", program).Scan(&count))
			if count != 0 {
				t.Fatal("run claim survived rollback")
			}
			server.RaisePgResult(tx.Exec(ctx, "ALTER TABLE early_access_run DROP CONSTRAINT reject_finish"))
		})
		run, err := AdmitEarlyAccessDay(ctx, program, now)
		if err != nil || run.Fifo != 1 || run.Finished {
			t.Fatalf("retry %+v, %v", run, err)
		}
	})
}

// An operator's pause commits before the waiting worker acquires the
// program lock. Its scheduled draw must see that pause on the first try.
func TestEarlyAccessDrawReadsCommittedPause(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program, now, ids := earlyAccessDrawFixture(t, EarlyAccessModeOn, 1, 0, 2, 1)
		reason := EarlyAccessPauseReasonReview
		var run *EarlyAccessRun
		var err error
		earlyAccessAfterProgramCommit(t, program, func(tx server.PgTx) {
			setEarlyAccessPauseInTx(ctx, tx, program, &reason, now)
		}, func() {
			run, err = AdmitEarlyAccessDay(ctx, program, now)
		})
		if err != nil || run == nil || !run.Paused || run.Fifo != 0 || run.Random != 0 || GetNetworkEarlyAccess(ctx, ids[0], program).Admitted() {
			t.Fatalf("waiting draw missed the committed pause: %+v %v", run, err)
		}
	})
}
