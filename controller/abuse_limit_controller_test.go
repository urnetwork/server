package controller

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// §21.7's tightening on §21's one path (abuse_limit_controller.go; ABUSE-M5-19), with the real effects and a
// recording mailer, on MG5's and MG1's tables in a build with sidecar_pending.

// pro.yml's numbers the cases read, and a snapshot that never reloads on its own.
func testAbuseLimitControllerSetup(t testing.TB) {
	t.Helper()
	t.Cleanup(model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{
		"evs_closure_bytes_per_day": 64 * 1024 * 1024,
		"evs_closure_bytes_floor":   4 * 1024 * 1024,
		"evs_closure_uploads_per_s": 4,
		"config_statements_per_day": 1000,
	}))
	t.Cleanup(model.Testing_SetNetworkSidecarLimitSettings(&model.NetworkSidecarLimitSettings{SnapshotTtl: time.Hour, ReloadTimeout: 30 * time.Second}))
}

// A reviewed tightening takes the erasers' allowance to the floor and lowers the day's statements, each a row
// citing the case, each action mailed; lifting both clears both rows, and the tier's limits read again.
func TestTightenNetworkLimitWritesRowsALiftClears(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testAbuseLimitControllerSetup(t)
		_, mailer := newTestAbuseDeps(t)
		restoreEffects := SetAbuseEffects(NewAbuseEffects(nil, nil))
		defer restoreEffects()
		networkId, _, caseId := newTestAbuseCase(t, ctx, false)
		reviewerId := server.NewId()

		floor := int64(4 * 1024 * 1024)
		closure, err := TightenNetworkLimit(ctx, reviewerId, caseId, server.NewId(), "evs_closure_bytes_per_day", floor, "review of the closure growth")
		if err != nil || !closure.Applied || !closure.Mailed {
			t.Fatalf("%+v, %v", closure, err)
		}
		statements, err := TightenNetworkLimit(ctx, reviewerId, caseId, server.NewId(), "config_statements_per_day", 2, "review of the closure growth")
		if err != nil || !statements.Applied {
			t.Fatalf("%+v, %v", statements, err)
		}
		limits := model.NetworkSidecarLimits(ctx, networkId)
		if limits.Limit("evs_closure_bytes_per_day") != floor || limits.Limit("config_statements_per_day") != 2 {
			t.Fatalf("limits read %d and %d", limits.Limit("evs_closure_bytes_per_day"), limits.Limit("config_statements_per_day"))
		}
		rows, err := model.GetNetworkSidecarLimitRows(ctx, networkId)
		if err != nil || len(rows) != 2 {
			t.Fatalf("rows %+v, %v", rows, err)
		}
		for _, row := range rows {
			if row.Reason != model.AbuseLimitReason(caseId) {
				t.Fatalf("a row cites %q", row.Reason)
			}
		}
		mailed := mailer.mailed()
		if len(mailed) != 2 {
			t.Fatalf("%d records mailed", len(mailed))
		}
		record, err := ParseAbuseRecord(mailed[0], testAbuseRecordMacKey)
		if err != nil || record.Kind != model.AbuseActionKindLimitTighten || record.Target != model.AbuseLimitTightenTarget("evs_closure_bytes_per_day", floor) {
			t.Fatalf("the record %+v, %v", record, err)
		}

		for _, tightening := range []*AbuseActionResult{closure, statements} {
			lift, err := LiftNetworkLimit(ctx, reviewerId, caseId, tightening.Action.ActionId, server.NewId(), false, "the network fixed it")
			if err != nil || !lift.Applied || !lift.Mailed {
				t.Fatalf("the lift %+v, %v", lift, err)
			}
		}
		if rows, _ := model.GetNetworkSidecarLimitRows(ctx, networkId); len(rows) != 0 {
			t.Fatalf("rows after the lifts %+v", rows)
		}
		limits = model.NetworkSidecarLimits(ctx, networkId)
		if limits.Limit("evs_closure_bytes_per_day") != 64*1024*1024 || limits.Limit("config_statements_per_day") != 1000 {
			t.Fatal("the tier's limits do not read again")
		}
	})
}

// The staff kind refuses each row QUOTA refuses, recording nothing: a floor or pacing row, an allowance under the
// floor, a key §21 does not tighten, a forwarding key; and is the reviewer's alone.
func TestLimitTightenStaffKindRefusesBeforeRecording(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testAbuseLimitControllerSetup(t)
		newTestAbuseDeps(t)
		restoreEffects := SetAbuseEffects(NewAbuseEffects(nil, nil))
		defer restoreEffects()
		networkId, _, caseId := newTestAbuseCase(t, ctx, false)
		reviewer := &AbuseStaff{ReviewerId: server.NewId(), Roles: []AbuseStaffRole{AbuseStaffRoleReviewer}}
		legal := &AbuseStaff{ReviewerId: server.NewId(), Roles: []AbuseStaffRole{AbuseStaffRoleLegal}}
		body := func(limitKey string, limitValue int64) []byte {
			return []byte(`{"kind":"limit_tighten","case_id":"` + caseId.String() + `","limit_key":"` + limitKey + `","limit_value":` + strconv.FormatInt(limitValue, 10) + `,"reason":"review"}`)
		}
		if _, err := AbuseStaffAction(ctx, legal, body("config_statements_per_day", 2)); !errors.Is(err, ErrAbuseStaffRoleRefused) {
			t.Fatalf("legal tightens: %v", err)
		}
		for _, refused := range []struct {
			limitKey   string
			limitValue int64
		}{
			{"evs_closure_bytes_floor", 4 * 1024 * 1024},
			{"evs_closure_uploads_per_s", 1},
			{"evs_closure_bytes_per_day", 4*1024*1024 - 1},
			{"storage", 1},
			{"forwarding_bytes_per_day", 0},
		} {
			if _, err := AbuseStaffAction(ctx, reviewer, body(refused.limitKey, refused.limitValue)); !errors.Is(err, model.ErrAbuseLimitRefused) {
				t.Errorf("%s=%d: %v", refused.limitKey, refused.limitValue, err)
			}
		}
		if actions := model.GetAbuseCaseActions(ctx, caseId); len(actions) != 0 {
			t.Fatalf("a refused row recorded %d actions", len(actions))
		}
		if rows, _ := model.GetNetworkSidecarLimitRows(ctx, networkId); len(rows) != 0 {
			t.Fatalf("a refused row wrote %+v", rows)
		}
		// the generic action kind refuses a tightening the model refuses too
		if _, err := ApplyAbuseAction(ctx, &model.AbuseActionArgs{
			ActionId:   server.NewId(),
			CaseId:     caseId,
			Kind:       model.AbuseActionKindLimitTighten,
			Target:     model.AbuseLimitTightenTarget("evs_closure_bytes_floor", 1),
			ReviewerId: &reviewer.ReviewerId,
		}); !errors.Is(err, model.ErrAbuseLimitRefused) {
			t.Fatalf("a floor row on the action path: %v", err)
		}
		allowed, err := AbuseStaffAction(ctx, reviewer, body("evs_closure_bytes_per_day", 4*1024*1024))
		if err != nil || !allowed.Result.(*AbuseStaffActionResult).Applied {
			t.Fatalf("the floor itself: %+v, %v", allowed, err)
		}
	})
}

// A second case against the network of newTestAbuseCase.
func newTestAbuseLimitCase(t testing.TB, ctx context.Context, networkId server.Id) (caseId server.Id) {
	t.Helper()
	var err error
	server.Tx(ctx, func(tx server.PgTx) {
		caseId, _, err = model.OpenAbuseCaseInTx(ctx, tx, &model.AbuseCaseArgs{
			NetworkId:     &networkId,
			Category:      model.AbuseCategoryOther,
			Target:        model.AbuseTarget{Kind: model.AbuseTargetKindNetwork, Name: networkId.String()},
			ReporterClass: model.AbuseReporterClassStaff,
			JoinKind:      model.AbuseJoinKindNetwork,
			JoinKey:       networkId.String(),
		}, server.NowUtc(), model.DefaultAbuseSettings())
	})
	if err != nil {
		t.Fatal(err)
	}
	return caseId
}

// Tightens the day's statements under a case, and answers the action.
func testTightenStatements(t testing.TB, ctx context.Context, caseId server.Id, limitValue int64) *AbuseActionResult {
	t.Helper()
	result, err := TightenNetworkLimit(ctx, server.NewId(), caseId, server.NewId(), "config_statements_per_day", limitValue, "review")
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// The network's one limit row is limitValue under the case; no row for a limitValue of 0.
func requireTestLimitRow(t testing.TB, ctx context.Context, networkId server.Id, limitValue int64, caseId server.Id) {
	t.Helper()
	rows, err := model.GetNetworkSidecarLimitRows(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	if limitValue == 0 && len(rows) == 0 {
		return
	}
	if len(rows) != 1 || rows[0].LimitValue != limitValue || rows[0].Reason != model.AbuseLimitReason(caseId) {
		texts := []string{}
		for _, row := range rows {
			texts = append(texts, row.LimitKey+"="+strconv.FormatInt(row.LimitValue, 10)+" "+row.Reason)
		}
		t.Fatalf("rows %v, want %d under %s", texts, limitValue, caseId)
	}
}

// A tightening whose effect was owed until a newer one came writes no older limit over the newer one's when the pass runs
// it, and takes the row at that one's lift.
func TestOwedTighteningLeavesANewerOnesLimit(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testAbuseLimitControllerSetup(t)
		effects, _ := newTestAbuseDeps(t)
		effects.err = errors.New("synthetic effect failure")
		networkId, _, firstCaseId := newTestAbuseCase(t, ctx, false)
		secondCaseId := newTestAbuseLimitCase(t, ctx, networkId)

		if first := testTightenStatements(t, ctx, firstCaseId, 20); first.Applied {
			t.Fatal("the first tightening's effect ran")
		}
		restoreEffects := SetAbuseEffects(NewAbuseEffects(nil, nil))
		defer restoreEffects()
		second := testTightenStatements(t, ctx, secondCaseId, 2)
		requireTestLimitRow(t, ctx, networkId, 2, secondCaseId)
		if pass := testRunAbuseActionPass(ctx); pass.AppliedCount != 1 || pass.OwedCount != 0 {
			t.Fatalf("the pass %+v", pass)
		}
		requireTestLimitRow(t, ctx, networkId, 2, secondCaseId)
		if lift, err := LiftNetworkLimit(ctx, server.NewId(), secondCaseId, second.Action.ActionId, server.NewId(), false, "fixed"); err != nil || !lift.Applied {
			t.Fatalf("the lift %+v, %v", lift, err)
		}
		requireTestLimitRow(t, ctx, networkId, 20, firstCaseId)
	})
}

// A tightening that comes while another's lift runs, or is lifted as the row is given back to it, is what the row ends
// as: the row is read again after each write.
func TestTighteningsLimitFollowsWhatStandsMeanwhile(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testAbuseLimitControllerSetup(t)
		newTestAbuseDeps(t)
		restoreEffects := SetAbuseEffects(NewAbuseEffects(nil, nil))
		defer restoreEffects()
		networkId, _, firstCaseId := newTestAbuseCase(t, ctx, false)
		secondCaseId := newTestAbuseLimitCase(t, ctx, networkId)
		lift := func(caseId server.Id, actionId server.Id) {
			t.Helper()
			if result, err := LiftNetworkLimit(ctx, server.NewId(), caseId, actionId, server.NewId(), false, "fixed"); err != nil || !result.Applied {
				t.Fatalf("the lift %+v, %v", result, err)
			}
		}
		// what stands, and meanwhile once it has been read
		newest := func(meanwhile func()) func() *model.AbuseAction {
			return func() *model.AbuseAction {
				standing := newestStandingAbuseLimitTighten(ctx, networkId, "config_statements_per_day", server.Id{})
				if run := meanwhile; run != nil {
					meanwhile = nil
					run()
				}
				return standing
			}
		}

		// the same case tightens again between the lift's read and its clear, which takes a row that cites the case
		first := testTightenStatements(t, ctx, firstCaseId, 20)
		lift(firstCaseId, first.Action.ActionId)
		var again *AbuseActionResult
		if err := settleAbuseLimitTighten(ctx, networkId, first.Action, newest(func() {
			again = testTightenStatements(t, ctx, firstCaseId, 5)
		})); err != nil {
			t.Fatal(err)
		}
		requireTestLimitRow(t, ctx, networkId, 5, firstCaseId)

		// the one that still stands is lifted between the read and the write that gives it the row
		second := testTightenStatements(t, ctx, secondCaseId, 2)
		if err := settleAbuseLimitTighten(ctx, networkId, nil, newest(func() {
			lift(secondCaseId, second.Action.ActionId)
			lift(firstCaseId, again.Action.ActionId)
		})); err != nil {
			t.Fatal(err)
		}
		requireTestLimitRow(t, ctx, networkId, 0, firstCaseId)
	})
}

// A later case's tightening of a key takes the row, and its lift gives the row back to the earlier one, which still
// stands: the limit goes to the tier's only when the last tightening is lifted.
func TestLiftNetworkLimitKeepsAnotherStandingTightening(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		testAbuseLimitControllerSetup(t)
		newTestAbuseDeps(t)
		restoreEffects := SetAbuseEffects(NewAbuseEffects(nil, nil))
		defer restoreEffects()
		networkId, _, firstCaseId := newTestAbuseCase(t, ctx, false)
		secondCaseId := newTestAbuseLimitCase(t, ctx, networkId)
		reviewerId := server.NewId()
		tighten := func(caseId server.Id, limitValue int64) server.Id {
			t.Helper()
			result, err := TightenNetworkLimit(ctx, reviewerId, caseId, server.NewId(), "config_statements_per_day", limitValue, "review")
			if err != nil || !result.Applied {
				t.Fatalf("%+v, %v", result, err)
			}
			return result.Action.ActionId
		}
		lift := func(caseId server.Id, actionId server.Id) {
			t.Helper()
			if result, err := LiftNetworkLimit(ctx, reviewerId, caseId, actionId, server.NewId(), false, "fixed"); err != nil || !result.Applied {
				t.Fatalf("the lift %+v, %v", result, err)
			}
		}
		requireLimit := func(want int64, caseId server.Id) {
			t.Helper()
			rows, err := model.GetNetworkSidecarLimitRows(ctx, networkId)
			if err != nil || len(rows) != 1 || rows[0].LimitValue != want || rows[0].Reason != model.AbuseLimitReason(caseId) {
				t.Fatalf("rows %+v, %v, want %d under the standing case", rows, err, want)
			}
		}
		first := tighten(firstCaseId, 20)
		second := tighten(secondCaseId, 2)
		requireLimit(2, secondCaseId)
		lift(secondCaseId, second)
		requireLimit(20, firstCaseId)
		third := tighten(firstCaseId, 5)
		requireLimit(5, firstCaseId)
		// the row is a later tightening's, so an earlier one's lift leaves it
		lift(firstCaseId, first)
		requireLimit(5, firstCaseId)
		lift(firstCaseId, third)
		if rows, _ := model.GetNetworkSidecarLimitRows(ctx, networkId); len(rows) != 0 {
			t.Fatalf("rows after the last lift %+v", rows)
		}
	})
}
