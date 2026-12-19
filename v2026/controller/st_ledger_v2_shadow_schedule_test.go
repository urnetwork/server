package controller

// st_ledger_v2_shadow_schedule_test.go — the scheduled shadow close
// (st_ledger_v2_shadow_schedule.go): when each offset before the boundary is
// due, what a run records in the task worker's own read-write process, and
// what the epoch step report says of it.
//
// The root cause these pin (2026-12-14 review, RC1 and A7): the close's build
// ran for the first time inside its own commit window, and the only earlier
// run was an operator's shadow close armed by hand on a Main host for one
// window. A defect present days before the window (epoch 9's binding row, 4.1
// days) was found with four hours left.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func shadowScheduleRow(kind string, status string, reason string, at time.Time) *model.StPublish {
	publish := &model.StPublish{Kind: kind, Status: status, CreateTime: at, UpdateTime: at}
	if reason != "" {
		publish.Error = &reason
	}
	return publish
}

func shadowScheduleDueKind(offset *stLedgerV2ShadowOffset) string {
	if offset == nil {
		return ""
	}
	return offset.kind
}

// Each offset is due from B minus its offset until the next offset is due:
// a run recorded for it, concluded or under way, ends it; a task worker that
// starts late runs only the latest offset due; a pending row left by a run
// that is gone, past the stale bound, makes it due again, as does a row only
// a stopped run left; nothing is due before B-72h or from B on.
func TestStLedgerV2ShadowCloseDueAtEachOffset(t *testing.T) {
	boundary := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	before := func(d time.Duration) time.Time { return boundary.Add(-d) }
	b72 := StLedgerV2UsageStepShadowCloseB72h
	b24 := StLedgerV2UsageStepShadowCloseB24h
	b4 := StLedgerV2UsageStepShadowCloseB4h
	for _, c := range []struct {
		name      string
		now       time.Time
		publishes []*model.StPublish
		want      string
	}{
		{name: "a week ahead", now: before(7 * 24 * time.Hour), want: ""},
		{name: "a minute before B-72h", now: before(72*time.Hour + time.Minute), want: ""},
		{name: "at B-72h", now: before(72 * time.Hour), want: b72},
		{name: "B-72h passed", now: before(60 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusConfirmed, "", before(72*time.Hour))}, want: ""},
		{name: "B-72h failed is not run again", now: before(30 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusFailed, "x", before(72*time.Hour))}, want: ""},
		{name: "B-72h under way", now: before(71 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusPending, "", before(72*time.Hour))}, want: ""},
		{name: "B-72h run gone", now: before(69 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusPending, "", before(72*time.Hour))}, want: b72},
		{name: "only a stopped run's row", now: before(70 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusSkipped, stLedgerV2ShadowCloseStoppedReason, before(72*time.Hour))}, want: b72},
		{name: "only a canceled run's row", now: before(70 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusSkipped, stLedgerV2ShadowCloseCanceledReason, before(72*time.Hour))}, want: b72},
		{name: "started late at B-30h", now: before(30 * time.Hour), want: b72},
		{name: "at B-24h", now: before(24 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusConfirmed, "", before(72*time.Hour))}, want: b24},
		{name: "started late at B-10h skips B-72h", now: before(10 * time.Hour), want: b24},
		{name: "at B-4h", now: before(4 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b24, model.StPublishStatusConfirmed, "", before(24*time.Hour))}, want: b4},
		{name: "B-4h done", now: before(time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b4, model.StPublishStatusConfirmed, "", before(4*time.Hour))}, want: ""},
		{name: "started at B-1h", now: before(time.Hour), want: b4},
		{name: "at B", now: boundary, want: ""},
		{name: "after B", now: boundary.Add(time.Hour), want: ""},
		{name: "other kinds say nothing", now: before(72 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(model.StPublishKindDeposit, model.StPublishStatusConfirmed, "", before(100*time.Hour))}, want: b72},
	} {
		if got := shadowScheduleDueKind(stLedgerV2ShadowCloseDue(c.now, boundary, c.publishes)); got != c.want {
			t.Errorf("%s: due %q, want %q", c.name, got, c.want)
		}
	}
}

// What the step report says of the current epoch's runs: each offset's latest
// concluded run by outcome (a stopped run's skip says nothing), an offset 30
// minutes past due with no run while its window lasts, and the failing run
// while the latest concluded run failed, until a later one passes.
func TestStShadowCloseStatesReportOutcomesOverdueAndFailing(t *testing.T) {
	boundary := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	before := func(d time.Duration) time.Time { return boundary.Add(-d) }
	b72 := StLedgerV2UsageStepShadowCloseB72h
	b24 := StLedgerV2UsageStepShadowCloseB24h
	lines := func(states []*stShadowCloseState) []string {
		out := []string{}
		for _, state := range states {
			if state.outcome != "" {
				out = append(out, state.offset+" "+state.outcome+" "+state.outcomeTime.Format("01-02T15"))
			}
			if !state.overdueFrom.IsZero() {
				out = append(out, state.offset+" overdue "+state.overdueFrom.Format("01-02T15"))
			}
		}
		if failing := stShadowCloseFailing(states); failing != nil {
			out = append(out, "failing "+failing.offset)
		}
		return out
	}
	for _, c := range []struct {
		name      string
		now       time.Time
		publishes []*model.StPublish
		want      []string
	}{
		{name: "nothing due", now: before(80 * time.Hour), want: []string{}},
		{name: "due, inside the grace", now: before(72*time.Hour - 20*time.Minute), want: []string{}},
		{name: "overdue", now: before(71 * time.Hour), want: []string{"B-72h overdue 12-22T18"}},
		{name: "under way is not overdue", now: before(71 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusPending, "", before(72*time.Hour))}, want: []string{}},
		{name: "a stopped run is still overdue", now: before(71 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusSkipped, stLedgerV2ShadowCloseStoppedReason, before(72*time.Hour))}, want: []string{"B-72h overdue 12-22T18"}},
		{name: "a canceled run is still overdue", now: before(71 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusSkipped, stLedgerV2ShadowCloseCanceledReason, before(72*time.Hour))}, want: []string{"B-72h overdue 12-22T18"}},
		{name: "a run canceled after a failure leaves it failing", now: before(60 * time.Hour), publishes: []*model.StPublish{
			shadowScheduleRow(b72, model.StPublishStatusFailed, "B-72h FAIL", before(72*time.Hour)),
			shadowScheduleRow(b72, model.StPublishStatusSkipped, stLedgerV2ShadowCloseCanceledReason, before(71*time.Hour)),
		}, want: []string{"B-72h fail 12-22T18", "failing B-72h"}},
		{name: "passed", now: before(60 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusConfirmed, "B-72h PASS", before(72*time.Hour))}, want: []string{"B-72h pass 12-22T18"}},
		{name: "failed pages", now: before(60 * time.Hour), publishes: []*model.StPublish{shadowScheduleRow(b72, model.StPublishStatusFailed, "B-72h FAIL", before(72*time.Hour))}, want: []string{"B-72h fail 12-22T18", "failing B-72h"}},
		{name: "a later pass clears it", now: before(20 * time.Hour), publishes: []*model.StPublish{
			shadowScheduleRow(b72, model.StPublishStatusFailed, "B-72h FAIL", before(72*time.Hour)),
			shadowScheduleRow(b24, model.StPublishStatusConfirmed, "B-24h PASS", before(24*time.Hour)),
		}, want: []string{"B-72h fail 12-22T18", "B-24h pass 12-24T18"}},
		{name: "a later failure after a pass pages", now: before(20 * time.Hour), publishes: []*model.StPublish{
			shadowScheduleRow(b72, model.StPublishStatusConfirmed, "B-72h PASS", before(72*time.Hour)),
			shadowScheduleRow(b24, model.StPublishStatusFailed, "B-24h FAIL", before(24*time.Hour)),
		}, want: []string{"B-72h pass 12-22T18", "B-24h fail 12-24T18", "failing B-24h"}},
		{name: "B-72h passed over by a late start is never overdue", now: before(10 * time.Hour), publishes: []*model.StPublish{
			shadowScheduleRow(b24, model.StPublishStatusConfirmed, "B-24h PASS", before(10*time.Hour)),
		}, want: []string{"B-24h pass 12-25T08"}},
	} {
		if got := lines(stShadowCloseStatesAt(c.now, 11, boundary, c.publishes)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A scheduled shadow close's row is not a step of the epoch: an epoch whose
// only row is one is still reported as having nothing recorded, and its runs
// are reported beside the steps.
func TestStPublishStepReportLeavesShadowRowsOutOfTheSteps(t *testing.T) {
	start := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	end := start.Add(7 * 24 * time.Hour)
	now := end.Add(-60 * time.Hour)
	epoch := &stPublishStepEpoch{epoch: 11, start: start, end: end, publishes: []*model.StPublish{
		shadowScheduleRow(StLedgerV2UsageStepShadowCloseB72h, model.StPublishStatusFailed, "B-72h FAIL", end.Add(-72*time.Hour)),
	}}
	report := stPublishStepReportAt(now, 11, []*stPublishStepEpoch{epoch}, 48*time.Hour)
	if report.unrecordedEpoch != 11 || !report.unrecordedSince.Equal(start) {
		t.Fatalf("unrecorded %d since %s, want epoch 11 since its start", report.unrecordedEpoch, report.unrecordedSince)
	}
	for _, state := range report.steps {
		if StLedgerV2ShadowCloseKind(state.step) {
			t.Fatalf("a shadow close reported as a step: %+v", state)
		}
	}
	if failing := stShadowCloseFailing(report.shadows); failing == nil || failing.offset != "B-72h" || failing.epoch != 11 {
		t.Fatalf("shadows %+v", report.shadows)
	}
}

// The row's reason: offset, outcome, where the epoch was read to, the first
// failing check, the build against the hour, and each phase summed over the
// covered epochs, within st_publish's limit.
func TestStLedgerV2ShadowCloseReason(t *testing.T) {
	report := &StLedgerV2ShadowCloseReport{
		Status: StLedgerV2ShadowFail, Epoch: 11, ProvisionalEndBlock: 9_800_000, EndBlock: 9_801_000, BuildSeconds: 1078, Seconds: 1089,
		FirstFailure: &StLedgerV2ShadowCheck{Name: StLedgerV2ShadowCheckBuild, Detail: "binding boundary row 34 has divergent active records"},
		Phases:       []*StLedgerV2ShadowPhase{{Name: "epoch 10 usage", Seconds: 300}, {Name: "epoch 11 usage", Seconds: 200}, {Name: "epoch 11 bindings", Seconds: 40}, {Name: "build", Seconds: 1078}},
	}
	got := stLedgerV2ShadowCloseReason(stLedgerV2ShadowCloseOffsetOf(StLedgerV2UsageStepShadowCloseB24h), report, "")
	want := "B-24h shadow close FAIL epoch 11 to block 9800000 of 9801000; first failing check build: binding boundary row 34 has divergent active records; build 1078 s of 3600 s, run 1089 s; phases: usage 500 s, bindings 40 s, build 1078 s"
	if got != want {
		t.Fatalf("reason\n%s\nwant\n%s", got, want)
	}
	if long := stPublishReason(strings.Repeat(got, 10)); len([]rune(long)) > stPublishReasonMaxChars {
		t.Fatalf("a reason of %d characters", len([]rune(long)))
	}
}

// ---------------------------------------------------------------------------
// Over the real database, in the task worker's own read-write process
// ---------------------------------------------------------------------------

func shadowScheduleRows(t testing.TB, f *shadowCloseFixture, epoch uint64) []*model.StPublish {
	t.Helper()
	rows := []*model.StPublish{}
	for _, publish := range model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), epoch) {
		if StLedgerV2ShadowCloseKind(publish.Kind) {
			rows = append(rows, publish)
		}
	}
	return rows
}

func shadowScheduleVerifiedConsents(t testing.TB, f *shadowCloseFixture) int {
	t.Helper()
	var count int
	server.Db(f.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(f.ctx, `SELECT count(*) FROM st_verified_wallet_consent`).Scan(&count))
	})
	return count
}

// A scheduled run mid epoch 2, in a process that is NOT read only (the task
// worker's), builds the root the epoch step will build, passes, and records
// one confirmed row of its offset's kind whose reason says so. Nothing else
// is written: no wallet resolution, FleetBound log, epoch rows, census,
// object, send or verified consent. Its transactions began READ ONLY, so a
// write the shadow's design missed would have failed the run.
func TestStLedgerV2ScheduledShadowClosePassesAndWritesOnlyItsRow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newShadowCloseFixture(t)
		consents := shadowScheduleVerifiedConsents(t, f)
		outcome := stLedgerV2RunScheduledShadowClose(f.ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, StLedgerV2UsageStepShadowCloseB72h, 2)
		if outcome.Status != model.StPublishStatusConfirmed || outcome.Retry {
			t.Fatalf("outcome %+v", outcome)
		}
		rows := shadowScheduleRows(t, f, 2)
		if len(rows) != 1 || rows[0].Kind != StLedgerV2UsageStepShadowCloseB72h || rows[0].Status != model.StPublishStatusConfirmed || rows[0].Error == nil ||
			!strings.HasPrefix(*rows[0].Error, "B-72h shadow close PASS epoch 2 to block 250 of 300; build ") || !strings.Contains(*rows[0].Error, "audit approve; statement compliant") {
			t.Fatalf("rows %+v (%q)", rows, shadowScheduleReasons(rows))
		}
		f.requireNothingWritten(t)
		if got := shadowScheduleVerifiedConsents(t, f); got != consents {
			t.Fatalf("verified consents %d, then %d", consents, got)
		}
		states := stShadowCloseStatesAt(server.NowUtc(), 2, server.NowUtc().Add(70*time.Hour), model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), 2))
		if len(states) != 1 || states[0].outcome != "pass" || stShadowCloseFailing(states) != nil {
			t.Fatalf("states %+v", states)
		}
	})
}

func shadowScheduleReasons(rows []*model.StPublish) []string {
	reasons := []string{}
	for _, row := range rows {
		if row.Error != nil {
			reasons = append(reasons, *row.Error)
		}
	}
	return reasons
}

// The injected defect (epoch 9's, 2026-12-11): the B-72h run finds the
// failing binding row three days before the window, records a failed row
// naming the build's error, and the report pages (failing) until a later run
// passes. The next offset's run, after the fix, passes and clears it.
func TestStLedgerV2ScheduledShadowCloseCatchesTheEpoch9DefectDaysAhead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newShadowCloseFixture(t)
		f.chain.bindings = func(clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error) {
			starts, closes := make([]*StFleetBindingState, len(clientIds)), make([]*StFleetBindingState, len(clientIds))
			for index := range clientIds {
				starts[index], closes[index] = shadowRevokedBindingAt(startBlock), shadowRevokedBindingAt(closeBlock)
			}
			return shadowEpoch9BindingMerge(starts, closes)
		}
		outcome := stLedgerV2RunScheduledShadowClose(f.ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, StLedgerV2UsageStepShadowCloseB72h, 2)
		if outcome.Status != model.StPublishStatusFailed || outcome.Retry || !strings.Contains(outcome.Reason, "first failing check build: ") || !strings.Contains(outcome.Reason, "binding boundary row 0 has divergent active records") {
			t.Fatalf("outcome %+v", outcome)
		}
		boundary := server.NowUtc().Add(71 * time.Hour)
		failing := stShadowCloseFailing(stShadowCloseStatesAt(server.NowUtc(), 2, boundary, model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), 2)))
		if failing == nil || failing.offset != "B-72h" {
			t.Fatalf("the failed run does not page: %+v", failing)
		}
		f.requireNothingWritten(t)

		// fixed in a normal nightly: the merge as it stands since c0439b9f3
		f.chain.bindings = nil
		resetLedgerV2Caches()
		if outcome := stLedgerV2RunScheduledShadowClose(f.ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, StLedgerV2UsageStepShadowCloseB24h, 2); outcome.Status != model.StPublishStatusConfirmed {
			t.Fatalf("after the fix: %+v", outcome)
		}
		if failing := stShadowCloseFailing(stShadowCloseStatesAt(server.NowUtc(), 2, boundary, model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), 2))); failing != nil {
			t.Fatalf("still failing after a later pass: %+v", failing)
		}
		f.requireNothingWritten(t)
	})
}

// A run that stopped (a restart) leaves its row pending; the next run of the
// offset resolves it skipped as stopped and runs. At two stopped runs the
// offset is recorded failed without another run. A run of an epoch that has
// ended is skipped.
func TestStLedgerV2ScheduledShadowCloseStoppedRuns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newShadowCloseFixture(t)
		key, kind := f.cfg.DeploymentKey(), StLedgerV2UsageStepShadowCloseB4h
		model.AddStPublish(f.ctx, key, 2, kind)
		if outcome := stLedgerV2RunScheduledShadowClose(f.ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, kind, 2); outcome.Status != model.StPublishStatusConfirmed {
			t.Fatalf("after one stopped run: %+v", outcome)
		}
		statuses := []string{}
		for _, row := range shadowScheduleRows(t, f, 2) {
			statuses = append(statuses, row.Status)
		}
		if !slices.Equal(statuses, []string{model.StPublishStatusSkipped, model.StPublishStatusConfirmed}) {
			t.Fatalf("statuses %v (%q)", statuses, shadowScheduleReasons(shadowScheduleRows(t, f, 2)))
		}

		kind = StLedgerV2UsageStepShadowCloseB24h
		model.AddStPublish(f.ctx, key, 2, kind)
		model.AddStPublish(f.ctx, key, 2, kind)
		outcome := stLedgerV2RunScheduledShadowClose(f.ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, kind, 2)
		if outcome.Status != model.StPublishStatusFailed || !strings.Contains(outcome.Reason, "stopped before it concluded 2 times") {
			t.Fatalf("after two stopped runs: %+v", outcome)
		}

		f.ledgerV2BuildFixture.chain.state.Epoch = 3
		if outcome := stLedgerV2RunScheduledShadowClose(f.ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, StLedgerV2UsageStepShadowCloseB72h, 2); outcome.Status != model.StPublishStatusSkipped || !strings.Contains(outcome.Reason, "the running epoch is 3") {
			t.Fatalf("an ended epoch: %+v", outcome)
		}
		f.requireNothingWritten(t)
	})
}

// The root cause (2026-12-17): a deploy rolled the task worker while epoch
// 10's B-72h run was building, and the drain canceled the run's task 90 s in.
// The read in flight failed with "context canceled", and the run recorded its
// offset failed, paged, and did not run again until B-24h. A run whose task is
// canceled mid build (here in its binding read, as the drain cancels it) is
// not a failure of the close: its row is skipped, the outcome asks for a
// retry, nothing pages, and the offset is due again, so the next run, in a
// live process, runs from the start and passes.
func TestStLedgerV2ScheduledShadowCloseCanceledByADrainRunsAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newShadowCloseFixture(t)
		kind := StLedgerV2UsageStepShadowCloseB72h
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		f.chain.bindings = func(clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error) {
			// the drain cancels the task while its read is in flight
			cancel()
			return nil, fmt.Errorf("epoch %d bindings: %w", epoch, ctx.Err())
		}
		outcome := stLedgerV2RunScheduledShadowClose(ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, kind, 2)
		if outcome.Status != model.StPublishStatusSkipped || !outcome.Retry || !strings.Contains(outcome.Reason, "canceled before it concluded") {
			t.Fatalf("a canceled run: %+v", outcome)
		}
		rows := shadowScheduleRows(t, f, 2)
		if len(rows) != 1 || rows[0].Status != model.StPublishStatusSkipped {
			t.Fatalf("rows %+v (%q)", rows, shadowScheduleReasons(rows))
		}
		boundary := server.NowUtc().Add(71 * time.Hour)
		if failing := stShadowCloseFailing(stShadowCloseStatesAt(server.NowUtc(), 2, boundary, model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), 2))); failing != nil {
			t.Fatalf("a canceled run pages: %+v", failing)
		}
		if due := stLedgerV2ShadowCloseDue(server.NowUtc(), boundary, model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), 2)); due == nil || due.kind != kind {
			t.Fatalf("the canceled offset is not due again: %+v", due)
		}

		// the retry, in a live process
		f.chain.bindings = nil
		resetLedgerV2Caches()
		if outcome := stLedgerV2RunScheduledShadowClose(f.ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, kind, 2); outcome.Status != model.StPublishStatusConfirmed || outcome.Retry {
			t.Fatalf("the run after the cancel: %+v", outcome)
		}
		if due := stLedgerV2ShadowCloseDue(server.NowUtc(), boundary, model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), 2)); due != nil {
			t.Fatalf("still due after the pass: %+v", due)
		}
		states := stShadowCloseStatesAt(server.NowUtc(), 2, boundary, model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), 2))
		if len(states) != 1 || states[0].outcome != "pass" || stShadowCloseFailing(states) != nil {
			t.Fatalf("states %+v", states)
		}
		f.requireNothingWritten(t)
	})
}

// Canceled runs are not stopped runs: a roll that cancels a run more times
// than the stopped limit still lets the next run run and pass. A run canceled
// stLedgerV2ShadowCloseCanceledLimit times, more than any roll explains, is
// recorded failed without another run. A run whose task is bounded, not
// canceled, still fails as it did.
func TestStLedgerV2ScheduledShadowCloseCanceledRunsAreBounded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newShadowCloseFixture(t)
		key := f.cfg.DeploymentKey()
		addCanceled := func(kind string, count int) {
			for range count {
				stResolvePublish(f.ctx, model.AddStPublish(f.ctx, key, 2, kind), &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: stLedgerV2ShadowCloseCanceledReason})
			}
		}

		kind := StLedgerV2UsageStepShadowCloseB72h
		addCanceled(kind, stLedgerV2ShadowCloseStoppedLimit+1)
		if outcome := stLedgerV2RunScheduledShadowClose(f.ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, kind, 2); outcome.Status != model.StPublishStatusConfirmed {
			t.Fatalf("after %d canceled runs: %+v", stLedgerV2ShadowCloseStoppedLimit+1, outcome)
		}

		kind = StLedgerV2UsageStepShadowCloseB24h
		addCanceled(kind, stLedgerV2ShadowCloseCanceledLimit)
		outcome := stLedgerV2RunScheduledShadowClose(f.ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, kind, 2)
		if outcome.Status != model.StPublishStatusFailed || outcome.Retry || !strings.Contains(outcome.Reason, fmt.Sprintf("canceled before it concluded %d times", stLedgerV2ShadowCloseCanceledLimit)) {
			t.Fatalf("after %d canceled runs: %+v", stLedgerV2ShadowCloseCanceledLimit, outcome)
		}

		kind = StLedgerV2UsageStepShadowCloseB4h
		ctx, cancel := context.WithTimeout(f.ctx, time.Hour)
		defer cancel()
		f.chain.bindings = func(clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error) {
			return nil, fmt.Errorf("epoch %d bindings: %w", epoch, context.DeadlineExceeded)
		}
		resetLedgerV2Caches()
		if outcome := stLedgerV2RunScheduledShadowClose(ctx, f.cfg, f.chain, f.vault, stLedgerV2Builder{}, kind, 2); outcome.Status != model.StPublishStatusFailed || outcome.Retry {
			t.Fatalf("a failed read with a live task: %+v", outcome)
		}
		f.requireNothingWritten(t)
	})
}

// The sync plans the running epoch's due offset from vault2's end block at
// the head's block time, on a registered pool: at the fixture's head, block
// 250 of an epoch ending at 300 (50 blocks, 10 minutes at 12 s), only B-4h is
// due; once its row is recorded, nothing is.
func TestStLedgerV2ShadowCloseSyncPlansTheDueOffset(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newShadowCloseFixture(t)
		f.vault.fakeLedgerV2Chain.registered, f.vault.fakeLedgerV2Chain.firstEpoch = true, 1
		state := *f.ledgerV2BuildFixture.chain.state
		state.HeadBlockTime = server.NowUtc()
		steps, err := StLedgerV2ShadowCloseSync(f.ctx, &state)
		if err != nil || len(steps) != 1 || steps[0].Kind != StLedgerV2UsageStepShadowCloseB4h || steps[0].Epoch != 2 {
			t.Fatalf("steps %+v, %v", steps, err)
		}
		stResolvePublish(f.ctx, model.AddStPublish(f.ctx, f.cfg.DeploymentKey(), 2, StLedgerV2UsageStepShadowCloseB4h), &StPublishOutcome{Status: model.StPublishStatusConfirmed, Reason: "B-4h shadow close PASS"})
		if steps, err := StLedgerV2ShadowCloseSync(f.ctx, &state); err != nil || len(steps) != 0 {
			t.Fatalf("after its run: %+v, %v", steps, err)
		}
	})
}

// A root committed for epoch 10 with no usage statement recorded is reported
// 45 minutes after its commit confirmed, with the commit's time, until the
// statement is recorded (asked by the site's price watcher, which waits for the
// statement at /sn/evidence/history before it publishes the next entry: a
// statement that never comes would hold the entry back silently). An epoch
// whose commit did not confirm, or whose statement is recorded, is not.
func TestStUsageStatementMissingAfterTheRootCommits(t *testing.T) {
	const epochBlocks = 50_400
	committed := time.Date(2026, 12, 18, 19, 30, 0, 0, time.UTC)
	head := uint64(11*epochBlocks + 600)
	recorded := map[uint64]bool{}
	asked := []uint64{}
	sources := &stPublishStepSources{
		v2Epoch:  func(epoch uint64) (bool, error) { return true, nil },
		v2Window: func(epoch uint64) (uint64, uint64, error) { return (epoch + 1) * epochBlocks, 14_400, nil },
		publishes: func(epoch uint64) []*model.StPublish {
			switch epoch {
			case 10:
				return []*model.StPublish{
					shadowScheduleRow(model.StPublishKindV2Close, model.StPublishStatusConfirmed, "", committed.Add(-time.Hour)),
					shadowScheduleRow(model.StPublishKindV2Commit, model.StPublishStatusFailed, "build", committed.Add(-30*time.Minute)),
					shadowScheduleRow(model.StPublishKindV2Commit, model.StPublishStatusConfirmed, "", committed),
				}
			case 9:
				return []*model.StPublish{shadowScheduleRow(model.StPublishKindV2Commit, model.StPublishStatusMissed, "commit window closed", committed.Add(-7*24*time.Hour))}
			}
			return nil
		},
		statementRecorded: func(epoch uint64) (bool, error) {
			asked = append(asked, epoch)
			return recorded[epoch], nil
		},
	}
	missing := func(now time.Time) []string {
		t.Helper()
		state := &StEpochState{Epoch: 11, PendingEpoch: 11, EpochStartBlock: 11 * epochBlocks, TEpochBlocks: epochBlocks, HeadBlock: head, HeadBlockTime: now}
		report, err := stPublishStepReadFrom(state, 12, now, sources)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, m := range report.statementsMissing {
			out = append(out, fmt.Sprintf("%d %s", m.epoch, m.committed.Format("01-02T15:04")))
		}
		return out
	}
	if got := missing(committed.Add(44 * time.Minute)); len(got) != 0 {
		t.Fatalf("inside the grace: %v", got)
	}
	if len(asked) != 0 {
		t.Fatalf("the statement was read inside the grace: %v", asked)
	}
	if got := missing(committed.Add(46 * time.Minute)); !slices.Equal(got, []string{"10 12-18T19:30"}) {
		t.Fatalf("after the grace: %v", got)
	}
	recorded[10] = true
	if got := missing(committed.Add(2 * time.Hour)); len(got) != 0 {
		t.Fatalf("a recorded statement: %v", got)
	}
	if slices.Contains(asked, 9) {
		t.Fatal("an epoch whose commit missed was asked for its statement")
	}
}

// The break-glass step's --epoch=open: the latest ended epoch, only while the
// finalized head is inside its root window (read from its policy, here 1,200
// blocks for epoch 5 and 14,400 for epoch 6) and no root covers it; otherwise
// refused, so a standing rule acts only on the current epoch inside its own
// window.
func TestStLedgerV2OpenWindowEpoch(t *testing.T) {
	cfg := ledgerV2TestConfig()
	resetLedgerV2Caches()
	t.Cleanup(resetLedgerV2Caches)
	chain := newFakeLedgerV2Chain(&[]string{})
	windows := &shadowScheduleWindows{fakeLedgerV2Chain: chain, windows: map[uint64]uint64{5: 1_200, 6: 14_400}}
	open := func(running uint64, head uint64, mutate func(*StLedgerV2State)) (uint64, error) {
		t.Helper()
		chain.head = head
		state, err := chain.LedgerV2State(context.Background(), cfg.NoId)
		if err != nil {
			t.Fatal(err)
		}
		if mutate != nil {
			mutate(state)
		}
		return stLedgerV2OpenWindowEpoch(context.Background(), cfg, windows, running, state)
	}
	refused := func(name string, epoch uint64, err error, why string) {
		t.Helper()
		if !errors.Is(err, ErrStLedgerV2NoOpenWindow) || !strings.Contains(err.Error(), why) {
			t.Fatalf("%s: epoch %d, %v; want a refusal saying %q", name, epoch, err, why)
		}
	}
	end5, end6 := chain.end(5), chain.end(6)
	if epoch, err := open(6, end5+600, nil); err != nil || epoch != 5 {
		t.Fatalf("inside epoch 5's window: %d, %v", epoch, err)
	}
	epoch, err := open(6, end5+1_201, nil)
	refused("past a 1,200-block window", epoch, err, "root window closed at block")
	epoch, err = open(5, end5-10, nil)
	refused("before the first v2 epoch ends", epoch, err, "no v2 epoch of pool")
	epoch, err = open(6, end5+600, func(state *StLedgerV2State) { state.Pending = &StLedgerV2Pending{Epoch: 5} })
	refused("a root committed", epoch, err, "already committed")
	epoch, err = open(6, end5+600, func(state *StLedgerV2State) { state.Registered = false })
	refused("an unregistered pool", epoch, err, "has not registered")
	// under the two-day window a step 1,201 blocks after the end is in time
	if epoch, err := open(7, end6+1_201, nil); err != nil || epoch != 6 {
		t.Fatalf("inside epoch 6's 14,400-block window: %d, %v", epoch, err)
	}
	epoch, err = open(7, end6+14_401, nil)
	refused("past the two-day window", epoch, err, "root window closed at block")
}

// vault2 with a root window per epoch.
type shadowScheduleWindows struct {
	*fakeLedgerV2Chain
	windows map[uint64]uint64
}

func (self *shadowScheduleWindows) LedgerV2EpochWindow(ctx context.Context, epoch uint64) (uint64, uint64, error) {
	return self.end(epoch), self.windows[epoch], nil
}
