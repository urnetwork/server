package controller

// st_ledger_v2_shadow_schedule.go — the settlement v2 shadow close on a
// schedule (sn EPOCH-CLOSE-AUTONOMY.md A4.2, A7): the task worker runs the
// shadow close of the running epoch (st_ledger_v2_shadow_close.go) three
// times before its boundary B, at B-72h, B-24h and B-4h, records each result
// as an st_publish row of its own kind, and reports it, so that a defect in
// the close is found days before the commit window rather than inside it.
//
// Why. Epochs 7 and 9 (2026-11-27, 2026-12-11) missed their roots on defects
// that any build before the window would have shown: epoch 9's failing
// binding row was there 4.1 days before the window opened. Until now the
// shadow close ran only when an operator armed it by hand on a Main host for
// one window (the 12-18 runner), so a missed rehearsal hid a defect until the
// window. Now it is part of the task worker's normal operation, with no
// per-epoch step: a failure at B-72h pages with three days to fix it in a
// normal nightly, B-24h with a day, and B-4h is the last look before the
// window, which a two-day root window (14,400 blocks) leaves room after.
//
// Each run is one usage step (taskworker st_ledger_v2_usage_work.go), so it
// is its own chain and can never delay a deposit, close, commit or sweep. It
// is planned when its offset is due and its row is absent: an offset whose
// next offset is already due is passed over, so a task worker started late
// runs the latest due one only. A run that stops before it concludes (a
// restart) is run again by the task framework; one that stops
// stLedgerV2ShadowCloseStoppedLimit times is recorded as failed, since a
// shadow that cannot finish is a close that may not finish. A run whose task
// is canceled before it concludes, when its process drains or shuts down in a
// deploy's roll, is no failure of the close: it resolves its row skipped as
// canceled and runs again in a live process, and only
// stLedgerV2ShadowCloseCanceledLimit such runs record the offset failed. On
// 2026-12-17 the drain of a rolled task worker canceled epoch 10's B-72h run
// 90 s in, and the run was recorded failed and paged ("context canceled"),
// with no run again until B-24h.
//
// What a run reads, and why it holds no long snapshot on Main. It is the
// shadow close the operator command runs: the epoch step's own build over the
// running epoch read to the finalized head, the usage read from the usage
// precompute's checkpoints (it resumes from them and saves none, so it reads
// only what the precompute has not), the validators' ledger audit and the
// deposit audit of the draft statement. It runs on a read-only context
// (server.WithPgReadOnlyIntent): every transaction it opens begins READ ONLY,
// so PostgreSQL refuses a write the shadow's design missed, and each is bound
// by the application role's transaction_timeout (15 minutes) as all task
// worker reads are; its usage read is cut into the precompute's short slices.
// Nothing is sent and no ledger object is stored. A build that takes longer
// than stLedgerV2ShadowCloseBudget fails the run: that much work would fall
// inside the commit window (the 2026-12-14 review, B5: page past 60 minutes).

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The scheduled shadow closes, one usage step kind and st_publish kind per
// offset before the running epoch's boundary.
const (
	StLedgerV2UsageStepShadowCloseB72h = "shadow_close_b72h"
	StLedgerV2UsageStepShadowCloseB24h = "shadow_close_b24h"
	StLedgerV2UsageStepShadowCloseB4h  = "shadow_close_b4h"
)

// One scheduled shadow close: its kind, its label and how long before the
// boundary it is due.
type stLedgerV2ShadowOffset struct {
	kind   string
	label  string
	before time.Duration
}

// The offsets, earliest first (sn EPOCH-CLOSE-AUTONOMY.md A4.2).
var stLedgerV2ShadowCloseOffsets = []stLedgerV2ShadowOffset{
	{kind: StLedgerV2UsageStepShadowCloseB72h, label: "B-72h", before: 72 * time.Hour},
	{kind: StLedgerV2UsageStepShadowCloseB24h, label: "B-24h", before: 24 * time.Hour},
	{kind: StLedgerV2UsageStepShadowCloseB4h, label: "B-4h", before: 4 * time.Hour},
}

const (
	// A scheduled shadow whose build takes longer fails: more than an hour of
	// work would fall inside the commit window.
	stLedgerV2ShadowCloseBudget = 60 * time.Minute
	// A run that stopped this many times before it concluded is recorded as
	// failed.
	stLedgerV2ShadowCloseStoppedLimit = 2
	// A run whose task was canceled this many times before it concluded (its
	// process drained or shut down) is recorded as failed: one roll cancels a
	// run at most once a process it lands on, and a run canceled more often
	// than any roll explains may not finish in the commit window either.
	stLedgerV2ShadowCloseCanceledLimit = 6
	// A run's row still pending this long after it was made belongs to a run
	// that is gone (the task's bound is two hours), so the offset is planned
	// again.
	stLedgerV2ShadowCloseStaleAfter = 150 * time.Minute
	// An offset due this long with no row of its kind is overdue.
	stLedgerV2ShadowCloseOverdueGrace = 30 * time.Minute
)

// The reason a stopped run's row is resolved with.
const stLedgerV2ShadowCloseStoppedReason = "the run stopped before it concluded"

// The reason a canceled run's row is resolved with.
const stLedgerV2ShadowCloseCanceledReason = "the run's task was canceled before it concluded (its task worker drained or shut down); it runs again"

// The offset of a scheduled shadow close kind, nil for any other kind.
func stLedgerV2ShadowCloseOffsetOf(kind string) *stLedgerV2ShadowOffset {
	for i := range stLedgerV2ShadowCloseOffsets {
		if stLedgerV2ShadowCloseOffsets[i].kind == kind {
			return &stLedgerV2ShadowCloseOffsets[i]
		}
	}
	return nil
}

// StLedgerV2ShadowCloseKind reports whether a usage step or st_publish kind is
// a scheduled shadow close.
func StLedgerV2ShadowCloseKind(kind string) bool {
	return stLedgerV2ShadowCloseOffsetOf(kind) != nil
}

// The window in which an offset is due before boundary: from boundary - its
// offset until the next offset's due time, or the boundary for the last.
func stLedgerV2ShadowCloseWindow(index int, boundary time.Time) (time.Time, time.Time) {
	dueAt := boundary.Add(-stLedgerV2ShadowCloseOffsets[index].before)
	nextAt := boundary
	if index+1 < len(stLedgerV2ShadowCloseOffsets) {
		nextAt = boundary.Add(-stLedgerV2ShadowCloseOffsets[index+1].before)
	}
	return dueAt, nextAt
}

// Reports whether a row is a stopped run's, resolved by the run after it.
func stLedgerV2ShadowCloseStoppedRow(publish *model.StPublish) bool {
	return publish.Status == model.StPublishStatusSkipped && publish.Error != nil && *publish.Error == stLedgerV2ShadowCloseStoppedReason
}

// Reports whether a row is a canceled run's, which runs again.
func stLedgerV2ShadowCloseCanceledRow(publish *model.StPublish) bool {
	return publish.Status == model.StPublishStatusSkipped && publish.Error != nil && *publish.Error == stLedgerV2ShadowCloseCanceledReason
}

// Reports whether an offset's run is recorded, or under way: a concluded row
// of its kind other than a stopped or canceled run's, or a pending one made
// less than stLedgerV2ShadowCloseStaleAfter before now.
func stLedgerV2ShadowCloseRecorded(kind string, publishes []*model.StPublish, now time.Time) bool {
	for _, publish := range publishes {
		if publish.Kind != kind || stLedgerV2ShadowCloseStoppedRow(publish) || stLedgerV2ShadowCloseCanceledRow(publish) {
			continue
		}
		if publish.Status != model.StPublishStatusPending || now.Sub(publish.UpdateTime) < stLedgerV2ShadowCloseStaleAfter {
			return true
		}
	}
	return false
}

// The scheduled shadow close due at now for an epoch whose boundary is at
// boundary, given its st_publish rows, or nil: the offset whose window holds
// now, when its run is not recorded. Before the first offset and from the
// boundary on, none is due.
func stLedgerV2ShadowCloseDue(now time.Time, boundary time.Time, publishes []*model.StPublish) *stLedgerV2ShadowOffset {
	for index := range stLedgerV2ShadowCloseOffsets {
		dueAt, nextAt := stLedgerV2ShadowCloseWindow(index, boundary)
		if now.Before(dueAt) || !now.Before(nextAt) {
			continue
		}
		offset := &stLedgerV2ShadowCloseOffsets[index]
		if stLedgerV2ShadowCloseRecorded(offset.kind, publishes, now) {
			return nil
		}
		return offset
	}
	return nil
}

// StLedgerV2ShadowCloseSync plans one sync turn's scheduled shadow close: the
// running epoch's offset that is due, on a registered pool, with settlement
// v2 configured. The boundary is the epoch's end block from vault2, at the
// head's block time.
func StLedgerV2ShadowCloseSync(ctx context.Context, state *StEpochState) ([]*StLedgerV2UsageStep, error) {
	cfg, v2, err := stLedgerV2Require()
	if errors.Is(err, errStLedgerV2NotConfigured) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	firstEpoch, registered, err := stLedgerV2FirstEpoch(ctx, cfg, v2)
	if err != nil || !registered || state.Epoch < firstEpoch {
		return nil, err
	}
	end, _, err := stLedgerV2Window(ctx, cfg, v2, state.Epoch)
	if err != nil {
		return nil, err
	}
	if end <= state.HeadBlock {
		return nil, nil
	}
	boundary := stEstimateBlockTime(state.HeadBlock, state.HeadBlockTime, end, stLedgerV2BlockSeconds(cfg))
	now := server.NowUtc()
	offset := stLedgerV2ShadowCloseDue(now, boundary, model.GetStPublishes(ctx, cfg.DeploymentKey(), state.Epoch))
	if offset == nil {
		return nil, nil
	}
	return []*StLedgerV2UsageStep{{Kind: offset.kind, Epoch: state.Epoch, RunAt: now}}, nil
}

// ---------------------------------------------------------------------------
// The run
// ---------------------------------------------------------------------------

// The in-process view of the latest run per offset: its build and phase
// times, which its st_publish row has no room for in full.
var (
	stLedgerV2ShadowCloseBuildSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "shadow_close_build_seconds",
		Help: "The build time of this process's latest scheduled shadow close, by offset before the boundary (B-72h, B-24h, B-4h): the work the epoch step would do in the commit window. Past 3600 s the run fails.",
	}, []string{"offset"})
	stLedgerV2ShadowClosePhaseSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "shadow_close_phase_seconds",
		Help: "The time of each part of this process's latest scheduled shadow close, by offset and phase (usage, relay bytes, wallets, bindings, census, input, build, validator ledger audit), summed over its covered epochs.",
	}, []string{"offset", "phase"})
	stLedgerV2ShadowCloseRuns = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "shadow_close_runs_total",
		Help: "Scheduled shadow closes this process concluded, by offset and outcome (pass, fail, skip).",
	}, []string{"offset", "outcome"})
)

func init() {
	prometheus.MustRegister(stLedgerV2ShadowCloseBuildSeconds, stLedgerV2ShadowClosePhaseSeconds, stLedgerV2ShadowCloseRuns)
}

// A phase name without its epoch: "epoch 11 usage" is "usage".
var stLedgerV2ShadowPhaseEpoch = regexp.MustCompile(`^epoch \d+ `)

func stLedgerV2ShadowPhaseKind(name string) string {
	return stLedgerV2ShadowPhaseEpoch.ReplaceAllString(name, "")
}

// The outcome label and st_publish status of a shadow's status.
func stLedgerV2ShadowCloseOutcome(status string) (string, string) {
	switch status {
	case StLedgerV2ShadowPass:
		return "pass", model.StPublishStatusConfirmed
	case StLedgerV2ShadowSkip:
		return "skip", model.StPublishStatusSkipped
	}
	return "fail", model.StPublishStatusFailed
}

// The row's reason for a run: the offset, the outcome and where the epoch was
// read to, the first failing check, the build's time against the budget, and
// each phase's time, in st_publish's 1,024 characters.
func stLedgerV2ShadowCloseReason(offset *stLedgerV2ShadowOffset, report *StLedgerV2ShadowCloseReport, stopped string) string {
	parts := []string{fmt.Sprintf("%s shadow close %s epoch %d", offset.label, report.Status, report.Epoch)}
	if report.ProvisionalEndBlock != 0 {
		parts[0] += fmt.Sprintf(" to block %d of %d", report.ProvisionalEndBlock, report.EndBlock)
	}
	if stopped != "" {
		parts = append(parts, stopped)
	}
	if failure := report.FirstFailure; failure != nil {
		parts = append(parts, fmt.Sprintf("first failing check %s: %s", failure.Name, failure.Detail))
	}
	parts = append(parts, fmt.Sprintf("build %.0f s of %.0f s, run %.0f s", report.BuildSeconds, stLedgerV2ShadowCloseBudget.Seconds(), report.Seconds))
	phases := map[string]float64{}
	order := []string{}
	for _, phase := range report.Phases {
		kind := stLedgerV2ShadowPhaseKind(phase.Name)
		if _, ok := phases[kind]; !ok {
			order = append(order, kind)
		}
		phases[kind] += phase.Seconds
	}
	if 0 < len(order) {
		times := make([]string, len(order))
		for i, kind := range order {
			times[i] = fmt.Sprintf("%s %.0f s", kind, phases[kind])
		}
		parts = append(parts, "phases: "+strings.Join(times, ", "))
	}
	if report.Root != "" {
		parts = append(parts, fmt.Sprintf("root %s, %d accounts, audit %s", report.Root, report.LeafCount, report.AuditAction))
	}
	if statement := report.Statement; statement != nil && statement.AuditStatus != "" {
		parts = append(parts, "statement "+statement.AuditStatus)
	}
	return strings.Join(parts, "; ")
}

// stLedgerV2RunScheduledShadowClose runs one scheduled shadow close of epoch,
// the running epoch, for the offset kind names, and records it as an
// st_publish row of that kind: confirmed on PASS, failed on FAIL, skipped on
// SKIP or when the epoch has ended. Rows of earlier runs of the offset that
// stopped before they concluded are resolved skipped; at
// stLedgerV2ShadowCloseStoppedLimit of them, or at
// stLedgerV2ShadowCloseCanceledLimit canceled runs, the offset is recorded
// failed without another run. It concludes, except when its task is canceled
// before the shadow passes: the process is draining or shutting down, so the
// row is resolved skipped as canceled and the outcome asks for a retry, which
// a live process runs.
func stLedgerV2RunScheduledShadowClose(ctx context.Context, cfg *StConfig, chain StClient, v2 StLedgerV2Client, builder LedgerBuilder, kind string, epoch uint64) *StPublishOutcome {
	offset := stLedgerV2ShadowCloseOffsetOf(kind)
	if offset == nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: fmt.Sprintf("%q is not a scheduled shadow close", kind)}
	}
	key := cfg.DeploymentKey()
	conclude := func(status string, format string, args ...any) *StPublishOutcome {
		outcome := &StPublishOutcome{Status: status, Reason: fmt.Sprintf(format, args...)}
		stResolvePublish(ctx, model.AddStPublish(ctx, key, epoch, kind), outcome)
		return outcome
	}
	stopped, canceled := 0, 0
	for _, publish := range model.GetStPublishes(ctx, key, epoch) {
		switch {
		case publish.Kind != kind:
		case publish.Status == model.StPublishStatusPending:
			// the task framework runs one attempt of a step at a time, so a
			// pending row is a run that is gone
			stResolvePublish(ctx, publish.PublishId, &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: stLedgerV2ShadowCloseStoppedReason})
			stopped++
		case stLedgerV2ShadowCloseStoppedRow(publish):
			stopped++
		case stLedgerV2ShadowCloseCanceledRow(publish):
			canceled++
		}
	}
	if stLedgerV2ShadowCloseStoppedLimit <= stopped {
		stLedgerV2ShadowCloseRuns.WithLabelValues(offset.label, "fail").Inc()
		glog.Errorf("[st]v2 %s shadow close of epoch %d stopped before it concluded %d times; recorded as failed\n", offset.label, epoch, stopped)
		return conclude(model.StPublishStatusFailed, "%s shadow close FAIL epoch %d: the run stopped before it concluded %d times (a restart, or the process ran out of memory or time)", offset.label, epoch, stopped)
	}
	if stLedgerV2ShadowCloseCanceledLimit <= canceled {
		stLedgerV2ShadowCloseRuns.WithLabelValues(offset.label, "fail").Inc()
		glog.Errorf("[st]v2 %s shadow close of epoch %d was canceled before it concluded %d times; recorded as failed\n", offset.label, epoch, canceled)
		return conclude(model.StPublishStatusFailed, "%s shadow close FAIL epoch %d: the run's task was canceled before it concluded %d times (its task worker drained or shut down)", offset.label, epoch, canceled)
	}
	epochState, err := chain.Epoch(ctx)
	if err == nil && epochState.Epoch != epoch {
		return conclude(model.StPublishStatusSkipped, "%s shadow close SKIP epoch %d: the running epoch is %d", offset.label, epoch, epochState.Epoch)
	}

	publishId := model.AddStPublish(ctx, key, epoch, kind)
	glog.Infof("[st]v2 %s shadow close of epoch %d started\n", offset.label, epoch)
	// every transaction the shadow opens begins READ ONLY
	report, err := stLedgerV2ShadowClose(server.WithPgReadOnlyIntent(ctx), cfg, chain, v2, builder, &StLedgerV2ShadowCloseOptions{Epoch: epoch, Budget: stLedgerV2ShadowCloseBudget})
	if (err != nil || report.Status != StLedgerV2ShadowPass) && errors.Is(ctx.Err(), context.Canceled) {
		// The task's context was canceled, not bounded: its process is
		// draining or shutting down (a deploy's roll), and whatever the run
		// read last failed for that alone. The close is not at fault, so the
		// run is not concluded: its row is resolved skipped as canceled, and
		// the retry runs it again from the start in a live process.
		glog.Infof("[st]v2 %s shadow close of epoch %d was canceled before it concluded (its task worker is draining or shutting down); it runs again\n", offset.label, epoch)
		outcome := &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: stLedgerV2ShadowCloseCanceledReason, Retry: true}
		stResolvePublish(ctx, publishId, outcome)
		return outcome
	}
	if err != nil {
		report = &StLedgerV2ShadowCloseReport{Status: StLedgerV2ShadowFail, Epoch: epoch, FirstFailure: &StLedgerV2ShadowCheck{Name: StLedgerV2ShadowCheckState, Detail: stScrubEndpoints(err.Error())}}
	}
	stoppedBy := ""
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		stoppedBy = "the run reached its own time bound"
		report.Status = StLedgerV2ShadowFail
	}
	label, status := stLedgerV2ShadowCloseOutcome(report.Status)
	outcome := &StPublishOutcome{Status: status, Reason: stLedgerV2ShadowCloseReason(offset, report, stoppedBy)}
	stResolvePublish(ctx, publishId, outcome)

	stLedgerV2ShadowCloseRuns.WithLabelValues(offset.label, label).Inc()
	stLedgerV2ShadowCloseBuildSeconds.WithLabelValues(offset.label).Set(report.BuildSeconds)
	phases := map[string]float64{}
	for _, phase := range report.Phases {
		phases[stLedgerV2ShadowPhaseKind(phase.Name)] += phase.Seconds
	}
	for phase, seconds := range phases {
		stLedgerV2ShadowClosePhaseSeconds.WithLabelValues(offset.label, phase).Set(seconds)
	}
	summary := StLedgerV2ShadowSummary(report)
	if report.Status == StLedgerV2ShadowFail {
		glog.Errorf("[st]v2 %s scheduled shadow close of epoch %d FAILED; fix it before the commit window (sn EPOCH-CLOSE-AUTONOMY.md A4):\n%s\n", offset.label, epoch, summary)
	} else {
		glog.Infof("[st]v2 %s scheduled shadow close of epoch %d:\n%s\n", offset.label, epoch, summary)
	}
	return outcome
}

// ---------------------------------------------------------------------------
// What the epoch step report says of the scheduled shadow closes
// ---------------------------------------------------------------------------

// One epoch's scheduled shadow close as a report says it: the latest run of
// an offset and its outcome, or an offset overdue since its due time.
type stShadowCloseState struct {
	epoch       uint64
	offset      string
	outcome     string
	outcomeTime time.Time
	overdueFrom time.Time
}

// The scheduled shadow closes of the current epoch at now, from its rows and
// its boundary: each offset's latest concluded run, and each offset that is
// due by stLedgerV2ShadowCloseOverdueGrace with no run recorded (none
// concluded, and none pending for less than stLedgerV2ShadowCloseStaleAfter)
// while its window lasts. A stopped or canceled run's skip says nothing on
// its own.
func stShadowCloseStatesAt(now time.Time, epoch uint64, boundary time.Time, publishes []*model.StPublish) []*stShadowCloseState {
	states := []*stShadowCloseState{}
	for index, offset := range stLedgerV2ShadowCloseOffsets {
		var latest *model.StPublish
		for _, publish := range publishes {
			if publish.Kind != offset.kind || publish.Status == model.StPublishStatusPending {
				continue
			}
			if stLedgerV2ShadowCloseStoppedRow(publish) || stLedgerV2ShadowCloseCanceledRow(publish) {
				continue
			}
			latest = publish
		}
		if latest != nil {
			outcome := "fail"
			switch latest.Status {
			case model.StPublishStatusConfirmed:
				outcome = "pass"
			case model.StPublishStatusSkipped:
				outcome = "skip"
			}
			states = append(states, &stShadowCloseState{epoch: epoch, offset: offset.label, outcome: outcome, outcomeTime: latest.UpdateTime})
			continue
		}
		dueAt, nextAt := stLedgerV2ShadowCloseWindow(index, boundary)
		if !now.Before(dueAt.Add(stLedgerV2ShadowCloseOverdueGrace)) && now.Before(nextAt) && !stLedgerV2ShadowCloseRecorded(offset.kind, publishes, now) {
			states = append(states, &stShadowCloseState{epoch: epoch, offset: offset.label, overdueFrom: dueAt})
		}
	}
	return states
}

// The latest concluded run of the current epoch's scheduled shadow closes,
// when it failed: a page until a later run passes or the epoch ends. states
// are in offset order, so of two runs concluded at the same time the later
// offset's counts.
func stShadowCloseFailing(states []*stShadowCloseState) *stShadowCloseState {
	var latest *stShadowCloseState
	for _, state := range states {
		if state.outcome == "" || state.outcome == "skip" {
			continue
		}
		if latest == nil || !state.outcomeTime.Before(latest.outcomeTime) {
			latest = state
		}
	}
	if latest == nil || latest.outcome != "fail" {
		return nil
	}
	return latest
}

// ---------------------------------------------------------------------------
// The break-glass epoch step's epoch, with no epoch named (sn
// EPOCH-CLOSE-AUTONOMY.md A7, D8)
// ---------------------------------------------------------------------------

// ErrStLedgerV2NoOpenWindow refuses the break-glass epoch step when no root
// window is open with no root.
var ErrStLedgerV2NoOpenWindow = errors.New("st ledger v2: no root commit window is open with no root")

// StLedgerV2OpenWindowEpoch names the epoch whose root commit window is open
// now with no root committed for it: the latest ended epoch on the chain's
// epoch clock, while vault2's finalized head is inside [end, end + window] of
// its coordinator policy and vault2 holds no pending or finalized root that
// covers it. `bringyourctl st v2-epoch-step --epoch=open` runs it, so a
// standing break-glass rule names no epoch and still acts only on the current
// epoch inside its own window. Anything else is ErrStLedgerV2NoOpenWindow.
func StLedgerV2OpenWindowEpoch(ctx context.Context) (uint64, error) {
	cfg, v2, err := stLedgerV2Require()
	if err != nil {
		return 0, err
	}
	_, chain, err := stRequire()
	if err != nil {
		return 0, err
	}
	epochState, err := chain.Epoch(ctx)
	if err != nil {
		return 0, err
	}
	state, err := v2.LedgerV2State(ctx, cfg.NoId)
	if err != nil {
		return 0, err
	}
	return stLedgerV2OpenWindowEpoch(ctx, cfg, v2, epochState.Epoch, state)
}

// As StLedgerV2OpenWindowEpoch with the running epoch and vault2's state read.
func stLedgerV2OpenWindowEpoch(ctx context.Context, cfg *StConfig, v2 StLedgerV2Client, running uint64, state *StLedgerV2State) (uint64, error) {
	if !state.Registered {
		return 0, fmt.Errorf("%w: vault2 has not registered pool %d", ErrStLedgerV2NoOpenWindow, cfg.NoId)
	}
	if running == 0 || running-1 < state.FirstEpoch {
		return 0, fmt.Errorf("%w: no v2 epoch of pool %d has ended (the running epoch is %d, the first %d)", ErrStLedgerV2NoOpenWindow, cfg.NoId, running, state.FirstEpoch)
	}
	ended := running - 1
	if (state.Pending != nil && ended <= state.Pending.Epoch) || (state.Latest != nil && ended <= state.Latest.Epoch) {
		return 0, fmt.Errorf("%w: a root for epoch %d is already committed", ErrStLedgerV2NoOpenWindow, ended)
	}
	end, window, err := stLedgerV2Window(ctx, cfg, v2, ended)
	if err != nil {
		return 0, err
	}
	switch {
	case state.HeadBlock < end:
		return 0, fmt.Errorf("%w: epoch %d ends at block %d and the finalized head is %d", ErrStLedgerV2NoOpenWindow, ended, end, state.HeadBlock)
	case end+window < state.HeadBlock:
		return 0, fmt.Errorf("%w: epoch %d's root window closed at block %d and the finalized head is %d", ErrStLedgerV2NoOpenWindow, ended, end+window, state.HeadBlock)
	}
	return ended, nil
}
