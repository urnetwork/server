// A reviewer can enter only outside the queue. Check the operator decision
// before and after a request crosses the digest confirmation boundary.
package model

import (
	"errors"
	"testing"

	"github.com/urnetwork/server"
)

// A request after a preview takes priority over that stale manual operation.
// Re-previewing cannot bypass the list or advance the person behind it.
func TestEarlyAccessManualAdmissionRespectsQueue(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		program, now, _ := earlyAccessDrawFixture(t, EarlyAccessModeOn, 1, 0, 4, 0)
		reviewer, other := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, reviewer, "review-account", server.NewId())
		Testing_CreateNetwork(ctx, other, "waiting-account", server.NewId())
		op := EarlyAccessOperation{Action: "admit", Program: program, NetworkId: &reviewer, Reason: "review"}
		preview, err := DecideEarlyAccess(ctx, op, now, true, "")
		if err != nil || preview.Committed || preview.Digest == "" {
			t.Fatalf("review preview: %+v %v", preview, err)
		}
		earlyAccessTestRequest(t, reviewer, program, now)
		earlyAccessTestRequest(t, other, program, now)
		if _, err := DecideEarlyAccess(ctx, op, now, false, preview.Digest); err == nil {
			t.Fatal("committed a preview after the reviewer joined the queue")
		}
		if _, err := DecideEarlyAccess(ctx, op, now, true, ""); err == nil {
			t.Error("a new manual preview accepted a waitlisted account")
		}
		for i, id := range []server.Id{reviewer, other} {
			place := GetEarlyAccessPlace(ctx, id, program, now)
			if place == nil || place.Position != int64(i+1) || place.Waiting != 2 {
				t.Fatalf("manual admission changed place %d: %+v", i+1, place)
			}
		}
		run, err := ReviewEarlyAccessDay(ctx, program, now, "")
		if err != nil || run.Manual != 0 || run.Fifo != 1 || run.Finished {
			t.Fatalf("manual refusal changed counts: %+v %v", run, err)
		}
	})
}

// A successful manual review is independent of the draw in both modes.
// Recheck the cap and pause at commit even for a previously valid digest.
func TestEarlyAccessManualReviewInOpenModes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, mode := range []string{EarlyAccessModeDryRun, EarlyAccessModeOn} {
			program, now, _ := earlyAccessDrawFixture(t, mode, 1, 0, 2, 0)
			waiting := server.NewId()
			Testing_CreateNetwork(ctx, waiting, "waiting-"+mode, server.NewId())
			earlyAccessTestRequest(t, waiting, program, now)
			reviewer, staff, other := server.NewId(), server.NewId(), server.NewId()
			Testing_CreateNetwork(ctx, reviewer, "review-"+mode, server.NewId())
			Testing_CreateNetwork(ctx, staff, "staff-"+mode, server.NewId())
			Testing_CreateNetwork(ctx, other, "other-"+mode, server.NewId())
			op := EarlyAccessOperation{Action: "admit", Program: program, NetworkId: &reviewer, Reason: "review"}
			review := func(id *server.Id) string {
				t.Helper()
				op.NetworkId = id
				decision, err := DecideEarlyAccess(ctx, op, now, true, "")
				if err != nil || decision.Digest == "" || decision.Committed {
					t.Fatalf("%s review preview: %+v %v", mode, decision, err)
				}
				return decision.Digest
			}
			digest := review(&reviewer)
			if _, err := DecideEarlyAccess(ctx, op, now, false, ""); !errors.Is(err, ErrEarlyAccessStaleDigest) {
				t.Fatalf("%s missing digest: %v", mode, err)
			}
			if err := PauseEarlyAccess(ctx, program, EarlyAccessPauseReasonReview, now); err != nil {
				t.Fatal(err)
			}
			if _, err := DecideEarlyAccess(ctx, op, now, false, digest); err == nil {
				t.Fatalf("%s ignored pause after preview", mode)
			}
			if err := ResumeEarlyAccess(ctx, program, now); err != nil {
				t.Fatal(err)
			}
			digest = review(&reviewer)
			if decision, err := DecideEarlyAccess(ctx, op, now, false, digest); err != nil || !decision.Committed {
				t.Fatalf("%s review commit: %+v %v", mode, decision, err)
			}
			row, joined, err := RequestNetworkEarlyAccess(ctx, reviewer, program, now)
			if err != nil || joined || !row.Admitted() || row.AdmitPath != EarlyAccessAdmitPathManual || row.RequestTime != nil || row.AdmitRunDate != nil {
				t.Fatalf("%s manual admission lost on request: %+v %v", mode, row, err)
			}
			stale := review(&other)
			run, err := AdmitEarlyAccessDay(ctx, program, now)
			if err != nil || run.Fifo != 1 || run.Manual != 1 || run.Finished {
				t.Fatalf("%s hand admission consumed quota: %+v %v", mode, run, err)
			}
			if GetNetworkEarlyAccess(ctx, waiting, program).Admitted() != (mode == EarlyAccessModeOn) {
				t.Fatalf("%s daily draw ignored mode", mode)
			}
			if mode == EarlyAccessModeDryRun {
				digest = review(&staff)
				if _, err := DecideEarlyAccess(ctx, op, now, false, digest); err != nil {
					t.Fatal(err)
				}
			}
			op.NetworkId = &other
			if _, err := DecideEarlyAccess(ctx, op, now, false, stale); err == nil || GetNetworkEarlyAccess(ctx, other, program) != nil {
				t.Fatalf("%s ignored cap after preview", mode)
			}
			earlyAccessTestOpenProgram(t, program, EarlyAccessModeOff)
			if _, err := DecideEarlyAccess(ctx, op, now, true, ""); !errors.Is(err, ErrEarlyAccessProgramClosed) {
				t.Fatalf("%s disabled program: %v", mode, err)
			}
		}
	})
}

// Neither a matching digest nor a stale transaction snapshot may admit
// someone past a pause or the last place another account just consumed.
func TestEarlyAccessOperatorReadsCommittedLimits(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, limit := range []string{"pause", "capacity"} {
			program, now, _ := earlyAccessDrawFixture(t, EarlyAccessModeDryRun, 1, 0, 1, 0)
			reviewer := server.NewId()
			Testing_CreateNetwork(ctx, reviewer, "review-after-"+limit, server.NewId())
			op := EarlyAccessOperation{Action: "admit", Program: program, NetworkId: &reviewer, Reason: "review"}
			preview, err := DecideEarlyAccess(ctx, op, now, true, "")
			if err != nil || preview == nil || preview.Digest == "" {
				t.Fatalf("review preview: %+v %v", preview, err)
			}
			var decision *EarlyAccessDecision
			earlyAccessAfterProgramCommit(t, program, func(tx server.PgTx) {
				if limit == "pause" {
					reason := EarlyAccessPauseReasonReview
					setEarlyAccessPauseInTx(ctx, tx, program, &reason, now)
					return
				}
				// A member from an earlier UTC day fills the cap, with
				// no write to the current day's aggregate to force a retry.
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_early_access (network_id, program, state, admit_time, admit_path)
					VALUES ($1, $2, 'admitted', $3, 'manual')
				`, server.NewId(), program, now.AddDate(0, 0, -1)))
			}, func() {
				decision, err = DecideEarlyAccess(ctx, op, now, false, preview.Digest)
			})
			if err == nil || decision != nil || GetNetworkEarlyAccess(ctx, reviewer, program) != nil {
				t.Errorf("waiting operator missed the committed %s: %+v %v", limit, decision, err)
			}
		}
	})
}
