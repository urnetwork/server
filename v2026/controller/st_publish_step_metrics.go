package controller

// st_publish_step_metrics.go — the settlement epoch steps as st_publish records
// them, for the alerts on a step that is late, failing, missed or skipped
// (warp grafana/alerting/sn-epoch-steps.yml) and the taskworker dashboard.
//
// Each sync turn that reads the chain's epoch clock reports, at most every
// stPublishStepReportInterval in its process, the epoch the chain is in and the
// two before it:
//   - each step that is due with no concluding row: since when it is due, and
//     its hard deadline when it has one;
//   - each step whose latest attempts failed (since the first of them), that
//     concluded missed or refused, a deposit that concluded only after its
//     epoch ended, and a step whose deadline passed with no conclusion
//     (missed);
//   - each step that concluded skipped for a reason other than a zero price or
//     a write already done (skipped);
//   - the current epoch's start while st_publish holds no row of it.
//
// The steps are each epoch's deposit (deposit, with its deposit_push), and,
// for an epoch settled by v2, after its end: the close and commit of its root
// inside the close and commit window, the root's finalize once its challenge
// window ends and before the next epoch's approvals close, and the answers to
// demands on it. The v1 driver's commit and finalize are not reported: no
// epoch on Main has been settled by v1 since epoch 4.
//
// Everything comes from st_publish and the turn's chain clock, never from what
// a process remembers, so a restart or a deploy loses nothing and every
// taskworker reports the same. Each process serves its last report, and a
// reader takes the newest sample's. A report that fails leaves the last one,
// whose sample then ages: the stale rule pages when no report is newer than 15
// minutes, which is also what a sync turn that stopped reading the chain looks
// like.
//
// Before these, one log line per process was all that told of a failing step:
// epoch 7's deposit_push failed 16 times over its week and its deposit
// concluded skipped once the epoch had ended (2026-11-20 to 27), epoch 7's and
// epoch 9's commit windows closed with no root (2026-11-27, 2026-12-11), and
// epoch 10's deposit recorded no row at all for three days (2026-12-11 to
// 14). Epochs, step kinds and times only: no address, hash or reason in a
// label.

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The outcomes a report names.
const (
	StPublishStepOutcomeFailed  = "failed"
	StPublishStepOutcomeMissed  = "missed"
	StPublishStepOutcomeSkipped = "skipped"
)

const (
	// The epochs a report covers, the current one included. A v2 root's
	// approvals close at the end of the epoch after its own, so the finalize of
	// the epoch before the previous one is due until the current one begins.
	stPublishStepReportEpochs = 3
	// How long past its deadline a step with no concluding row is reported
	// missed: a send held to its window's last block concludes from a later
	// finalized head.
	stPublishStepDeadlineGrace  = 15 * time.Minute
	stPublishStepReportInterval = 30 * time.Second
)

var (
	stPublishStepOutstandingSinceDesc = prometheus.NewDesc(
		"urnetwork_st_publish_step_outstanding_since_timestamp_seconds",
		"When a settlement step of the epoch became due, while st_publish holds no row that concludes it and its deadline has not passed: an epoch's deposit from the epoch's start, a v2 epoch's close and commit from its end, its finalize from the end of its root's challenge window. Set by the newest report; a step that concludes or misses drops its series.",
		[]string{"epoch", "step"},
		nil,
	)
	stPublishStepDeadlineDesc = prometheus.NewDesc(
		"urnetwork_st_publish_step_deadline_timestamp_seconds",
		"The hard deadline of an outstanding step that has one: a deposit's epoch end, a v2 commit's window close (the epoch's end plus the root commit window of the epoch's coordinator policy, read from the chain), a v2 finalize's approval close (the next epoch's end).",
		[]string{"epoch", "step"},
		nil,
	)
	stPublishStepOutcomeDesc = prometheus.NewDesc(
		"urnetwork_st_publish_step_outcome_timestamp_seconds",
		"A step's outcome when it is not a success, by outcome: failed, since when its latest attempts have failed while it has not concluded; missed, when it concluded missed or refused, a deposit concluded only after its epoch ended, or its deadline passed with no conclusion; skipped, when it concluded skipped for a reason other than a zero price or a write already done.",
		[]string{"epoch", "step", "outcome"},
		nil,
	)
	stShadowCloseOutcomeDesc = prometheus.NewDesc(
		"urnetwork_st_ledger_v2_shadow_close_outcome_timestamp_seconds",
		"When the current epoch's latest scheduled shadow close of an offset before its boundary (B-72h, B-24h, B-4h) concluded, by outcome: pass, fail (a failing check, a build past 60 minutes, or a run that kept stopping), or skip. From st_publish, so every task worker reports the same.",
		[]string{"epoch", "offset", "outcome"},
		nil,
	)
	stShadowCloseFailingSinceDesc = prometheus.NewDesc(
		"urnetwork_st_ledger_v2_shadow_close_failing_since_timestamp_seconds",
		"While the current epoch's latest concluded scheduled shadow close failed: when it concluded, by its offset. A defect the epoch step would hit in the commit window; it clears when a later run passes.",
		[]string{"epoch", "offset"},
		nil,
	)
	stShadowCloseOverdueSinceDesc = prometheus.NewDesc(
		"urnetwork_st_ledger_v2_shadow_close_overdue_since_timestamp_seconds",
		"When an offset's scheduled shadow close of the current epoch became due, while 30 minutes later no run of it is recorded and the next offset is not due yet.",
		[]string{"epoch", "offset"},
		nil,
	)
	stUsageStatementMissingSinceDesc = prometheus.NewDesc(
		"urnetwork_st_ledger_v2_usage_statement_missing_since_timestamp_seconds",
		"When a v2 epoch's root commit confirmed, while 45 minutes later its usage statement is still not recorded: the next epoch's priced deposit is sized from it, validators audit the deposit against it, and the site's price watcher waits for it at /sn/evidence/history (kind epoch-usage-v2) before publishing the next entry.",
		[]string{"epoch"},
		nil,
	)
	stQuarantineDesc = prometheus.NewDesc(
		"urnetwork_st_ledger_v2_quarantine_timestamp_seconds",
		"When an epoch's root quarantined provider rows past its commit window's midpoint (a v2quarantine st_publish row): each row whose boundary binding answers failed a row-level invariant took the validators' semantics. The row's error names the count, the first rows and the ledger object that lists them all.",
		[]string{"epoch"},
		nil,
	)
	stPublishStepUnrecordedSinceDesc = prometheus.NewDesc(
		"urnetwork_st_publish_epoch_unrecorded_since_timestamp_seconds",
		"The current epoch's start, while st_publish holds no row of the epoch.",
		[]string{"epoch"},
		nil,
	)
	stPublishStepSampleDesc = prometheus.NewDesc(
		"urnetwork_st_publish_step_sample_timestamp_seconds",
		"When this process last reported the epoch steps. Each process serves its last report, so readers take the newest sample's series; a process that has not reported has none.",
		nil,
		nil,
	)
)

// The reasons a skipped row gives when its step's work was already done or
// owed nothing, as the settlement code words them. A skip for any other
// reason, or for one of these worded differently later, is reported.
var stPublishStepBenignSkips = []*regexp.Regexp{
	// a zero price owes no deposit (StDepositSizing.String)
	regexp.MustCompile(`^` + regexp.QuoteMeta(stDepositZeroPriceSkip)),
	// the epoch's deposit was made outside its chain (stDepositAttempt)
	regexp.MustCompile(`^epoch \d+ already has \d+ rao deposited$`),
	// a stage found the principal already credited or staged (stDepositFundAndSend)
	regexp.MustCompile(`^` + regexp.QuoteMeta(errStDepositAlreadyCredited.Error()) + `$`),
	regexp.MustCompile(`^\d+ rao already staged on the isolated deposit hotkey$`),
	// another sender made the write (stLedgerV2Send)
	regexp.MustCompile(`^already done: `),
	// the epoch's root was committed before this step (stLedgerV2RunEpoch)
	regexp.MustCompile(`^a root for epoch \d+ is already committed$`),
}

// The reasons a skipped row gives when its step can no longer happen: a
// deposit attempt that found its epoch passed (stDepositAttempt). A row of a
// deposit created after its epoch's end is a miss however it is worded, but
// the end is estimated from the head, minutes off for an epoch weeks back.
var stPublishStepMissedSkips = []*regexp.Regexp{
	regexp.MustCompile(`^epoch \d+ is not the current epoch `),
}

// One epoch as a report reads it.
type stPublishStepEpoch struct {
	epoch uint64
	start time.Time
	end   time.Time
	// set for an epoch v2 settles once it has ended: its close, commit and
	// finalize follow v2End
	v2            bool
	v2End         time.Time
	v2WindowClose time.Time
	// where the approvals of the epoch's root close: the next epoch's v2 end
	v2ApprovalClose time.Time
	// its st_publish rows, oldest first
	publishes []*model.StPublish
}

// What a report says of one step of one epoch: an outstanding step, an
// outcome, or both (a step due whose latest attempts failed).
type stPublishStepState struct {
	epoch            uint64
	step             string
	outstandingSince time.Time
	deadline         time.Time
	outcome          string
	outcomeTime      time.Time
}

type stPublishStepReport struct {
	sampleTime time.Time
	steps      []*stPublishStepState
	// the current epoch and its start, while st_publish holds no row of it
	// other than a scheduled shadow close's
	unrecordedEpoch uint64
	unrecordedSince time.Time
	// the current epoch's scheduled shadow closes (st_ledger_v2_shadow_schedule.go)
	shadows []*stShadowCloseState
	// the epochs whose root commit confirmed stUsageStatementGrace or more
	// before the report with no usage statement recorded, and when it confirmed
	statementsMissing []*stUsageStatementMissing
	// the epochs whose root quarantined rows, and when it was recorded
	// (st_ledger_v2_quarantine.go)
	quarantines map[uint64]time.Time
}

// A v2 epoch whose root is committed and whose usage statement is not recorded.
type stUsageStatementMissing struct {
	epoch     uint64
	committed time.Time
}

// How long after its root's commit confirms an epoch's usage statement may
// take before it is reported missing. The statement step runs on the sync turn
// after the mirror applies the commit, a minute or two at the finalized head,
// reads the root's provider chunks and publishes one small object; its task is
// bound at 30 minutes, and a failed read retries 15 seconds later.
const stUsageStatementGrace = 45 * time.Minute

// Reports the epochs at now; current is the epoch the chain is in, and
// challenge the time from a v2 commit to the end of its challenge window.
// Each epoch's steps are reported once each.
func stPublishStepReportAt(now time.Time, current uint64, epochs []*stPublishStepEpoch, challenge time.Duration) *stPublishStepReport {
	report := &stPublishStepReport{sampleTime: now}
	for _, epoch := range epochs {
		kindPublishes := map[string][]*model.StPublish{}
		recorded := 0
		for _, publish := range epoch.publishes {
			kindPublishes[publish.Kind] = append(kindPublishes[publish.Kind], publish)
			// a scheduled shadow close is not a step of the epoch
			if !StLedgerV2ShadowCloseKind(publish.Kind) {
				recorded++
			}
		}
		if epoch.epoch == current && recorded == 0 {
			report.unrecordedEpoch, report.unrecordedSince = epoch.epoch, epoch.start
		}
		if epoch.epoch == current {
			report.shadows = stShadowCloseStatesAt(now, epoch.epoch, epoch.end, epoch.publishes)
		}
		if quarantine := stLedgerV2QuarantineRow(epoch.publishes); quarantine != nil {
			if report.quarantines == nil {
				report.quarantines = map[uint64]time.Time{}
			}
			report.quarantines[epoch.epoch] = quarantine.UpdateTime
		}
		states := stPublishStepDeposit(now, epoch, kindPublishes)
		states = append(states, stPublishStepCloseAndCommit(now, epoch, kindPublishes)...)
		states = append(states, stPublishStepFinalize(now, epoch, kindPublishes, challenge)...)
		states = append(states, stPublishStepAnswers(kindPublishes)...)
		for _, state := range states {
			state.epoch = epoch.epoch
			report.steps = append(report.steps, state)
		}
	}
	return report
}

// The deposit, due from the epoch's start until its end. Its deposit_push and
// credit attempts are reported failing while it is due. A price published
// after the deposit's zero-price skip reopens its chain (st_deposit_late_entry.go),
// and the deposit is due again from the first attempt after the skip.
func stPublishStepDeposit(now time.Time, epoch *stPublishStepEpoch, kindPublishes map[string][]*model.StPublish) []*stPublishStepState {
	deposits := kindPublishes[model.StPublishKindDeposit]
	dueSince := epoch.start
	if concluded := stPublishStepConcluded(deposits, model.StPublishStatusConfirmed, model.StPublishStatusSkipped, model.StPublishStatusRefused); concluded != nil {
		reopenTime := stPublishStepDepositReopenTime(concluded, kindPublishes)
		if reopenTime.IsZero() {
			return stPublishStepConclusion(model.StPublishKindDeposit, concluded, epoch.end)
		}
		dueSince = reopenTime
	}
	if !now.Before(epoch.end.Add(stPublishStepDeadlineGrace)) {
		return []*stPublishStepState{{step: model.StPublishKindDeposit, outcome: StPublishStepOutcomeMissed, outcomeTime: epoch.end}}
	}
	depositState := &stPublishStepState{step: model.StPublishKindDeposit, outstandingSince: dueSince, deadline: epoch.end}
	stPublishStepFailing(depositState, deposits)
	states := []*stPublishStepState{depositState}
	pushState := &stPublishStepState{step: model.StPublishKindDepositPush}
	if stPublishStepFailing(pushState, kindPublishes[model.StPublishKindDepositPush]) {
		states = append(states, pushState)
	}
	return states
}

// When a price published after a zero-price skip reopened the deposit's
// chain: the first deposit_push or deposit row after the skip. Zero for any
// other concluding row, and for a skip no row follows.
func stPublishStepDepositReopenTime(concluded *model.StPublish, kindPublishes map[string][]*model.StPublish) time.Time {
	if concluded.Status != model.StPublishStatusSkipped || concluded.Error == nil || !strings.HasPrefix(*concluded.Error, stDepositZeroPriceSkip) {
		return time.Time{}
	}
	var reopenTime time.Time
	for _, kind := range []string{model.StPublishKindDepositPush, model.StPublishKindDeposit} {
		for _, publish := range kindPublishes[kind] {
			if publish.CreateTime.After(concluded.CreateTime) && (reopenTime.IsZero() || publish.CreateTime.Before(reopenTime)) {
				reopenTime = publish.CreateTime
			}
		}
	}
	return reopenTime
}

// A v2 epoch's close and commit, due from its end until its window closes. A
// missed close concludes the commit missed, so the commit carries the miss
// and the deadline, and the close is reported only while it is late.
func stPublishStepCloseAndCommit(now time.Time, epoch *stPublishStepEpoch, kindPublishes map[string][]*model.StPublish) []*stPublishStepState {
	if !epoch.v2 || now.Before(epoch.v2End) {
		return nil
	}
	commits := kindPublishes[model.StPublishKindV2Commit]
	if concluded := stPublishStepConcluded(commits, model.StPublishStatusConfirmed, model.StPublishStatusSkipped, model.StPublishStatusMissed); concluded != nil {
		return stPublishStepConclusion(model.StPublishKindV2Commit, concluded, time.Time{})
	}
	if !now.Before(epoch.v2WindowClose.Add(stPublishStepDeadlineGrace)) {
		return []*stPublishStepState{{step: model.StPublishKindV2Commit, outcome: StPublishStepOutcomeMissed, outcomeTime: epoch.v2WindowClose}}
	}
	commitState := &stPublishStepState{step: model.StPublishKindV2Commit, outstandingSince: epoch.v2End, deadline: epoch.v2WindowClose}
	stPublishStepFailing(commitState, commits)
	states := []*stPublishStepState{commitState}
	closes := kindPublishes[model.StPublishKindV2Close]
	if concluded := stPublishStepConcluded(closes, model.StPublishStatusConfirmed, model.StPublishStatusSkipped); concluded != nil {
		return append(states, stPublishStepConclusion(model.StPublishKindV2Close, concluded, time.Time{})...)
	}
	closeState := &stPublishStepState{step: model.StPublishKindV2Close, outstandingSince: epoch.v2End}
	stPublishStepFailing(closeState, closes)
	return append(states, closeState)
}

// The finalize of a v2 epoch's root, due once a commit of the epoch confirmed
// and its challenge window ended, until the next epoch's approvals close.
// Rows of a finalize with no confirmed commit here (one finalized inline by
// the next epoch's step) are reported by what they say.
func stPublishStepFinalize(now time.Time, epoch *stPublishStepEpoch, kindPublishes map[string][]*model.StPublish, challenge time.Duration) []*stPublishStepState {
	finalizes := kindPublishes[model.StPublishKindV2Finalize]
	if concluded := stPublishStepConcluded(finalizes, model.StPublishStatusConfirmed, model.StPublishStatusSkipped, model.StPublishStatusMissed); concluded != nil {
		return stPublishStepConclusion(model.StPublishKindV2Finalize, concluded, time.Time{})
	}
	finalizeState := &stPublishStepState{step: model.StPublishKindV2Finalize}
	committed := stPublishStepConcluded(kindPublishes[model.StPublishKindV2Commit], model.StPublishStatusConfirmed, model.StPublishStatusSkipped, model.StPublishStatusMissed)
	if epoch.v2 && committed != nil && committed.Status == model.StPublishStatusConfirmed {
		if !now.Before(epoch.v2ApprovalClose.Add(stPublishStepDeadlineGrace)) {
			return []*stPublishStepState{{step: model.StPublishKindV2Finalize, outcome: StPublishStepOutcomeMissed, outcomeTime: epoch.v2ApprovalClose}}
		}
		if dueTime := committed.UpdateTime.Add(challenge); !now.Before(dueTime) {
			finalizeState.outstandingSince, finalizeState.deadline = dueTime, epoch.v2ApprovalClose
		}
	}
	stPublishStepFailing(finalizeState, finalizes)
	if finalizeState.outstandingSince.IsZero() && finalizeState.outcome == "" {
		return nil
	}
	return []*stPublishStepState{finalizeState}
}

// Answers to demands on a v2 root, sent while demands are open: no answer is
// due by the clock, so only their outcomes are reported.
func stPublishStepAnswers(kindPublishes map[string][]*model.StPublish) []*stPublishStepState {
	answers := kindPublishes[model.StPublishKindV2Answer]
	answerState := &stPublishStepState{step: model.StPublishKindV2Answer}
	if stPublishStepFailing(answerState, answers) {
		return []*stPublishStepState{answerState}
	}
	if concluded := stPublishStepConcluded(answers, model.StPublishStatusConfirmed, model.StPublishStatusSkipped, model.StPublishStatusMissed); concluded != nil {
		return stPublishStepConclusion(model.StPublishKindV2Answer, concluded, time.Time{})
	}
	return nil
}

// The latest row with one of the statuses, or nil.
func stPublishStepConcluded(publishes []*model.StPublish, statuses ...string) *model.StPublish {
	var concluded *model.StPublish
	for _, publish := range publishes {
		if slices.Contains(statuses, publish.Status) {
			concluded = publish
		}
	}
	return concluded
}

// What a concluding row reports: nothing for a success or a benign skip, else
// its outcome. A row created at or after missedFrom, when set, misses whatever
// it says: a deposit attempt after its epoch's end skips because the epoch
// passed.
func stPublishStepConclusion(step string, concluded *model.StPublish, missedFrom time.Time) []*stPublishStepState {
	outcome := ""
	switch concluded.Status {
	case model.StPublishStatusMissed, model.StPublishStatusRefused:
		outcome = StPublishStepOutcomeMissed
	case model.StPublishStatusSkipped:
		if stPublishStepSkipMissed(concluded.Error) || (!missedFrom.IsZero() && !concluded.CreateTime.Before(missedFrom)) {
			outcome = StPublishStepOutcomeMissed
		} else if !stPublishStepSkipBenign(concluded.Error) {
			outcome = StPublishStepOutcomeSkipped
		}
	}
	if outcome == "" {
		return nil
	}
	return []*stPublishStepState{{step: step, outcome: outcome, outcomeTime: concluded.UpdateTime}}
}

// Reports a step's latest attempts failing on state, and whether they are:
// failing since the first failed row after the last row resolved otherwise
// was created. A pending row, an attempt still running, neither starts nor
// ends a streak. A failure that repeats with the same reason resolves the same
// row again (stDepositRecordFailure), which moves its update time and keeps
// its create time.
func stPublishStepFailing(state *stPublishStepState, publishes []*model.StPublish) bool {
	var since time.Time
	for _, publish := range publishes {
		switch publish.Status {
		case model.StPublishStatusPending:
		case model.StPublishStatusFailed:
			if since.IsZero() {
				since = publish.CreateTime
			}
		default:
			since = time.Time{}
		}
	}
	if since.IsZero() {
		return false
	}
	state.outcome, state.outcomeTime = StPublishStepOutcomeFailed, since
	return true
}

// Reports whether a skipped row's reason says its step's work was already done
// or owed nothing. A skip with no reason is a stage that found nothing to send.
func stPublishStepSkipBenign(reason *string) bool {
	if reason == nil || *reason == "" {
		return true
	}
	return slices.ContainsFunc(stPublishStepBenignSkips, func(benign *regexp.Regexp) bool {
		return benign.MatchString(*reason)
	})
}

// Reports whether a skipped row's reason says its step can no longer happen.
func stPublishStepSkipMissed(reason *string) bool {
	return reason != nil && slices.ContainsFunc(stPublishStepMissedSkips, func(missed *regexp.Regexp) bool {
		return missed.MatchString(*reason)
	})
}

// The epochs a report covers on a sync turn's chain clock, newest first, and
// the epoch the chain is in: the pending epoch when the contract's roll lags.
// Times are estimated from the head at blockSeconds a block.
func stPublishStepClock(state *StEpochState, blockSeconds int64) ([]*stPublishStepEpoch, uint64, error) {
	if state.TEpochBlocks == 0 {
		return nil, 0, errors.New("st epoch steps: the epoch clock has no epoch length")
	}
	current := max(state.Epoch, state.PendingEpoch)
	startBlock := state.EpochStartBlock + (current-state.Epoch)*state.TEpochBlocks
	at := func(block uint64) time.Time {
		return stEstimateBlockTime(state.HeadBlock, state.HeadBlockTime, block, blockSeconds)
	}
	epochs := []*stPublishStepEpoch{}
	for back := uint64(0); back < stPublishStepReportEpochs && back <= current && back*state.TEpochBlocks <= startBlock; back += 1 {
		block := startBlock - back*state.TEpochBlocks
		epochs = append(epochs, &stPublishStepEpoch{
			epoch: current - back,
			start: at(block),
			end:   at(block + state.TEpochBlocks),
		})
	}
	return epochs, current, nil
}

// What a report reads besides the turn's clock.
type stPublishStepSources struct {
	// reports whether v2 settles the epoch
	v2Epoch func(epoch uint64) (bool, error)
	// v2's end of the epoch and the length of its close and commit window, in blocks
	v2Window func(epoch uint64) (uint64, uint64, error)
	// the epoch's st_publish rows, oldest first
	publishes func(epoch uint64) []*model.StPublish
	// reports whether the epoch's usage statement is recorded; nil reads none
	statementRecorded func(epoch uint64) (bool, error)
}

// Reads a report at now from the settlement: whether v2 settles each epoch
// (stV1EpochAllowed), v2's windows (vault2, read once per epoch and cached),
// and st_publish.
func stPublishStepRead(ctx context.Context, cfg *StConfig, state *StEpochState, now time.Time) (*stPublishStepReport, error) {
	sources := &stPublishStepSources{
		v2Epoch: func(epoch uint64) (bool, error) {
			v1, err := stV1EpochAllowed(ctx, cfg, epoch)
			return !v1, err
		},
		v2Window: func(epoch uint64) (uint64, uint64, error) {
			_, client, err := stLedgerV2Require()
			if err != nil {
				return 0, 0, err
			}
			return stLedgerV2Window(ctx, cfg, client, epoch)
		},
		publishes: func(epoch uint64) []*model.StPublish {
			return model.GetStPublishes(ctx, cfg.DeploymentKey(), epoch)
		},
		statementRecorded: func(epoch uint64) (bool, error) {
			record, err := stDemandReadEpochUsage(ctx, cfg, epoch)
			return record != nil && 0 < len(record.Statement), err
		},
	}
	return stPublishStepReadFrom(state, stLedgerV2BlockSeconds(cfg), now, sources)
}

// Reads a report at now on the turn's clock from sources. v2's windows are
// read only for an epoch that has ended: its steps follow its end.
func stPublishStepReadFrom(state *StEpochState, blockSeconds int64, now time.Time, sources *stPublishStepSources) (*stPublishStepReport, error) {
	epochs, current, err := stPublishStepClock(state, blockSeconds)
	if err != nil {
		return nil, err
	}
	at := func(block uint64) time.Time {
		return stEstimateBlockTime(state.HeadBlock, state.HeadBlockTime, block, blockSeconds)
	}
	for _, epoch := range epochs {
		v2, err := sources.v2Epoch(epoch.epoch)
		if err != nil {
			return nil, err
		}
		if v2 && !now.Before(epoch.end) {
			end, window, err := sources.v2Window(epoch.epoch)
			if err != nil {
				return nil, err
			}
			nextEnd, _, err := sources.v2Window(epoch.epoch + 1)
			if err != nil {
				return nil, err
			}
			epoch.v2, epoch.v2End, epoch.v2WindowClose, epoch.v2ApprovalClose = true, at(end), at(end+window), at(nextEnd)
		}
		epoch.publishes = sources.publishes(epoch.epoch)
	}
	challenge := time.Duration(stLedgerV2ChallengeBlocks*blockSeconds) * time.Second
	report := stPublishStepReportAt(now, current, epochs, challenge)
	// a root committed with no usage statement recorded after the grace
	if sources.statementRecorded != nil {
		for _, epoch := range epochs {
			commits := []*model.StPublish{}
			for _, publish := range epoch.publishes {
				if publish.Kind == model.StPublishKindV2Commit {
					commits = append(commits, publish)
				}
			}
			commit := stPublishStepConcluded(commits, model.StPublishStatusConfirmed)
			if !epoch.v2 || commit == nil || now.Before(commit.UpdateTime.Add(stUsageStatementGrace)) {
				continue
			}
			recorded, err := sources.statementRecorded(epoch.epoch)
			if err != nil {
				return nil, err
			}
			if !recorded {
				report.statementsMissing = append(report.statementsMissing, &stUsageStatementMissing{epoch: epoch.epoch, committed: commit.UpdateTime})
			}
		}
	}
	return report, nil
}

// Serves the latest report. A report replaces the last one whole and is never
// changed after, so a push never reads one half written.
type stPublishStepCollector struct {
	stateLock sync.Mutex
	report    *stPublishStepReport
	// when this process last began a report
	reportTime time.Time
}

var stPublishStepReports = &stPublishStepCollector{}

func init() {
	prometheus.MustRegister(stPublishStepReports)
}

// StPublishStepMetrics reports the epoch steps on a sync turn's chain clock, at
// most every stPublishStepReportInterval in this process, and the close
// horizons at most every stCloseHorizonReportInterval. It never stops the turn:
// a report that fails is logged at Error and leaves the last one.
func StPublishStepMetrics(ctx context.Context, state *StEpochState) {
	cfg := stConfig()
	if cfg == nil || !cfg.Enabled || state == nil {
		return
	}
	now := server.NowUtc()
	// The standing authorities the close depends on, on their own interval
	// (st_close_horizon_metrics.go).
	stCloseHorizonMetrics(ctx, cfg, state, now)
	if !stPublishStepReports.begin(now) {
		return
	}
	server.HandleError(func() {
		report, err := stPublishStepRead(ctx, cfg, state, now)
		if err != nil {
			glog.Errorf("[st]epoch steps were not reported: %s\n", stScrubEndpoints(err.Error()))
			return
		}
		stPublishStepReports.set(report)
	})
}

// Testing_ResetStPublishStepReports forgets this process's last report, so the
// next sync turn reports at once.
func Testing_ResetStPublishStepReports() {
	stPublishStepReports.stateLock.Lock()
	defer stPublishStepReports.stateLock.Unlock()
	stPublishStepReports.report, stPublishStepReports.reportTime = nil, time.Time{}
}

// Reports whether a report is due at now, and if so takes it.
func (self *stPublishStepCollector) begin(now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.reportTime.IsZero() && now.Sub(self.reportTime) < stPublishStepReportInterval {
		return false
	}
	self.reportTime = now
	return true
}

func (self *stPublishStepCollector) set(report *stPublishStepReport) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.report = report
}

func (self *stPublishStepCollector) Describe(descs chan<- *prometheus.Desc) {
	descs <- stPublishStepOutstandingSinceDesc
	descs <- stPublishStepDeadlineDesc
	descs <- stPublishStepOutcomeDesc
	descs <- stPublishStepUnrecordedSinceDesc
	descs <- stPublishStepSampleDesc
	descs <- stShadowCloseOutcomeDesc
	descs <- stShadowCloseFailingSinceDesc
	descs <- stShadowCloseOverdueSinceDesc
	descs <- stUsageStatementMissingSinceDesc
	descs <- stQuarantineDesc
}

// A step reported twice keeps its first state: a repeated series would fail
// the process's whole gather, and with it every metric of its push.
func (self *stPublishStepCollector) Collect(metrics chan<- prometheus.Metric) {
	self.stateLock.Lock()
	report := self.report
	self.stateLock.Unlock()
	if report == nil {
		return
	}
	seen := map[[2]string]bool{}
	for _, state := range report.steps {
		epoch := strconv.FormatUint(state.epoch, 10)
		if seen[[2]string{epoch, state.step}] {
			continue
		}
		seen[[2]string{epoch, state.step}] = true
		if !state.outstandingSince.IsZero() {
			metrics <- prometheus.MustNewConstMetric(stPublishStepOutstandingSinceDesc, prometheus.GaugeValue, stLedgerV2Timestamp(state.outstandingSince), epoch, state.step)
		}
		if !state.deadline.IsZero() {
			metrics <- prometheus.MustNewConstMetric(stPublishStepDeadlineDesc, prometheus.GaugeValue, stLedgerV2Timestamp(state.deadline), epoch, state.step)
		}
		if state.outcome != "" {
			metrics <- prometheus.MustNewConstMetric(stPublishStepOutcomeDesc, prometheus.GaugeValue, stLedgerV2Timestamp(state.outcomeTime), epoch, state.step, state.outcome)
		}
	}
	if !report.unrecordedSince.IsZero() {
		metrics <- prometheus.MustNewConstMetric(stPublishStepUnrecordedSinceDesc, prometheus.GaugeValue, stLedgerV2Timestamp(report.unrecordedSince), strconv.FormatUint(report.unrecordedEpoch, 10))
	}
	metrics <- prometheus.MustNewConstMetric(stPublishStepSampleDesc, prometheus.GaugeValue, stLedgerV2Timestamp(report.sampleTime))
	for _, shadow := range report.shadows {
		epoch := strconv.FormatUint(shadow.epoch, 10)
		if shadow.outcome != "" {
			metrics <- prometheus.MustNewConstMetric(stShadowCloseOutcomeDesc, prometheus.GaugeValue, stLedgerV2Timestamp(shadow.outcomeTime), epoch, shadow.offset, shadow.outcome)
		}
		if !shadow.overdueFrom.IsZero() {
			metrics <- prometheus.MustNewConstMetric(stShadowCloseOverdueSinceDesc, prometheus.GaugeValue, stLedgerV2Timestamp(shadow.overdueFrom), epoch, shadow.offset)
		}
	}
	for epoch, recorded := range report.quarantines {
		metrics <- prometheus.MustNewConstMetric(stQuarantineDesc, prometheus.GaugeValue, stLedgerV2Timestamp(recorded), strconv.FormatUint(epoch, 10))
	}
	for _, missing := range report.statementsMissing {
		metrics <- prometheus.MustNewConstMetric(stUsageStatementMissingSinceDesc, prometheus.GaugeValue, stLedgerV2Timestamp(missing.committed), strconv.FormatUint(missing.epoch, 10))
	}
	if failing := stShadowCloseFailing(report.shadows); failing != nil {
		metrics <- prometheus.MustNewConstMetric(stShadowCloseFailingSinceDesc, prometheus.GaugeValue, stLedgerV2Timestamp(failing.outcomeTime), strconv.FormatUint(failing.epoch, 10), failing.offset)
	}
}
