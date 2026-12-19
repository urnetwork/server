// Closed, private UTC fixtures for the Burner and Bot final readout. No
// test sets a real operator release, uses a customer or reaches a service.
package model

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// This synthetic release has a readout distinct from the daily run time.
func testEarlyAccessReadout(t testing.TB) (*EarlyAccessConfig, *EarlyAccessReadout, string) {
	t.Helper()
	source := "programs:\n  sidecar:\n    mode: off\n    run_at_utc: \"15:00\"\n    final_readout_utc: \"2026-01-15T03:04:05Z\"\n"
	config, err := ParseEarlyAccessConfig([]byte(source), DefaultEarlyAccessSettings())
	if err != nil {
		t.Fatal(err)
	}
	readout := time.Date(2026, 1, 15, 3, 4, 5, 0, time.UTC)
	wake := config.readout(readout)
	if wake == nil || wake.Readout != readout || wake.Program != EarlyAccessProgramSidecar ||
		wake.Due != time.Date(2026, 3, 16, 3, 4, 5, 0, time.UTC) || len(wake.ConfigDigest) != 64 {
		t.Fatalf("missing closed beta deadline %+v", wake)
	}
	return config, wake, source
}

// A disabled, paused or misconfigured beta is never a final readout.
// A pushed test config cannot confer final authority on a public worker.
func TestEarlyAccessReadoutAuthority(t *testing.T) {
	config, wake, source := testEarlyAccessReadout(t)
	if config.readout(wake.Readout.Add(-time.Nanosecond)) != nil ||
		verifiedEarlyAccessReadout(wake, []byte(source), wake.Due) == nil {
		t.Fatal("readout was available before its event or missing at the deadline")
	}
	for _, mode := range []string{EarlyAccessModeOff, EarlyAccessModeOn, EarlyAccessModeDryRun} {
		ordinary, err := ParseEarlyAccessConfig([]byte(earlyAccessTestConfigYaml(mode)), DefaultEarlyAccessSettings())
		if err != nil || ordinary.readout(wake.Due) != nil {
			t.Fatal("ordinary program scheduled retention", mode, err)
		}
	}
	for _, invalid := range []string{
		"", "2026-01-15", "2026-02-31T03:04:05Z", "0001-01-01T00:00:00Z",
		"2026-01-15T03:04:05.9Z", "2026-01-15T03:04:05+00:00", "2026-01-15T03:04:05-05:00",
		"2026-01-15T03:04:05Z ", "9999-12-31T00:00:00Z",
	} {
		bad := strings.Replace(source, wake.Readout.Format(time.RFC3339), invalid, 1)
		if parsed, err := ParseEarlyAccessConfig([]byte(bad), DefaultEarlyAccessSettings()); err == nil || parsed.readout(wake.Due) != nil {
			t.Errorf("accepted invalid readout %q", invalid)
		}
	}
	for _, candidate := range []string{
		"", "programs: [", source + "---\nprograms: {}\n",
		strings.Replace(source, "sidecar:", "other:", 1),
		strings.Replace(source, "off", "on", 1),
		strings.Replace(source, "off", "dry_run", 1),
		strings.Replace(source, "15:00", "16:00", 1),
		strings.Replace(source, "03:04:05Z", "03:04:06Z", 1),
		source + "    final_readout_utc: null\n",
	} {
		if verifiedEarlyAccessReadout(wake, []byte(candidate), wake.Due) != nil {
			t.Fatal("changed or invalid authority retained an old wake-up")
		}
	}
	settings := DefaultEarlyAccessSettings()
	settings.ReadoutRetention = time.Second
	reconfigured, err := ParseEarlyAccessConfig([]byte(source), settings)
	if err != nil || reconfigured.readout(wake.Readout) == nil || reconfigured.readout(wake.Readout).Due != wake.Due {
		t.Fatal("an injected duration changed the approved date", err)
	}
	defer Testing_SetEarlyAccessConfig(config)()
	if CurrentEarlyAccessReadout() != nil {
		t.Fatal("an in-process setting authorized retention")
	}
	got, err := RetireEarlyAccess(t.Context(), wake)
	if err != nil || got == nil || got.Completed {
		t.Fatal("an injected task or fixture authorized retirement", got, err)
	}
}

// No missing, early, altered, revoked or canceled input opens a transaction.
func TestEarlyAccessReadoutRefusals(t *testing.T) {
	_, wake, _ := testEarlyAccessReadout(t)
	current := func() *EarlyAccessReadout { return wake }
	now := func() time.Time { return wake.Due }
	for _, change := range []func(*EarlyAccessReadout){
		func(w *EarlyAccessReadout) { w.Program = "other" },
		func(w *EarlyAccessReadout) { w.ConfigDigest = "" },
		func(w *EarlyAccessReadout) { w.ConfigDigest = strings.Repeat("f", 64) },
		func(w *EarlyAccessReadout) { w.Due = w.Due.Add(-time.Second) },
		func(w *EarlyAccessReadout) { w.Readout = w.Readout.Add(-time.Hour); w.Due = w.Due.Add(-time.Hour) },
	} {
		stale := *wake
		change(&stale)
		if got, err := retireEarlyAccess(t.Context(), &stale, current, now); err != nil || got.Completed {
			t.Fatal("accepted stale wake", got, err)
		}
	}
	early := func() time.Time { return wake.Due.Add(-time.Nanosecond) }
	if got, err := retireEarlyAccess(t.Context(), wake, current, early); err != nil || got.Completed {
		t.Fatal("deleted early", got, err)
	}
	if got, err := retireEarlyAccess(t.Context(), wake, func() *EarlyAccessReadout { return nil }, now); err != nil || got.Completed {
		t.Fatal("task became its own authority", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := retireEarlyAccess(ctx, wake, current, now); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("retirement ignored cancellation", got, err)
	}
}

// Exercise all three paths, both event boundaries, changing account state,
// and a second worker. Leave, account and aggregate state must be independent.
func TestEarlyAccessReadoutRetiredCohort(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, wake, _ := testEarlyAccessReadout(t)
		program := wake.Program
		earlyAccessTestOpenProgram(t, program, EarlyAccessModeOn)
		first := wake.Readout.Add(-time.Hour)
		later := wake.Readout.Add(time.Microsecond)
		waiting, fifo, random, manual := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		rejoined, admittedLater, manualLater, left := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, manual, "retained-operator-account", server.NewId())
		for _, id := range []server.Id{fifo, random, rejoined, admittedLater, left} {
			earlyAccessTestRequest(t, id, program, first)
		}
		earlyAccessTestRequest(t, waiting, program, wake.Readout)
		earlyAccessTestAdmit(t, fifo, program, EarlyAccessAdmitPathDailyFifo, first, first.Add(time.Minute))
		earlyAccessTestAdmit(t, random, program, EarlyAccessAdmitPathDailyRandom, first, wake.Readout)
		earlyAccessTestAdmit(t, manual, program, EarlyAccessAdmitPathManual, first, wake.Readout)
		earlyAccessTestAdmit(t, manualLater, program, EarlyAccessAdmitPathManual, later, later)
		earlyAccessTestAdmit(t, admittedLater, program, EarlyAccessAdmitPathDailyFifo, later, later)
		if LeaveNetworkEarlyAccess(ctx, rejoined, program) == nil || LeaveNetworkEarlyAccess(ctx, left, program) == nil {
			t.Fatal("leave failed")
		}
		earlyAccessTestRequest(t, rejoined, program, later)
		other := earlyAccessTestProgram()
		earlyAccessTestAdmit(t, manual, other, EarlyAccessAdmitPathManual, first, first)
		reason := EarlyAccessPauseReasonReview
		setEarlyAccessPause(ctx, program, &reason, first)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "INSERT INTO early_access_run(program,run_date,mode,config_digest,start_time,admitted_manual_count) VALUES ($1,$2,'on',$3,$4,1)", program, first, wake.ConfigDigest, first))
		})
		earlyAccessWaitingCache.invalidate(program)
		if waitingCount, ok := GetEarlyAccessWaiting(ctx, program, wake.Due); !ok || waitingCount != 2 {
			t.Fatal("wrong initial queue", waitingCount)
		}
		current := func() *EarlyAccessReadout { return wake }
		clock := func() time.Time { return wake.Due }
		got, err := retireEarlyAccess(ctx, wake, current, clock)
		if err != nil || got == nil || !got.Completed || got.Waiting != 1 || got.Admitted != 3 || got.Manual != 1 {
			t.Fatal("wrong cohort at the deadline", got, err)
		}
		if waitingCount, ok := GetEarlyAccessWaiting(ctx, program, wake.Due); !ok || waitingCount != 1 {
			t.Fatal("stale count after retirement", waitingCount)
		}
		for _, id := range []server.Id{waiting, fifo, random, manual, left} {
			if GetNetworkEarlyAccess(ctx, id, program) != nil {
				t.Fatal("old row survived or a departed network reappeared")
			}
		}
		for _, id := range []server.Id{admittedLater, manualLater} {
			if row := GetNetworkEarlyAccess(ctx, id, program); row == nil || !row.Admitted() {
				t.Fatal("newer membership lost")
			}
		}
		if row := GetNetworkEarlyAccess(ctx, rejoined, program); row == nil || row.State != EarlyAccessStateWaitlisted {
			t.Fatal("a later request disappeared")
		}
		if row := GetNetworkEarlyAccess(ctx, manual, other); row == nil || !row.Admitted() {
			t.Fatal("another program changed")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			var count int
			var exists bool
			server.Raise(tx.QueryRow(ctx, "SELECT admitted_manual_count, EXISTS(SELECT 1 FROM network WHERE network_id=$2) FROM early_access_run WHERE program=$1", program, manual).Scan(&count, &exists))
			if count != 1 || !exists || !GetEarlyAccessPauseInTx(ctx, tx, program).Paused {
				t.Fatal("lost aggregate, account or pause")
			}
		}, server.OptReadOnly())
		if again, err := retireEarlyAccess(ctx, wake, current, clock); err != nil || again == nil || *again != (EarlyAccessRetentionResult{Completed: true}) {
			t.Fatal("repeated retirement changed rows", again, err)
		}
	})
}

// A later admission committed while the retirement worker waits for the
// shared lock wins. A release revoked during the delete rolls back in full.
func TestEarlyAccessReadoutConcurrency(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, wake, _ := testEarlyAccessReadout(t)
		earlyAccessTestOpenProgram(t, wake.Program, EarlyAccessModeOn)
		id, second := server.NewId(), server.NewId()
		earlyAccessTestRequest(t, id, wake.Program, wake.Readout.Add(-time.Hour))
		earlyAccessTestRequest(t, second, wake.Program, wake.Readout)
		clock := func() time.Time { return wake.Due.Add(3 * time.Hour) }
		calls := 0
		revoked := func() *EarlyAccessReadout {
			calls++
			if calls == 3 {
				return nil
			}
			return wake
		}
		if got, err := retireEarlyAccess(ctx, wake, revoked, clock); err != nil || got.Completed || calls != 3 ||
			GetNetworkEarlyAccess(ctx, id, wake.Program) == nil || GetNetworkEarlyAccess(ctx, second, wake.Program) == nil {
			t.Fatal("a withdrawn readout deleted rows", got, calls, err)
		}
		// Stop the caller at the post-delete authority check. No partial
		// receipt or accepted cleanup may escape transaction cancellation.
		stopCtx, stop := context.WithCancel(ctx)
		defer stop()
		calls = 0
		canceled := func() *EarlyAccessReadout {
			calls++
			if calls == 3 {
				stop()
			}
			return wake
		}
		stopped := server.HandleError(func() { _, _ = retireEarlyAccess(stopCtx, wake, canceled, clock) })
		if stopped == nil || calls != 3 || GetNetworkEarlyAccess(ctx, id, wake.Program) == nil || GetNetworkEarlyAccess(ctx, second, wake.Program) == nil {
			t.Fatal("canceled retirement changed rows", stopped, calls)
		}
		var result *EarlyAccessRetentionResult
		var retireErr error
		earlyAccessAfterProgramCommit(t, wake.Program, func(tx server.PgTx) {
			after := wake.Readout.Add(time.Second)
			_, _, err := admitNetworkEarlyAccessInTx(ctx, tx, id, wake.Program, EarlyAccessAdmitPathDailyFifo, after, after)
			server.Raise(err)
		}, func() {
			result, retireErr = retireEarlyAccess(ctx, wake, func() *EarlyAccessReadout { return wake }, clock)
		})
		if retireErr != nil || result == nil || !result.Completed || result.Waiting != 1 || result.Admitted != 0 ||
			!GetNetworkEarlyAccess(ctx, id, wake.Program).Admitted() || GetNetworkEarlyAccess(ctx, second, wake.Program) != nil {
			t.Fatal("a stale snapshot removed a later admission or missed the retired row", result, retireErr)
		}
	})
}
