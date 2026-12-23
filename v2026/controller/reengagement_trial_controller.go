// SPDX-License-Identifier: MPL-2.0

package controller

// Stream T, the trial stream (server/reengagement/trial.go): the daily scan's
// part that opens a trial episode, and the facts its one step, T1, reads. The
// episode itself runs through the shared re-engagement step
// (ReengagementStep): T1 is campaign mail, behind reengagement.yml `enabled`
// and `streams.trial`, under the mail policy, split by the experiment on the
// surface reengagement.trial.

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/reengagement"
)

// How far before its episode's start a trial may have started and still be
// the episode's: the scan reaches back two days and the catch-up days, so a
// week holds every trial a scan opens an episode for.
const reengagementTrialLookback = 7 * day

// reengagementScanTrials opens stream T's episodes when the stream is on and
// a test runs on its surface (reengagementTrialTestRunning): the networks
// whose first free Pro trial started on the UTC day before yesterday, and on
// the catch-up days before it (reengagement.TrialScanWindow). Each opens
// through the scan's `open`, so the mail policy, the dry run and the
// experiment assignment apply as for every stream, and T1 goes at the
// reader's send hour on the scan day.
func reengagementScanTrials(
	ctx context.Context,
	cfg *model.ReengagementConfig,
	now time.Time,
	today time.Time,
	catchUp time.Duration,
	limit int,
	open func(stream string, candidate *model.ReengagementCandidate, firstStep string, lastConnect *time.Time),
) {
	if !cfg.StreamEnabled(reengagement.StreamTrial) {
		return
	}
	if !reengagementTrialTestRunning(cfg, now) {
		// a scan outside every running test would mail the whole stream with
		// no holdout, and an episode keeps the arm it opened with
		reengagementEpisodesTotal.WithLabelValues(reengagement.StreamTrial, "no_test").Inc()
		return
	}
	from, to := reengagement.TrialScanWindow(today, catchUp)
	for _, trial := range model.ListTrialStartsForReengagement(ctx, from, to, limit) {
		candidate := &model.ReengagementCandidate{NetworkId: trial.NetworkId, At: trial.StartTime, Market: trial.Market}
		open(reengagement.StreamTrial, candidate, reengagement.StepT1, nil)
	}
}

// reengagementTrialTestRunning is whether an experiment assigns on stream T's
// surface at `now`. Stream T opens episodes only then: to mail every trial
// after a decision, a running entry with the whole allocation on one arm
// keeps the stream on.
func reengagementTrialTestRunning(cfg *model.ReengagementConfig, now time.Time) bool {
	for _, e := range cfg.Experiments {
		if e.Surface == model.ExperimentSurfaceReengagementTrial && e.Active(now) {
			return true
		}
	}
	return false
}

// loadReengagementTrialFacts is stream T's part of the step's facts, as of
// now: the trial that opened the episode (its start, the end of its free
// period, and whether a paid window started since), whether another campaign
// email went within the schedule's MinGapDays, and whether T1's template is
// uploaded.
func loadReengagementTrialFacts(ctx context.Context, row *model.NetworkReengagement, now time.Time) reengagement.TrialFacts {
	cfg := model.Reengagement()
	s := cfg.ScheduleValue()
	t := reengagement.TrialFacts{
		Now:           now,
		TemplateReady: cfg.Brevo.HasTemplateVariant(reengagement.TemplateT1Pro, reengagement.VariantDefault),
	}
	if w := model.GetReengagementTrialWindow(ctx, row.NetworkId, row.StartedAt.Add(-reengagementTrialLookback)); w != nil {
		t.Found = true
		t.StartedAt = w.StartTime
		t.EndAt = w.EndTime
		t.Market = w.Market
		t.Paid = w.Paid
	}
	if last := model.LastCampaignSendAt(ctx, row.NetworkId); last != nil {
		t.RecentMail = now.Before(last.Add(time.Duration(s.MinGapDays) * day))
	}
	return t
}

// reengagementTrialParams fills T1's params of a send plan: the trial's free
// period end and the Pro plan's hosted proxy cap.
func reengagementTrialParams(in *reengagement.ParamsInput, facts reengagement.Facts) {
	if facts.Trial.Found {
		end := facts.Trial.EndAt
		in.TrialEndAt = &end
	}
	in.ProProxies = model.ProHostedProxyLimit()
}
