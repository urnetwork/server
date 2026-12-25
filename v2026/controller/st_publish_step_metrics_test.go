package controller

// st_publish_step_metrics_test.go — the epoch step report (st_publish_step_metrics.go)
// on Main's st_publish history of epochs 5 to 10, replayed as each row stood at
// an instant, and on the cases that history has not had.
//
// The defect: nothing reported a settlement step that failed, missed or never
// ran. Epoch 7's deposit_push failed from 2026-11-20 19:46 until its epoch
// ended, epoch 7's and epoch 9's commit windows closed with no root, and
// epoch 10's deposit recorded no row at all from 2026-12-11 18:36; each was
// found by hand, days later. The alert rules on the report are in warp
// grafana/alerting/sn-epoch-steps.yml.

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const stPublishStepTestTimeLayout = "2006-01-02 15:04:05"

func stPublishStepTestTime(t testing.TB, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(stPublishStepTestTimeLayout, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.UTC()
}

// One st_publish row as it ended: created, then resolved at updated.
func stPublishStepTestRow(t testing.TB, kind string, status string, created string, updated string, reason string) *model.StPublish {
	t.Helper()
	publish := &model.StPublish{
		Kind:       kind,
		Status:     status,
		CreateTime: stPublishStepTestTime(t, created),
		UpdateTime: stPublishStepTestTime(t, updated),
	}
	if reason != "" {
		publish.Error = &reason
	}
	return publish
}

// The rows as they stood at an instant: a row not yet created is absent, and
// one created but not yet resolved is pending.
func stPublishStepTestRowsAt(publishes []*model.StPublish, at time.Time) []*model.StPublish {
	rows := []*model.StPublish{}
	for _, publish := range publishes {
		switch {
		case at.Before(publish.CreateTime):
		case at.Before(publish.UpdateTime):
			rows = append(rows, &model.StPublish{Kind: publish.Kind, Status: model.StPublishStatusPending, CreateTime: publish.CreateTime, UpdateTime: publish.CreateTime})
		default:
			rows = append(rows, publish)
		}
	}
	return rows
}

// Main's st_publish rows of epochs 5 to 10 through 2026-12-14 (deposit,
// deposit_push and v2 kinds; tx hashes and long reasons left out).
func stPublishStepTestMainHistory(t testing.TB) map[uint64][]*model.StPublish {
	row := func(kind string, status string, created string, updated string, reason string) *model.StPublish {
		return stPublishStepTestRow(t, kind, status, created, updated, reason)
	}
	zeroPrice := func(epoch uint64) string {
		return (&StDepositSizing{Epoch: epoch, SourceEpoch: epoch - 1, ZeroPrice: true, Note: fmt.Sprintf("epoch %d signed payout artifact is not published yet", epoch-1)}).String()
	}
	history := map[uint64][]*model.StPublish{
		5: {
			row(model.StPublishKindDeposit, model.StPublishStatusSkipped, "2026-11-06 18:27:43", "2026-11-06 18:27:43", zeroPrice(5)),
			row(model.StPublishKindV2Close, model.StPublishStatusConfirmed, "2026-11-13 18:28:32", "2026-11-13 18:29:04", ""),
			row(model.StPublishKindV2Commit, model.StPublishStatusConfirmed, "2026-11-13 18:52:55", "2026-11-13 18:53:28", ""),
			row(model.StPublishKindV2Finalize, model.StPublishStatusConfirmed, "2026-11-15 18:54:04", "2026-11-15 18:54:39", ""),
		},
		6: {
			row(model.StPublishKindDeposit, model.StPublishStatusSkipped, "2026-11-13 18:28:32", "2026-11-13 18:28:32", zeroPrice(6)),
			row(model.StPublishKindV2Close, model.StPublishStatusConfirmed, "2026-11-20 18:29:56", "2026-11-20 18:30:27", ""),
			row(model.StPublishKindV2Commit, model.StPublishStatusConfirmed, "2026-11-20 19:45:05", "2026-11-20 19:45:39", ""),
			row(model.StPublishKindV2Finalize, model.StPublishStatusConfirmed, "2026-11-22 19:49:51", "2026-11-22 19:50:28", ""),
		},
		7: {},
		8: {
			row(model.StPublishKindDeposit, model.StPublishStatusSkipped, "2026-12-01 01:21:02", "2026-12-01 01:21:02", zeroPrice(8)),
			row(model.StPublishKindV2Close, model.StPublishStatusConfirmed, "2026-12-04 18:35:55", "2026-12-04 18:36:30", ""),
			row(model.StPublishKindV2Commit, model.StPublishStatusConfirmed, "2026-12-04 18:39:02", "2026-12-04 18:39:39", ""),
			row(model.StPublishKindV2Finalize, model.StPublishStatusConfirmed, "2026-12-06 18:40:16", "2026-12-06 18:40:52", ""),
		},
		9: {
			row(model.StPublishKindDepositPush, model.StPublishStatusConfirmed, "2026-12-04 18:42:39", "2026-12-04 18:43:15", ""),
			row(model.StPublishKindDeposit, model.StPublishStatusConfirmed, "2026-12-04 18:43:15", "2026-12-04 18:43:51", ""),
			row(model.StPublishKindV2Close, model.StPublishStatusConfirmed, "2026-12-11 18:36:21", "2026-12-11 18:36:52", ""),
			row(model.StPublishKindV2Commit, model.StPublishStatusMissed, "2026-12-11 22:37:45", "2026-12-11 22:37:45", "commit window closed at block 9702028"),
		},
		10: {},
	}
	// epoch 7's deposit_push: 15 attempts refused for want of USDC every 15
	// minutes, then one in flight from 23:32:48 that failed when its epoch ended
	shortfall := "fund demand deposit: demand: the USDC wallet cannot cover the shortfall"
	for _, created := range []string{"19:46:32", "20:01:37", "20:16:42", "20:31:46", "20:46:51", "21:01:56", "21:17:01", "21:32:06", "21:47:13", "22:02:17", "22:17:22", "22:32:27", "22:47:32", "23:02:37", "23:17:42"} {
		history[7] = append(history[7], row(model.StPublishKindDepositPush, model.StPublishStatusFailed, "2026-11-20 "+created, "2026-11-20 "+created, shortfall))
	}
	history[7] = append(history[7],
		row(model.StPublishKindDepositPush, model.StPublishStatusFailed, "2026-11-20 23:32:48", "2026-11-27 18:33:41", "fund demand deposit: st: epoch 7 staging stops 150 blocks before the deposit deadline"),
		row(model.StPublishKindV2Close, model.StPublishStatusConfirmed, "2026-11-27 18:33:56", "2026-11-27 18:34:28", ""),
		row(model.StPublishKindDeposit, model.StPublishStatusSkipped, "2026-11-27 18:34:43", "2026-11-27 18:34:43", "epoch 7 is not the current epoch (rolled 8, pending 8)"),
		row(model.StPublishKindV2Commit, model.StPublishStatusMissed, "2026-11-27 22:34:06", "2026-11-27 22:34:06", "commit window closed at block 9601228"),
	)
	return history
}

// Epoch n starts at block 9,600,028 + (n - 8) x 50,400, at 12 s a block.
func stPublishStepTestStartBlock(epoch uint64) uint64 {
	return 9_600_028 + epoch*50_400 - 8*50_400
}

// The sync turn's state at an instant, with the head at the start of the
// epoch the instant is in, at the time Main's v2 close of the epoch before
// shows it began; and the sources a report reads, from the history.
func stPublishStepTestTurn(t testing.TB, history map[uint64][]*model.StPublish, at time.Time) (*StEpochState, *stPublishStepSources) {
	starts := map[uint64]time.Time{
		7:  stPublishStepTestTime(t, "2026-11-20 18:29:30"),
		8:  stPublishStepTestTime(t, "2026-11-27 18:33:30"),
		9:  stPublishStepTestTime(t, "2026-12-04 18:35:30"),
		10: stPublishStepTestTime(t, "2026-12-11 18:36:00"),
		11: stPublishStepTestTime(t, "2026-12-18 18:38:00"),
	}
	current := uint64(0)
	for epoch, start := range starts {
		if !at.Before(start) && current < epoch {
			current = epoch
		}
	}
	if current == 0 {
		t.Fatalf("no epoch at %s", at)
	}
	state := &StEpochState{
		Epoch:           current,
		PendingEpoch:    current,
		EpochStartBlock: stPublishStepTestStartBlock(current),
		TEpochBlocks:    50_400,
		HeadBlock:       stPublishStepTestStartBlock(current),
		HeadBlockTime:   starts[current],
	}
	sources := &stPublishStepSources{
		v2Epoch: func(epoch uint64) (bool, error) {
			return 4 <= epoch, nil
		},
		v2Window: func(epoch uint64) (uint64, uint64, error) {
			return stPublishStepTestStartBlock(epoch + 1), 1_200, nil
		},
		publishes: func(epoch uint64) []*model.StPublish {
			return stPublishStepTestRowsAt(history[epoch], at)
		},
	}
	return state, sources
}

// A report as sorted lines: "<epoch> <step> due <since> deadline <deadline>
// <outcome> <time>", and "<epoch> unrecorded <since>".
func stPublishStepTestLines(report *stPublishStepReport) []string {
	format := func(value time.Time) string {
		return value.UTC().Format("01-02 15:04:05")
	}
	lines := []string{}
	for _, state := range report.steps {
		line := fmt.Sprintf("%d %s", state.epoch, state.step)
		if !state.outstandingSince.IsZero() {
			line += " due " + format(state.outstandingSince)
		}
		if !state.deadline.IsZero() {
			line += " deadline " + format(state.deadline)
		}
		if state.outcome != "" {
			line += " " + state.outcome + " " + format(state.outcomeTime)
		}
		lines = append(lines, line)
	}
	if !report.unrecordedSince.IsZero() {
		lines = append(lines, fmt.Sprintf("%d unrecorded %s", report.unrecordedEpoch, format(report.unrecordedSince)))
	}
	sort.Strings(lines)
	return lines
}

// Main's history replayed: the report says what each incident needed said,
// when it happened, and nothing of the steps that ran in time.
//   - 11-20: epoch 7's deposit is due from the boundary and its deposit_push
//     fails from 19:46:32, through the attempt that stayed in flight for days;
//   - 11-27: epoch 7's deposit concludes skipped after its epoch ended, a
//     miss, and the new epoch 8 records nothing; epoch 7's commit is due with
//     its window's deadline until its row says missed;
//   - 12-01: epoch 8's zero-price skip concludes its deposit;
//   - 12-11 to 14: epoch 10 records nothing and its deposit is due toward its
//     12-18 deadline, while epoch 9's commit is due until it misses;
//   - 12-18, if nothing changes: epoch 10's deposit is missed at its end.
func TestStPublishStepReportReplaysMainHistory(t *testing.T) {
	history := stPublishStepTestMainHistory(t)
	for _, c := range []struct {
		at    string
		lines []string
	}{
		{"2026-11-20 20:10:00", []string{
			"7 deposit due 11-20 18:29:30 deadline 11-27 18:29:30",
			"7 deposit_push failed 11-20 19:46:32",
		}},
		{"2026-11-24 12:00:00", []string{
			"7 deposit due 11-20 18:29:30 deadline 11-27 18:29:30",
			"7 deposit_push failed 11-20 19:46:32",
		}},
		{"2026-11-27 19:00:00", []string{
			"7 deposit missed 11-27 18:34:43",
			"7 v2commit due 11-27 18:33:30 deadline 11-27 22:33:30",
			"8 deposit due 11-27 18:33:30 deadline 12-04 18:33:30",
			"8 unrecorded 11-27 18:33:30",
		}},
		{"2026-11-27 23:00:00", []string{
			"7 deposit missed 11-27 18:34:43",
			"7 v2commit missed 11-27 22:34:06",
			"8 deposit due 11-27 18:33:30 deadline 12-04 18:33:30",
			"8 unrecorded 11-27 18:33:30",
		}},
		{"2026-12-01 02:00:00", []string{
			"7 deposit missed 11-27 18:34:43",
			"7 v2commit missed 11-27 22:34:06",
		}},
		{"2026-12-04 19:00:00", []string{
			"7 deposit missed 11-27 18:34:43",
			"7 v2commit missed 11-27 22:34:06",
		}},
		// epoch 8's finalize: due when its challenge window ends, 48 hours
		// after its commit, while its send is in flight; done at 18:40:52
		{"2026-12-06 18:40:30", []string{
			"7 deposit missed 11-27 18:34:43",
			"7 v2commit missed 11-27 22:34:06",
			"8 v2finalize due 12-06 18:39:39 deadline 12-11 18:35:30",
		}},
		{"2026-12-06 19:00:00", []string{
			"7 deposit missed 11-27 18:34:43",
			"7 v2commit missed 11-27 22:34:06",
		}},
		{"2026-12-11 19:10:00", []string{
			"10 deposit due 12-11 18:36:00 deadline 12-18 18:36:00",
			"10 unrecorded 12-11 18:36:00",
			"9 v2commit due 12-11 18:36:00 deadline 12-11 22:36:00",
		}},
		{"2026-12-11 23:00:00", []string{
			"10 deposit due 12-11 18:36:00 deadline 12-18 18:36:00",
			"10 unrecorded 12-11 18:36:00",
			"9 v2commit missed 12-11 22:37:45",
		}},
		{"2026-12-14 19:00:00", []string{
			"10 deposit due 12-11 18:36:00 deadline 12-18 18:36:00",
			"10 unrecorded 12-11 18:36:00",
			"9 v2commit missed 12-11 22:37:45",
		}},
		{"2026-12-18 19:00:00", []string{
			"10 deposit missed 12-18 18:38:00",
			"10 v2close due 12-18 18:38:00",
			"10 v2commit due 12-18 18:38:00 deadline 12-18 22:38:00",
			"11 deposit due 12-18 18:38:00 deadline 12-25 18:38:00",
			"11 unrecorded 12-18 18:38:00",
			"9 v2commit missed 12-11 22:37:45",
		}},
	} {
		at := stPublishStepTestTime(t, c.at)
		state, sources := stPublishStepTestTurn(t, history, at)
		report, err := stPublishStepReadFrom(state, 12, at, sources)
		if err != nil {
			t.Fatalf("%s: %v", c.at, err)
		}
		want := c.lines
		if want == nil {
			want = []string{}
		}
		if got := stPublishStepTestLines(report); !slices.Equal(got, want) {
			t.Errorf("%s reported\n  %q\nwant\n  %q", c.at, got, want)
		}
		if !report.sampleTime.Equal(at) {
			t.Errorf("%s sampled at %s", c.at, report.sampleTime)
		}
	}
}

// A v2 root's finalize is due from the end of its challenge window, 48 hours
// after its commit confirmed, until the next epoch's end, where its approvals
// close; with no conclusion by then it is missed.
func TestStPublishStepFinalizeIsDueAfterTheChallengeWindow(t *testing.T) {
	commitTime := stPublishStepTestTime(t, "2026-12-04 18:39:39")
	epoch := func(publishes ...*model.StPublish) []*stPublishStepEpoch {
		return []*stPublishStepEpoch{{
			epoch:           8,
			start:           stPublishStepTestTime(t, "2026-11-27 18:35:30"),
			end:             stPublishStepTestTime(t, "2026-12-04 18:35:30"),
			v2:              true,
			v2End:           stPublishStepTestTime(t, "2026-12-04 18:35:30"),
			v2WindowClose:   stPublishStepTestTime(t, "2026-12-04 22:35:30"),
			v2ApprovalClose: stPublishStepTestTime(t, "2026-12-11 18:35:30"),
			publishes: append([]*model.StPublish{
				stPublishStepTestRow(t, model.StPublishKindDeposit, model.StPublishStatusConfirmed, "2026-11-27 18:40:00", "2026-11-27 18:41:00", ""),
				stPublishStepTestRow(t, model.StPublishKindV2Close, model.StPublishStatusConfirmed, "2026-12-04 18:35:55", "2026-12-04 18:36:30", ""),
				{Kind: model.StPublishKindV2Commit, Status: model.StPublishStatusConfirmed, CreateTime: commitTime.Add(-30 * time.Second), UpdateTime: commitTime},
			}, publishes...),
		}}
	}
	challenge := 48 * time.Hour
	failed := stPublishStepTestRow(t, model.StPublishKindV2Finalize, model.StPublishStatusFailed, "2026-12-06 18:41:00", "2026-12-06 18:41:30", "send failed")
	confirmed := stPublishStepTestRow(t, model.StPublishKindV2Finalize, model.StPublishStatusConfirmed, "2026-12-06 18:46:00", "2026-12-06 18:46:30", "")
	missed := stPublishStepTestRow(t, model.StPublishKindV2Finalize, model.StPublishStatusMissed, "2026-12-11 18:36:00", "2026-12-11 18:36:00", "approvals closed at block 9700828 with 0 of 1")
	for _, c := range []struct {
		name      string
		at        string
		publishes []*model.StPublish
		lines     []string
	}{
		{"in the challenge window", "2026-12-06 18:00:00", nil, []string{}},
		{"past the challenge window", "2026-12-06 20:00:00", nil, []string{"8 v2finalize due 12-06 18:39:39 deadline 12-11 18:35:30"}},
		{"its send failing", "2026-12-06 20:00:00", []*model.StPublish{failed}, []string{"8 v2finalize due 12-06 18:39:39 deadline 12-11 18:35:30 failed 12-06 18:41:00"}},
		{"finalized after a failed send", "2026-12-06 20:00:00", []*model.StPublish{failed, confirmed}, []string{}},
		{"concluded missed", "2026-12-11 18:40:00", []*model.StPublish{missed}, []string{"8 v2finalize missed 12-11 18:36:00"}},
		{"no conclusion inside the grace", "2026-12-11 18:45:00", nil, []string{"8 v2finalize due 12-06 18:39:39 deadline 12-11 18:35:30"}},
		{"no conclusion past the grace", "2026-12-11 18:51:00", nil, []string{"8 v2finalize missed 12-11 18:35:30"}},
	} {
		report := stPublishStepReportAt(stPublishStepTestTime(t, c.at), 9, epoch(c.publishes...), challenge)
		if got := stPublishStepTestLines(report); !slices.Equal(got, c.lines) {
			t.Errorf("%s: reported %q, want %q", c.name, got, c.lines)
		}
	}
}

// A step fails from the first failed row after the last row that resolved
// otherwise; a pending row, an attempt in flight, neither starts nor ends it.
func TestStPublishStepFailingSinceTheStreakBegan(t *testing.T) {
	row := func(status string, minute int) *model.StPublish {
		at := stPublishStepTestTime(t, "2026-12-11 19:00:00").Add(time.Duration(minute) * time.Minute)
		return &model.StPublish{Kind: model.StPublishKindV2Commit, Status: status, CreateTime: at, UpdateTime: at}
	}
	for _, c := range []struct {
		name      string
		publishes []*model.StPublish
		since     int
	}{
		{"no rows", nil, -1},
		{"one failure", []*model.StPublish{row(model.StPublishStatusFailed, 1)}, 1},
		{"failures across an attempt in flight", []*model.StPublish{row(model.StPublishStatusFailed, 1), row(model.StPublishStatusPending, 2), row(model.StPublishStatusFailed, 3)}, 1},
		{"an attempt in flight after a failure", []*model.StPublish{row(model.StPublishStatusFailed, 1), row(model.StPublishStatusPending, 2)}, 1},
		{"a failure after a success", []*model.StPublish{row(model.StPublishStatusFailed, 1), row(model.StPublishStatusConfirmed, 2), row(model.StPublishStatusFailed, 3)}, 3},
		{"a success after failures", []*model.StPublish{row(model.StPublishStatusFailed, 1), row(model.StPublishStatusFailed, 2), row(model.StPublishStatusConfirmed, 3)}, -1},
		{"a skip after a failure", []*model.StPublish{row(model.StPublishStatusFailed, 1), row(model.StPublishStatusSkipped, 2)}, -1},
		{"only an attempt in flight", []*model.StPublish{row(model.StPublishStatusPending, 1)}, -1},
	} {
		state := &stPublishStepState{}
		failing := stPublishStepFailing(state, c.publishes)
		if failing != (0 <= c.since) {
			t.Errorf("%s: failing %v", c.name, failing)
			continue
		}
		if failing && (state.outcome != StPublishStepOutcomeFailed || !state.outcomeTime.Equal(row(model.StPublishStatusFailed, c.since).CreateTime)) {
			t.Errorf("%s: %s since %s, want failed at minute %d", c.name, state.outcome, state.outcomeTime, c.since)
		}
	}
	// a failure repeated with the same reason resolves its row again: it has
	// failed since the row was created, however recently it was resolved
	again := row(model.StPublishStatusFailed, 1)
	again.UpdateTime = again.CreateTime.Add(3 * time.Hour)
	state := &stPublishStepState{}
	if !stPublishStepFailing(state, []*model.StPublish{again}) || !state.outcomeTime.Equal(again.CreateTime) {
		t.Errorf("a failed row resolved again: failing since %s, want %s", state.outcomeTime, again.CreateTime)
	}
}

// A skip is quiet only when its reason says the step's work was done or owed
// nothing, worded as the settlement code words it; a deposit that found its
// epoch passed is a miss; any other skip, or one worded otherwise, is reported.
func TestStPublishStepSkipReasons(t *testing.T) {
	text := func(value string) *string {
		return &value
	}
	for _, c := range []struct {
		reason  *string
		outcome string
	}{
		{nil, ""},
		{text(""), ""},
		{text((&StDepositSizing{Epoch: 9, SourceEpoch: 8, ZeroPrice: true}).String()), ""},
		{text(fmt.Sprintf("epoch %d already has %s rao deposited", 9, "1000000000")), ""},
		{text(errStDepositAlreadyCredited.Error()), ""},
		{text(fmt.Sprintf("%s rao already staged on the isolated deposit hotkey", "500")), ""},
		{text("already done: NoPendingRoot"), ""},
		{text(fmt.Sprintf("a root for epoch %d is already committed", 9)), ""},
		{text(fmt.Sprintf("epoch %d is not the current epoch (rolled %d, pending %d)", 7, 8, 8)), StPublishStepOutcomeMissed},
		{text("deposit size is zero (no usage, or deposit rate/cap not configured)"), StPublishStepOutcomeSkipped},
		{text(fmt.Sprintf("the total %s does not exceed the finalized total %s", "5", "5")), StPublishStepOutcomeSkipped},
		{text(fmt.Sprintf("epoch %d is not a v2 epoch of pool %d", 9, 1)), StPublishStepOutcomeSkipped},
		{text(fmt.Sprintf("no pending root for epoch %d", 9)), StPublishStepOutcomeSkipped},
		{text(ErrStLedgerV2NoRoot.Error()), StPublishStepOutcomeSkipped},
		{text("epoch 9 already has 5 rao deposited, and more"), StPublishStepOutcomeSkipped},
	} {
		updated := stPublishStepTestTime(t, "2026-12-04 18:43:51")
		concluded := &model.StPublish{Kind: model.StPublishKindDeposit, Status: model.StPublishStatusSkipped, Error: c.reason, CreateTime: updated, UpdateTime: updated}
		states := stPublishStepConclusion(model.StPublishKindDeposit, concluded, time.Time{})
		outcome := ""
		if 0 < len(states) {
			outcome = states[0].outcome
		}
		if outcome != c.outcome {
			reason := "<nil>"
			if c.reason != nil {
				reason = strconv.Quote(*c.reason)
			}
			t.Errorf("skip %s reports %q, want %q", reason, outcome, c.outcome)
		}
	}
	// refused and missed conclude a miss, confirmed nothing
	updated := stPublishStepTestTime(t, "2026-12-04 18:43:51")
	for status, outcome := range map[string]string{model.StPublishStatusRefused: StPublishStepOutcomeMissed, model.StPublishStatusMissed: StPublishStepOutcomeMissed, model.StPublishStatusConfirmed: ""} {
		states := stPublishStepConclusion(model.StPublishKindDeposit, &model.StPublish{Status: status, CreateTime: updated, UpdateTime: updated}, time.Time{})
		got := ""
		if 0 < len(states) {
			got = states[0].outcome
		}
		if got != outcome {
			t.Errorf("a %s row reports %q, want %q", status, got, outcome)
		}
	}
	// a deposit skipped after its epoch ended is a miss whatever it says
	ended := stPublishStepTestTime(t, "2026-11-27 18:33:30")
	late := &model.StPublish{Status: model.StPublishStatusSkipped, Error: text("the epoch is over"), CreateTime: ended.Add(time.Minute), UpdateTime: ended.Add(time.Minute)}
	if states := stPublishStepConclusion(model.StPublishKindDeposit, late, ended); len(states) != 1 || states[0].outcome != StPublishStepOutcomeMissed {
		t.Errorf("a deposit skipped after its epoch ended reports %v", states)
	}
}

// A price published after an epoch's zero-price skip reopens its deposit chain
// (st_deposit_late_entry.go): the deposit is due again from the first attempt
// after the skip, its failures are reported, and its confirmation concludes it.
func TestStPublishStepDepositReopenedByALatePrice(t *testing.T) {
	start := stPublishStepTestTime(t, "2026-12-04 18:35:30")
	skip := (&StDepositSizing{Epoch: 9, SourceEpoch: 8, ZeroPrice: true}).String()
	epoch := func(publishes ...*model.StPublish) []*stPublishStepEpoch {
		return []*stPublishStepEpoch{{epoch: 9, start: start, end: start.Add(7 * 24 * time.Hour), publishes: publishes}}
	}
	skipped := stPublishStepTestRow(t, model.StPublishKindDeposit, model.StPublishStatusSkipped, "2026-12-04 18:36:00", "2026-12-04 18:36:00", skip)
	pushFailed := stPublishStepTestRow(t, model.StPublishKindDepositPush, model.StPublishStatusFailed, "2026-12-06 10:00:00", "2026-12-06 10:00:30", "push transferStake: refused")
	pushFailedAgain := stPublishStepTestRow(t, model.StPublishKindDepositPush, model.StPublishStatusFailed, "2026-12-06 10:15:00", "2026-12-06 10:15:30", "push transferStake: refused")
	pushConfirmed := stPublishStepTestRow(t, model.StPublishKindDepositPush, model.StPublishStatusConfirmed, "2026-12-06 10:30:00", "2026-12-06 10:30:30", "")
	creditConfirmed := stPublishStepTestRow(t, model.StPublishKindDeposit, model.StPublishStatusConfirmed, "2026-12-06 10:30:30", "2026-12-06 10:31:00", "")
	at := stPublishStepTestTime(t, "2026-12-06 11:00:00")
	for _, c := range []struct {
		name      string
		publishes []*model.StPublish
		lines     []string
	}{
		{"skipped at zero price", []*model.StPublish{skipped}, []string{}},
		{"reopened and failing", []*model.StPublish{skipped, pushFailed, pushFailedAgain}, []string{
			"9 deposit due 12-06 10:00:00 deadline 12-11 18:35:30",
			"9 deposit_push failed 12-06 10:00:00",
		}},
		{"reopened and paid", []*model.StPublish{skipped, pushFailed, pushConfirmed, creditConfirmed}, []string{}},
	} {
		if got := stPublishStepTestLines(stPublishStepReportAt(at, 9, epoch(c.publishes...), 48*time.Hour)); !slices.Equal(got, c.lines) {
			t.Errorf("%s: reported %q, want %q", c.name, got, c.lines)
		}
	}
}

// The clock follows the epoch the chain is in when the contract's roll lags,
// covers the current epoch and the two before it, and refuses a state with no
// epoch length; a failed read of the settlement fails the report.
func TestStPublishStepClock(t *testing.T) {
	head := stPublishStepTestTime(t, "2026-12-11 18:56:00")
	state := &StEpochState{
		Epoch:           9,
		PendingEpoch:    10,
		EpochStartBlock: stPublishStepTestStartBlock(9),
		TEpochBlocks:    50_400,
		HeadBlock:       stPublishStepTestStartBlock(10) + 100,
		HeadBlockTime:   head,
	}
	epochs, current, err := stPublishStepClock(state, 12)
	if err != nil || current != 10 || len(epochs) != 3 {
		t.Fatalf("clock: current %d, %d epochs, %v", current, len(epochs), err)
	}
	for i, epoch := range epochs {
		wantStart := head.Add(-100*12*time.Second - time.Duration(i)*7*24*time.Hour)
		if epoch.epoch != 10-uint64(i) || !epoch.start.Equal(wantStart) || !epoch.end.Equal(wantStart.Add(7*24*time.Hour)) {
			t.Errorf("epoch %d: %d from %s to %s, want from %s", i, epoch.epoch, epoch.start, epoch.end, wantStart)
		}
	}
	early := &StEpochState{Epoch: 1, PendingEpoch: 1, EpochStartBlock: 50_400, TEpochBlocks: 50_400, HeadBlock: 50_500, HeadBlockTime: head}
	if epochs, current, err := stPublishStepClock(early, 12); err != nil || current != 1 || len(epochs) != 2 || epochs[1].epoch != 0 {
		t.Errorf("an early clock: current %d, %d epochs, %v", current, len(epochs), err)
	}
	if _, _, err := stPublishStepClock(&StEpochState{Epoch: 9, PendingEpoch: 9}, 12); err == nil {
		t.Error("a clock with no epoch length was read")
	}

	refused := errors.New("rpc refused")
	sources := func(v2EpochErr error, v2WindowErr error) *stPublishStepSources {
		return &stPublishStepSources{
			v2Epoch: func(epoch uint64) (bool, error) { return true, v2EpochErr },
			v2Window: func(epoch uint64) (uint64, uint64, error) {
				return stPublishStepTestStartBlock(epoch + 1), 1_200, v2WindowErr
			},
			publishes: func(epoch uint64) []*model.StPublish { return nil },
		}
	}
	for _, c := range []struct {
		name    string
		sources *stPublishStepSources
	}{
		{"v2 epoch", sources(refused, nil)},
		{"v2 window", sources(nil, refused)},
	} {
		if report, err := stPublishStepReadFrom(state, 12, head, c.sources); !errors.Is(err, refused) || report != nil {
			t.Errorf("a failed %s read reported %v, %v", c.name, report, err)
		}
	}
}

// The collector serves the latest report whole, each step once (a repeated
// series would fail the process's whole gather), and nothing before the first
// report; a report is due at most every stPublishStepReportInterval.
func TestStPublishStepCollector(t *testing.T) {
	collector := &stPublishStepCollector{}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(collector)
	gather := func() []string {
		t.Helper()
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		series := []string{}
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				labels := ""
				for _, label := range metric.GetLabel() {
					labels += fmt.Sprintf("%s=%s,", label.GetName(), label.GetValue())
				}
				series = append(series, fmt.Sprintf("%s{%s} %v", family.GetName(), labels, metric.GetGauge().GetValue()))
			}
		}
		sort.Strings(series)
		return series
	}
	if got := gather(); len(got) != 0 {
		t.Fatalf("before a report: %q", got)
	}
	at := time.Unix(1_797_000_000, 0).UTC()
	collector.set(&stPublishStepReport{
		sampleTime: at,
		steps: []*stPublishStepState{
			{epoch: 10, step: model.StPublishKindDeposit, outstandingSince: at.Add(-time.Hour), deadline: at.Add(time.Hour), outcome: StPublishStepOutcomeFailed, outcomeTime: at.Add(-time.Minute)},
			{epoch: 10, step: model.StPublishKindDeposit, outcome: StPublishStepOutcomeMissed, outcomeTime: at},
			{epoch: 9, step: model.StPublishKindV2Commit, outcome: StPublishStepOutcomeMissed, outcomeTime: at.Add(-2 * time.Hour)},
			{epoch: 9, step: model.StPublishKindV2Close, outstandingSince: at.Add(-3 * time.Hour)},
		},
		unrecordedEpoch: 10,
		unrecordedSince: at.Add(-time.Hour),
	})
	want := []string{
		"urnetwork_st_publish_epoch_unrecorded_since_timestamp_seconds{epoch=10,} 1.7969964e+09",
		"urnetwork_st_publish_step_deadline_timestamp_seconds{epoch=10,step=deposit,} 1.7970036e+09",
		"urnetwork_st_publish_step_outcome_timestamp_seconds{epoch=10,outcome=failed,step=deposit,} 1.79699994e+09",
		"urnetwork_st_publish_step_outcome_timestamp_seconds{epoch=9,outcome=missed,step=v2commit,} 1.7969928e+09",
		"urnetwork_st_publish_step_outstanding_since_timestamp_seconds{epoch=10,step=deposit,} 1.7969964e+09",
		"urnetwork_st_publish_step_outstanding_since_timestamp_seconds{epoch=9,step=v2close,} 1.7969892e+09",
		"urnetwork_st_publish_step_sample_timestamp_seconds{} 1.797e+09",
	}
	if got := gather(); !slices.Equal(got, want) {
		t.Errorf("served\n  %q\nwant\n  %q", got, want)
	}
	// the next report replaces the last whole
	collector.set(&stPublishStepReport{sampleTime: at.Add(time.Minute)})
	if got := gather(); !slices.Equal(got, []string{"urnetwork_st_publish_step_sample_timestamp_seconds{} 1.79700006e+09"}) {
		t.Errorf("after an empty report: %q", got)
	}

	if !collector.begin(at) || collector.begin(at.Add(stPublishStepReportInterval-time.Second)) || !collector.begin(at.Add(stPublishStepReportInterval)) {
		t.Error("reports are not spaced by stPublishStepReportInterval")
	}
}

// The report reads the settlement it describes, on the v2 driver's fake chain
// (v2 from epoch 5): whether v2 settles each epoch from the pool's
// registration, v2's windows from vault2, and this deployment's st_publish
// rows only. A sync turn's call serves it.
func TestStPublishStepMetricsReadTheSettlement(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2Fixture(t)
		key := f.cfg.DeploymentKey()
		resolve := func(deploymentKey model.StDeploymentKey, epoch uint64, kind string, status string) {
			model.UpdateStPublish(f.ctx, model.AddStPublish(f.ctx, deploymentKey, epoch, kind), status, nil, nil)
		}
		// epoch 5 settled; epoch 6 closed with its commit due, which another
		// deployment's row does not conclude
		resolve(key, 5, model.StPublishKindDeposit, model.StPublishStatusConfirmed)
		resolve(key, 5, model.StPublishKindV2Close, model.StPublishStatusConfirmed)
		resolve(key, 5, model.StPublishKindV2Commit, model.StPublishStatusConfirmed)
		resolve(key, 5, model.StPublishKindV2Finalize, model.StPublishStatusConfirmed)
		resolve(key, 6, model.StPublishKindV2Close, model.StPublishStatusConfirmed)
		resolve(model.StDeploymentKey("945:another"), 6, model.StPublishKindV2Commit, model.StPublishStatusConfirmed)

		// 150 blocks into epoch 7
		headTime := server.NowUtc().Truncate(time.Second)
		state := &StEpochState{
			Epoch:           7,
			PendingEpoch:    7,
			EpochStartBlock: f.chain.end(6),
			TEpochBlocks:    f.chain.epochBlocks,
			HeadBlock:       f.chain.end(6) + 150,
			HeadBlockTime:   headTime,
		}
		format := func(value time.Time) string {
			return value.UTC().Format("01-02 15:04:05")
		}
		start := headTime.Add(-150 * 12 * time.Second)
		want := []string{
			"6 deposit missed " + format(start),
			"6 v2commit due " + format(start) + " deadline " + format(start.Add(4*time.Hour)),
			"7 deposit due " + format(start) + " deadline " + format(start.Add(7*24*time.Hour)),
			"7 unrecorded " + format(start),
		}
		sort.Strings(want)
		report, err := stPublishStepRead(f.ctx, f.cfg, state, server.NowUtc())
		if err != nil {
			t.Fatal(err)
		}
		if got := stPublishStepTestLines(report); !slices.Equal(got, want) {
			t.Fatalf("reported\n  %q\nwant\n  %q", got, want)
		}

		Testing_ResetStPublishStepReports()
		StPublishStepMetrics(f.ctx, state)
		stPublishStepReports.stateLock.Lock()
		served := stPublishStepReports.report
		stPublishStepReports.stateLock.Unlock()
		if served == nil {
			t.Fatal("the sync turn's call served no report")
		}
		if got := stPublishStepTestLines(served); !slices.Equal(got, want) {
			t.Fatalf("served\n  %q\nwant\n  %q", got, want)
		}
	})
}
