// SPDX-License-Identifier: MPL-2.0

package controller

// The re-engagement email program (mmm/reengagement/PLAN.md): a daily scan
// opens episodes for the four streams (lapsed, never activated, fix
// follow-up, win-back), one scheduled task per network and step re-evaluates
// the facts and sends through Brevo's transactional API, and the webhook,
// landing clicks and one-tap answers feed back into the row. The decisions are
// pure (server/reengagement); this file loads facts, talks to Brevo and the
// scheduler, and records what happened.
//
// SAFETY: every outbound side effect is behind reengagement.yml `enabled`
// (default false, and the file is optional). While disabled the scan opens no
// episode and only counts what it would have opened, so turning it on never
// mails a backlog: the first scan after enabling opens the networks reaching
// day 30 that day. Holdout networks get virtual sends on the same clock.

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

var reengagementEpisodesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "episodes_total",
	Help:      "Scan outcomes per stream: opened, dry_run (program disabled), policy (the mail policy refused), skipped (not eligible now).",
}, []string{"stream", "result"})

var reengagementEmailsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "emails_total",
	Help:      "Step outcomes: sent, virtual (holdout), skipped, deferred (one email a week), dry_run (disabled), failed (Brevo error).",
}, []string{"step", "template", "variant", "result"})

var reengagementExitsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "exits_total",
	Help:      "Episodes ending, by stream and reason.",
}, []string{"stream", "reason"})

var reengagementWebhookEventsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "webhook_events_total",
	Help:      "Brevo transactional webhook events attributed to a re-engagement send, by event and template.",
}, []string{"event", "template"})

var reengagementWebhookUnattributedEventsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "webhook_unattributed_events_total",
	Help:      "Brevo transactional webhook events of re-engagement sends that name no recorded send, so no network records them, by event, template (from the send's tags) and reason: anonymous (Brevo's anonymous tracking posts clicks and spam reports with an an# message id and no email; opens are never recorded) or unknown_send (no send recorded the message id, as for a test send).",
}, []string{"event", "template", "reason"})

var reengagementContextSourcesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "context_sources_total",
	Help:      "Scan candidates by stream and where each part of their mail context came from: part is country, locale, platform or time_zone; source is onboarding, app_store, play, stripe, client_event, device, client (what the network's apps and browsers last reported), country (the country's zone or language), activity (the time of day of the last connection or sign-up) or unknown.",
}, []string{"stream", "part", "source"})

func init() {
	prometheus.MustRegister(
		reengagementEpisodesTotal,
		reengagementEmailsTotal,
		reengagementExitsTotal,
		reengagementWebhookEventsTotal,
		reengagementWebhookUnattributedEventsTotal,
		reengagementContextSourcesTotal,
	)
}

// ReengagementEnabled is reengagement.yml `enabled`: the master switch.
func ReengagementEnabled() bool {
	return model.Reengagement().Enabled
}

func dayStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

const day = 24 * time.Hour

// ----- the daily scan -----

// The scan runs once a day, after the 02:00 onboarding rollup.
const reengagementScanHour, reengagementScanMinute = 2, 30

// The scan reads every stream's candidates one network at a time, stream after
// stream, so its time follows their number and one that is cut off leaves the
// last streams without their day's episodes. A scan that takes longer than
// this is retried and continues with the networks it has not opened yet.
const reengagementScanMaxTime = 30 * time.Minute

// NextReengagementScanAt is the next 02:30 UTC after `now`.
func NextReengagementScanAt(now time.Time) time.Time {
	at := time.Date(now.Year(), now.Month(), now.Day(), reengagementScanHour, reengagementScanMinute, 0, 0, time.UTC)
	if !at.After(now) {
		at = at.Add(day)
	}
	return at
}

type ReengagementScanArgs struct {
	// count only, open nothing (the CLI's --dry-run; also forced while disabled)
	DryRun bool `json:"dry_run,omitempty"`
}

type ReengagementScanResult struct {
	Candidates map[string]int `json:"candidates"`
	Opened     map[string]int `json:"opened"`
	Refused    map[string]int `json:"refused"`
	Lifted     int            `json:"lifted"`
	DryRun     bool           `json:"dry_run"`
}

func ScheduleReengagementScan(clientSession *session.ClientSession, tx server.PgTx, at time.Time) {
	task.ScheduleTaskInTx(
		tx,
		ReengagementScan,
		&ReengagementScanArgs{},
		clientSession,
		task.RunOnce("reengagement_scan"),
		task.RunAt(at),
		task.MaxTime(reengagementScanMaxTime),
	)
}

// The scan's last group, after the streams.
const reengagementScanLiftGroup = "lift_suppressions"

// reengagementScanProgress is how far a scan came through its groups, so that a
// scan that stops early, at its time limit or on an error, names the groups
// that got nothing.
type reengagementScanProgress struct {
	// the group the scan is in, "" before the first
	group string
	// the groups after it, in the scan's order
	rest []string
}

// The groups a scan visits: the enabled streams in their order and, unless it is
// a dry run, the suppressions to lift.
func newReengagementScanProgress(cfg *model.ReengagementConfig, dryRun bool) *reengagementScanProgress {
	progress := &reengagementScanProgress{}
	for _, stream := range []string{
		reengagement.StreamLapsed,
		reengagement.StreamNeverActivated,
		reengagement.StreamFix,
		reengagement.StreamWinback,
		reengagement.StreamTrial,
		reengagement.StreamOutbound,
	} {
		if cfg.StreamEnabled(stream) {
			progress.rest = append(progress.rest, stream)
		}
	}
	if !dryRun {
		progress.rest = append(progress.rest, reengagementScanLiftGroup)
	}
	return progress
}

// The scan enters group, one of the rest.
func (self *reengagementScanProgress) enter(group string) {
	self.group = group
	if i := slices.Index(self.rest, group); 0 <= i {
		self.rest = self.rest[i+1:]
	}
}

// ReengagementScan opens the day's episodes for every enabled stream and lifts
// the suppressions a connection renewed.
func ReengagementScan(args *ReengagementScanArgs, clientSession *session.ClientSession) (*ReengagementScanResult, error) {
	return reengagementScanAt(args, clientSession, server.NowUtc())
}

// reengagementScanAt is the scan at now (the tests' clock).
func reengagementScanAt(args *ReengagementScanArgs, clientSession *session.ClientSession, now time.Time) (*ReengagementScanResult, error) {
	ctx := clientSession.Ctx
	cfg := model.Reengagement()
	result := &ReengagementScanResult{
		Candidates: map[string]int{},
		Opened:     map[string]int{},
		Refused:    map[string]int{},
		DryRun:     args.DryRun || !cfg.Enabled,
	}
	s := cfg.ScheduleValue()
	limit := cfg.BatchLimit()
	catchUp := time.Duration(cfg.CatchUpDays()-1) * day
	today := dayStart(now)

	progress := newReengagementScanProgress(cfg, result.DryRun)
	finished := false
	defer func() {
		if !finished {
			glog.Errorf("[reengagement]scan stopped in %q after %s, groups not reached: %v; candidates %v, opened %v\n",
				progress.group, server.NowUtc().Sub(now).Round(time.Second), progress.rest, result.Candidates, result.Opened)
		}
	}()

	open := func(stream string, candidate *model.ReengagementCandidate, firstStep string, lastConnect *time.Time) {
		result.Candidates[stream]++
		mailContext, reader := reengagementContextReader(ctx, candidate.NetworkId)
		countReengagementContextSources(stream, mailContext)
		if refusal := reengagementPolicyExit(ctx, candidate.NetworkId, stream, mailContext.Outcomes); refusal != "" {
			result.Refused[stream]++
			reengagementEpisodesTotal.WithLabelValues(stream, "policy").Inc()
			return
		}
		if result.DryRun {
			reengagementEpisodesTotal.WithLabelValues(stream, "dry_run").Inc()
			return
		}
		if openReengagementEpisode(clientSession, candidate.NetworkId, stream, firstStep, lastConnect, mailContext, reader.SendZone, now) {
			result.Opened[stream]++
			reengagementEpisodesTotal.WithLabelValues(stream, "opened").Inc()
		} else {
			reengagementEpisodesTotal.WithLabelValues(stream, "skipped").Inc()
		}
	}

	if cfg.StreamEnabled(reengagement.StreamLapsed) {
		progress.enter(reengagement.StreamLapsed)
		// the last connection day exactly DormantDays ago (and the days a
		// missed scan left behind); networks idle longer are never opened
		lastDay := today.Add(-time.Duration(s.DormantDays) * day)
		for _, c := range model.ListLapsedReengagementCandidates(ctx, lastDay.Add(-catchUp), lastDay.Add(day), limit) {
			last := c.At
			open(reengagement.StreamLapsed, c, reengagement.StepR1, &last)
		}
	}
	if cfg.StreamEnabled(reengagement.StreamNeverActivated) {
		progress.enter(reengagement.StreamNeverActivated)
		signupDay := today.Add(-time.Duration(s.NeverActiveDay) * day)
		// the stream's gates (owner, 2026-11-30; reengagement_never_activated.go)
		gates := neverActivatedScanGates(ctx, cfg, now, result.DryRun)
		for _, c := range model.ListNeverActivatedReengagementCandidates(ctx, signupDay.Add(-catchUp), signupDay.Add(day), limit) {
			// The gates first: they answer most candidates, every one while the
			// stream is stopped, and whether a network ever connected is the
			// scan's slowest read.
			if !gates.admit(ctx, c.NetworkId) {
				continue
			}
			if _, connected := model.NetworkConnectDays(ctx, c.NetworkId, time.Time{}); connected {
				continue
			}
			open(reengagement.StreamNeverActivated, c, reengagement.StepN1, nil)
		}
		gates.log()
	}
	if cfg.StreamEnabled(reengagement.StreamFix) {
		progress.enter(reengagement.StreamFix)
		answeredAfter := now.Add(-time.Duration(s.FixWindowDays) * day)
		for _, row := range model.ListPendingReengagementFixes(ctx, answeredAfter, limit) {
			platform := row.FixPlatform
			if platform == "" {
				platform = row.Platform
			}
			if len(reengagement.FixHighlights(cfg.ParsedHighlights(), platform, reengagementMailHighlightCountry, row.FixReason, *row.FixReasonAt, now)) == 0 {
				continue
			}
			open(reengagement.StreamFix, &model.ReengagementCandidate{NetworkId: row.NetworkId, At: *row.FixReasonAt}, reengagement.StepF1, row.LastConnectAt)
		}
	}
	if cfg.StreamEnabled(reengagement.StreamWinback) {
		progress.enter(reengagement.StreamWinback)
		// W1 goes after Pro actually stopped and no store can still be
		// retrying the renewal (Schedule.WinbackAfterDays)
		for _, grace := range []bool{true, false} {
			endDay := today.Add(-time.Duration(s.WinbackAfterDays(grace)) * day)
			for _, c := range model.ListWinbackReengagementCandidates(ctx, endDay.Add(-catchUp), endDay.Add(day), grace, limit) {
				// W is for networks that paid (PLAN.md "AUDIENCES AND
				// STREAMS"): the candidate query counts any supporter window
				// with revenue, which takes in App Store trial markers and Play
				// trial windows; the offer's strict check decides
				if !model.NetworkHasPaidSupporterPeriod(ctx, c.NetworkId) {
					result.Candidates[reengagement.StreamWinback]++
					reengagementEpisodesTotal.WithLabelValues(reengagement.StreamWinback, "skipped").Inc()
					continue
				}
				open(reengagement.StreamWinback, c, reengagement.StepW1, nil)
			}
		}
	}
	if cfg.StreamEnabled(reengagement.StreamTrial) {
		progress.enter(reengagement.StreamTrial)
		reengagementScanTrials(ctx, cfg, now, today, catchUp, limit, open)
	}
	// the outbound campaigns (QD-1482; reengagement_outbound_controller.go),
	// after every other stream: a network another stream opened today has an
	// open episode and is left out. The call also runs with the stream off: it
	// then clears the campaigns' stop gauges.
	if cfg.StreamEnabled(reengagement.StreamOutbound) {
		progress.enter(reengagement.StreamOutbound)
	}
	reengagementScanOutbound(clientSession, cfg, now, today, result.DryRun, result)

	if !result.DryRun {
		progress.enter(reengagementScanLiftGroup)
		// a connection renews the relationship a "switched" answer ended
		liftable := reengagement.LiftableSuppressions()
		for _, networkId := range model.ListLiftableSuppressedNetworksConnectedOn(ctx, today.Add(-day), today.Add(day), liftable, limit) {
			if LiftNetworkMarketingSuppression(ctx, networkId, liftable) {
				result.Lifted++
			}
		}
	}
	finished = true
	glog.Infof("[reengagement]scan: candidates %v, opened %v, refused %v, lifted %d, dry run %t\n",
		result.Candidates, result.Opened, result.Refused, result.Lifted, result.DryRun)
	return result, nil
}

func ReengagementScanPost(args *ReengagementScanArgs, result *ReengagementScanResult, clientSession *session.ClientSession, tx server.PgTx) error {
	if args.DryRun {
		// a CLI dry run is a one-off, not the daily chain
		return nil
	}
	ScheduleReengagementScan(clientSession, tx, NextReengagementScanAt(server.NowUtc()))
	return nil
}

func reengagementPurpose(stream string) string {
	if stream == reengagement.StreamWinback {
		return onboarding.PurposeWinback
	}
	return onboarding.PurposeReengagement
}

// reengagementPolicyExit is the mail policy's verdict for the network now,
// under the outcomes its context kept (nil when its country was unknown).
func reengagementPolicyExit(ctx context.Context, networkId server.Id, stream string, outcomes *onboarding.MailOutcomes) string {
	mail := model.GetNetworkMailState(ctx, networkId)
	return model.Onboarding().MailPolicy().Exit(reengagementPurpose(stream), onboarding.MailFacts{
		Outcomes:      outcomes,
		ConsentSource: mail.Source,
	})
}

// The country a mail's "what changed" items are matched with: none, since no
// reader's country is kept (owner, 2026-12-10: "Rule outcomes only"). An item
// that names countries is never mailed; the one configured (connection_region,
// for CN) names a no-marketing country, whose networks get no campaign mail.
// The apps match the same items with the device's own country.
const reengagementMailHighlightCountry = ""

// openReengagementEpisode starts the episode in the network's resolved mail
// context and schedules its first step in the context's send zone, both or
// neither: a scan that stops here leaves a network the next one opens.
func openReengagementEpisode(clientSession *session.ClientSession, networkId server.Id, stream string, firstStep string, lastConnect *time.Time, mailContext ReengagementContext, sendZone onboarding.SendZone, now time.Time) bool {
	ctx := clientSession.Ctx
	cfg := model.Reengagement()
	s := cfg.ScheduleValue()
	row := &model.NetworkReengagement{
		NetworkId:     networkId,
		Stream:        stream,
		StartedAt:     now,
		LastConnectAt: lastConnect,
		Platform:      mailContext.Platform,
		Locale:        mailContext.Locale,
		Outcomes:      mailContext.Outcomes,
		PriceTier:     mailContext.PriceTier,
		NextStep:      firstStep,
	}
	// the program-wide holdout comes first (onboarding.yml's registry): a
	// network it holds out runs the episode as virtual sends under it, and the
	// stream's own test assigns only the networks it does not hold out
	if a := reengagementEpisodeAssignment(model.Onboarding(), cfg, networkId, stream, now); a != nil {
		row.ExperimentId = a.ExperimentId
		row.Variant = a.Variant
	}
	at := reengagement.SendAtZone(now, 0, sendZone, s, now)
	row.NextSendAt = &at
	cooldownBefore := now.Add(-time.Duration(s.CooldownDays) * day)
	started := false
	// before the first step can run: the results read the episode's start as
	// the last one at or before that step
	startedAt := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		var episode int
		episode, started = model.StartNetworkReengagementInTx(tx, ctx, row, cooldownBefore, now)
		if started {
			scheduleReengagementStepInTx(tx, clientSession, networkId, episode, firstStep, 0, at)
		}
	})
	if !started {
		return false
	}
	props := map[string]any{"stream": stream}
	if row.ExperimentId != "" {
		props["experiment"] = row.ExperimentId
		props["arm"] = row.Variant
	}
	if mailContext.Outcomes != nil {
		// the mail policy's outcomes and their source, kept with the episode
		// (PLAN.md "Compliance" 7) in place of the country (owner, 2026-12-10)
		props["no_marketing"] = mailContext.Outcomes.NoMarketing
		props["no_offer"] = mailContext.Outcomes.NoOffer
		props["evidence_needed"] = mailContext.Outcomes.EvidenceNeeded
		props["country_source"] = mailContext.OutcomesSource
	}
	writeServerEventWithContextAt(ctx, networkId, model.EventReengageEpisodeStarted, props, mailContext.Platform, startedAt)
	return true
}

// reengagementEpisodeAssignment is the experiment and variant an episode of
// `stream` opens with: the program-wide holdout's when it holds the network
// out (model.OnboardingConfig.ProgramHoldout), else the stream's own test's,
// else nil (no test covers the stream).
func reengagementEpisodeAssignment(onboardingConfig *model.OnboardingConfig, cfg *model.ReengagementConfig, networkId server.Id, stream string, now time.Time) *model.ExperimentAssignment {
	if a := onboardingConfig.ProgramHoldout(networkId, now); a != nil {
		return a
	}
	return cfg.AssignmentForSurface(networkId, model.ExperimentSurfaceForStream(stream), now)
}

// ----- the step task -----

type ReengagementStepArgs struct {
	NetworkId server.Id `json:"network_id"`
	Episode   int       `json:"episode"`
	Step      string    `json:"step"`
	// how many times in a row the one-email-a-week rule has deferred the
	// step; another deferral backs off by it (reengagement.GapDeferral)
	Deferrals int `json:"deferrals,omitempty"`
}

type ReengagementStepResult struct {
	Action     string     `json:"action"`
	Template   string     `json:"template,omitempty"`
	Variant    string     `json:"variant,omitempty"`
	ExitReason string     `json:"exit_reason,omitempty"`
	NextStep   string     `json:"next_step,omitempty"`
	NextSendAt *time.Time `json:"next_send_at,omitempty"`
	// a deferral's count, which the step's next run carries
	Deferrals int `json:"deferrals,omitempty"`
}

func scheduleReengagementStepInTx(tx server.PgTx, clientSession *session.ClientSession, networkId server.Id, episode int, step string, deferrals int, at time.Time) {
	task.ScheduleTaskInTx(
		tx,
		ReengagementStep,
		&ReengagementStepArgs{NetworkId: networkId, Episode: episode, Step: step, Deferrals: deferrals},
		clientSession,
		task.RunOnce("reengagement_step", networkId, episode, step),
		task.RunAt(at),
	)
}

// ReengagementStep runs one step for one network: re-evaluates the facts,
// sends (or records a virtual send for the holdout, or logs while disabled),
// and hands the next step to the post function. A Brevo failure returns an
// error so the scheduler retries the step.
func ReengagementStep(args *ReengagementStepArgs, clientSession *session.ClientSession) (*ReengagementStepResult, error) {
	return reengagementStepAt(args, clientSession, server.NowUtc())
}

// reengagementStepAt is the step at now (the tests' clock).
func reengagementStepAt(args *ReengagementStepArgs, clientSession *session.ClientSession, now time.Time) (*ReengagementStepResult, error) {
	ctx := clientSession.Ctx
	cfg := model.Reengagement()
	s := cfg.ScheduleValue()
	row := model.GetNetworkReengagement(ctx, args.NetworkId)
	if row == nil {
		return &ReengagementStepResult{Action: reengagement.ActionSkip}, nil
	}
	if row.Exited() || row.Episode != args.Episode {
		return &ReengagementStepResult{Action: reengagement.ActionExit, ExitReason: row.ExitReason}, nil
	}
	if row.NextStep != args.Step {
		// a replay after the advance committed: follow the row, send nothing
		return &ReengagementStepResult{Action: reengagement.ActionSkip, NextStep: row.NextStep, NextSendAt: row.NextSendAt}, nil
	}

	facts := loadReengagementFacts(ctx, row, now)
	decision := reengagement.Decide(args.Step, facts, s)
	result := &ReengagementStepResult{Action: decision.Action, Template: decision.Template, Variant: decision.Variant, NextStep: decision.NextStep}

	if decision.UnconfirmedVariant != "" {
		// a switch on without a person's confirmation of its needs sends
		// nothing and says what it would have sent (the outbound stream, §5)
		reengagementEmailsTotal.WithLabelValues(args.Step, decision.Template, decision.UnconfirmedVariant, "unconfirmed").Inc()
		glog.Infof("[reengagement]%s/%s is switched on without a confirmation of its needs: it would have gone to network %s at step %s, and it was not sent\n",
			decision.Template, decision.UnconfirmedVariant, row.NetworkId, args.Step)
	}

	if decision.Action == reengagement.ActionExit {
		applyReengagementExit(ctx, row, decision.ExitReason, decision.Suppress, decision.JoinFix, decision.Quiet, now)
		result.ExitReason = decision.ExitReason
		return result, nil
	}

	// the zone and the languages as of now: a device may have reported them
	// since the episode opened
	reader := reengagementMailReader(ctx, row)
	if decision.Action == reengagement.ActionRetry {
		// a fact the step needs could not be read (the outbound stream's
		// team store or complaint counts, a release still on its way): it
		// sends nothing and runs again after its backoff
		at := reengagement.RetryAt(args.Deferrals, cfg.OutboundSettings().RetryMinWait, reader.SendZone, s, now)
		reengagementEmailsTotal.WithLabelValues(args.Step, decision.Template, decision.Variant, "retry").Inc()
		server.Tx(ctx, func(tx server.PgTx) {
			model.AdvanceNetworkReengagementInTx(tx, ctx, row.NetworkId, args.Step, nil, args.Step, &at, now)
		})
		return &ReengagementStepResult{Action: reengagement.ActionRetry, Template: decision.Template, NextStep: args.Step, NextSendAt: &at, Deferrals: args.Deferrals + 1}, nil
	}
	if decision.Action == reengagement.ActionSend || decision.Action == reengagement.ActionVirtual {
		// one campaign email a week across every program (onboarding's,
		// re-engagement's and its outbound stream's), for both arms: the step
		// runs again once the gap after the last one has ended
		if at, deferred := reengagement.GapDeferral(model.LastCampaignSendAt(ctx, row.NetworkId), args.Deferrals, reader.SendZone, s, now); deferred {
			reengagementEmailsTotal.WithLabelValues(args.Step, decision.Template, decision.Variant, "deferred").Inc()
			server.Tx(ctx, func(tx server.PgTx) {
				model.AdvanceNetworkReengagementInTx(tx, ctx, row.NetworkId, args.Step, nil, args.Step, &at, now)
			})
			return &ReengagementStepResult{Action: reengagement.ActionSkip, NextStep: args.Step, NextSendAt: &at, Deferrals: args.Deferrals + 1}, nil
		}
	}

	var sentAt *time.Time
	switch decision.Action {
	case reengagement.ActionSend:
		outcome, sent, err := sendReengagementEmail(ctx, row, reader, args.Step, decision, facts, now)
		if err != nil {
			reengagementEmailsTotal.WithLabelValues(args.Step, decision.Template, decision.Variant, "failed").Inc()
			model.RecordNetworkReengagementSendFailure(ctx, row.NetworkId, err.Error())
			return nil, err
		}
		// W1 goes out without its offer when none could be issued
		decision = sent
		result.Variant = decision.Variant
		reengagementEmailsTotal.WithLabelValues(args.Step, decision.Template, decision.Variant, outcome).Inc()
		if outcome == "sent" {
			sentAt = &now
		}
	case reengagement.ActionVirtual:
		writeReengagementEmailEvent(ctx, server.Id{}, row, model.EventReengageVirtualSend, decision.Template, decision.Variant, args.Step, now)
		reengagementEmailsTotal.WithLabelValues(args.Step, decision.Template, decision.Variant, "virtual").Inc()
	default:
		reengagementEmailsTotal.WithLabelValues(args.Step, decision.Template, decision.Variant, "skipped").Inc()
	}
	if row.Stream == reengagement.StreamFix && decision.Action != reengagement.ActionSkip {
		model.MarkNetworkReengagementFixSent(ctx, row.NetworkId, now)
	}

	if decision.NextStep != "" {
		at := reengagement.SendAtZone(row.StartedAt, decision.NextDay, reader.SendZone, s, now)
		result.NextSendAt = &at
	} else {
		reengagementExitsTotal.WithLabelValues(row.Stream, reengagement.ExitDone).Inc()
		WriteServerEventWithContext(ctx, row.NetworkId, model.EventReengageExit, map[string]any{"stream": row.Stream, "reason": reengagement.ExitDone}, row.Platform)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		model.AdvanceNetworkReengagementInTx(tx, ctx, row.NetworkId, args.Step, sentAt, decision.NextStep, result.NextSendAt, now)
	})
	return result, nil
}

// ReengagementStepPost schedules the next step in the task's completion
// transaction, or the deferred step again under its own run-once key.
func ReengagementStepPost(args *ReengagementStepArgs, result *ReengagementStepResult, clientSession *session.ClientSession, tx server.PgTx) error {
	if result != nil && result.NextStep != "" && result.NextSendAt != nil {
		scheduleReengagementStepInTx(tx, clientSession, args.NetworkId, args.Episode, result.NextStep, result.Deferrals, *result.NextSendAt)
	}
	return nil
}

// applyReengagementExit ends the episode and applies what the exit carries.
func applyReengagementExit(ctx context.Context, row *model.NetworkReengagement, reason string, suppress string, joinFix string, quiet bool, now time.Time) {
	s := model.Reengagement().ScheduleValue()
	if suppress != "" {
		SuppressNetworkMarketing(ctx, row.NetworkId, suppress, now)
	}
	if joinFix != "" {
		model.JoinNetworkReengagementFix(ctx, row.NetworkId, joinFix, row.Platform, now)
	}
	if quiet {
		model.SetNetworkReengagementQuiet(ctx, row.NetworkId, now.Add(time.Duration(s.QuietDays)*day))
	}
	if model.ExitNetworkReengagement(ctx, row.NetworkId, reason, now) {
		reengagementExitsTotal.WithLabelValues(row.Stream, reason).Inc()
		WriteServerEventWithContext(ctx, row.NetworkId, model.EventReengageExit, map[string]any{"stream": row.Stream, "reason": reason}, row.Platform)
	}
}

// reengagementArmFacts sets the facts the episode's experiment arm decides: a
// held-out episode runs as virtual sends, and one opened with no arm, while
// every arm of its test or of the program-wide holdout was paused, ends at its
// next step with no mail (onboarding.AssignmentStopped).
func reengagementArmFacts(f *reengagement.Facts, row *model.NetworkReengagement) {
	f.Holdout = row.Variant == model.ExperimentVariantHoldout
	f.Paused = onboarding.AssignmentStopped(row.ExperimentId, row.Variant)
}

// loadReengagementFacts reads everything a decision looks at, as of now.
func loadReengagementFacts(ctx context.Context, row *model.NetworkReengagement, now time.Time) reengagement.Facts {
	cfg := model.Reengagement()
	_, hasAddress := reengagementMailAddress(ctx, row.NetworkId, row.Stream)
	mail := model.GetNetworkMailState(ctx, row.NetworkId)
	onb := model.GetNetworkOnboarding(ctx, row.NetworkId)
	f := reengagement.Facts{
		Stream:         row.Stream,
		HasEmail:       hasAddress,
		NetworkExists:  model.NetworkExists(ctx, row.NetworkId),
		ProductUpdates: mail.ProductUpdates,
		Suppressed:     mail.SuppressedAt != nil,
		Pro:            model.IsProNetwork(ctx, row.NetworkId),
		PolicyExit:     reengagementPolicyExit(ctx, row.NetworkId, row.Stream, row.Outcomes),
		SentLastYear:   model.CountNetworkReengagementSendsSince(ctx, row.NetworkId, now.Add(-365*day)),
		Reason:         row.Reason,
	}
	reengagementArmFacts(&f, row)
	if onb != nil {
		f.Bounced = onb.Bounced
		f.Complained = onb.Complained
		f.OnboardingActive = !onb.Exited() && onb.NextStep != ""
	}
	switch row.Stream {
	case reengagement.StreamNeverActivated:
		_, f.Reactivated = model.NetworkConnectDays(ctx, row.NetworkId, time.Time{})
		f.OnboardingReason, _ = model.NetworkOnboardingAnswer(ctx, row.NetworkId)
		// the setup help's template, the stream's latched stop and the
		// update button (reengagement_never_activated.go)
		f.SetupHelpTemplate = cfg.Brevo.HasTemplateVariant(reengagement.TemplateN1Nudge, reengagement.VariantSetupHelp)
		f.StreamStopped = neverActivatedStopLatched(now)
		f.SetupUpdate = setupHelpAppUpdateDue(ctx, row.NetworkId, row.Platform)
	case reengagement.StreamLapsed:
		_, f.Reactivated = model.NetworkConnectDays(ctx, row.NetworkId, dayStart(row.StartedAt))
		if row.LastConnectAt != nil {
			f.Highlights = reengagement.NewsHighlights(cfg.ParsedHighlights(), row.Platform, reengagementMailHighlightCountry, *row.LastConnectAt, now)
		}
		// R3, the one-tap reconnect, goes once the release uploaded it
		f.ReconnectTemplate = cfg.Brevo.HasTemplateVariant(reengagement.TemplateR3Reconnect, reengagement.VariantLapsed)
	case reengagement.StreamFix:
		if row.FixReasonAt != nil {
			_, f.Reactivated = model.NetworkConnectDays(ctx, row.NetworkId, dayStart(*row.FixReasonAt).Add(day))
			platform := row.FixPlatform
			if platform == "" {
				platform = row.Platform
			}
			f.Highlights = reengagement.FixHighlights(cfg.ParsedHighlights(), platform, reengagementMailHighlightCountry, row.FixReason, *row.FixReasonAt, now)
		}
	case reengagement.StreamWinback:
		// the comeback offer (Google Play and Stripe, the offer arm); the App
		// Store's is decided at the send, where Apple is asked
		f.OfferAllowed = winbackComebackOfferAllowed(winbackOfferFacts(ctx, row, now))
	case reengagement.StreamTrial:
		f.Trial = loadReengagementTrialFacts(ctx, row, now)
	case reengagement.StreamOutbound:
		// the outbound stream's own facts (reengagement_outbound_controller.go)
		f.Outbound = loadOutboundFacts(ctx, row, now)
	}
	f.Clicked = model.NetworkHasEventSince(ctx, row.NetworkId, model.EventReengageLandingClicked, row.StartedAt)
	return f
}

// ----- sending -----

// ReengagementSendPlan is a fully resolved send.
type ReengagementSendPlan struct {
	Step       string            `json:"step"`
	Template   string            `json:"template"`
	Variant    string            `json:"variant"`
	Locale     string            `json:"locale"`
	TemplateId int               `json:"template_id"`
	Params     map[string]string `json:"params"`
	Tags       []string          `json:"tags"`
	// the reply-to the send carries; "" for the program's
	ReplyTo string `json:"reply_to,omitempty"`
}

// reengagementProEndedAt is when Pro stopped for a win-back network: the end
// of its last supporter window, which already carries our 30-day grace on the
// markets that give one and the store's day of slack on the others. A gift
// year redeemed after the network's last paid window held Pro until its own
// end, so that is when Pro stopped.
func reengagementProEndedAt(ctx context.Context, networkId server.Id) *time.Time {
	end, _, ok := model.NetworkLastPaidWindow(ctx, networkId)
	if giftEnd, giftOk := model.NetworkLastGiftWindowEnd(ctx, networkId); giftOk && (!ok || end.Before(giftEnd)) {
		end, ok = giftEnd, true
	}
	if !ok {
		return nil
	}
	return &end
}

// buildReengagementSendPlan resolves a send, in the reader's language
// (the first of their languages a template serves, else their country's,
// else English) with dates in their zone. offer is the win-back offer W1
// issued for this send; without one, an offer variant (a dry run, a preview)
// shows the expiry an offer issued now would have.
func buildReengagementSendPlan(ctx context.Context, row *model.NetworkReengagement, reader mailReader, step string, decision reengagement.Decision, facts reengagement.Facts, offer *model.WinbackOffer, now time.Time) (*ReengagementSendPlan, error) {
	cfg := model.Reengagement()
	outbound := row.Stream == reengagement.StreamOutbound
	brevo := &cfg.Brevo
	if outbound {
		// the outbound stream's templates, kept apart from the program's
		brevo = &cfg.Outbound.Brevo
	}
	templateId, locale, _, ok := brevo.TemplateIdForReader(decision.Template, decision.Variant, reader.Languages, model.Onboarding().EffectiveMailLanguageSettings())
	if !ok || templateId <= 0 {
		return nil, fmt.Errorf("no Brevo template for %s/%s/%s", decision.Template, decision.Variant, row.Locale)
	}
	// the landing page routes by the token's slug: R3's button opens the new
	// version when the reader's app is older than the news it names
	slug := reengagement.CtaSlug(decision.Template, decision.Variant)
	reconnectUpdate := false
	if decision.Template == reengagement.TemplateR3Reconnect {
		reconnectUpdate = reengagementReconnectUpdate(ctx, row, facts.Highlights)
		slug = reengagement.ReconnectSlug(reconnectUpdate)
	}
	expiresAt := now.Add(30 * day)
	companyLine := cfg.EffectiveCompanyLine()
	replyTo := ""
	if outbound {
		// the answer links open the answer page (the feedback route); a
		// button's url names its page and the token keeps connect, which the
		// click endpoint knows (reengagement.OutboundCtaSlug)
		slug = onboarding.SlugConnect
		if decision.Template == reengagement.TemplateTeamLaunch {
			slug = onboarding.SlugFeedback
		}
		expiresAt = now.Add(cfg.OutboundSettings().TokenTtl)
		companyLine = cfg.EffectiveOutboundCompanyLine()
		replyTo = cfg.EffectiveOutboundReplyTo()
		if decision.Variant == reengagement.VariantLabs {
			// TemplateIdForReader may normally fall back to the default variant.
			if brevo.Templates[decision.Template][decision.Variant][locale] != templateId {
				return nil, fmt.Errorf("missing labs template")
			}
			replyTo = cfg.OutboundHumanMailbox()
			if replyTo == "" {
				return nil, fmt.Errorf("human-only reply mailbox unavailable")
			}
		}
	}
	claims := &onboarding.TokenClaims{
		NetworkId: row.NetworkId,
		Step:      slug,
		FlowStep:  step,
		ExpiresAt: expiresAt.Unix(),
	}
	if decision.Template == reengagement.TemplateTeamLaunch {
		claims.AnswerVersion = onboarding.TeamAnswerVersion
		claims.TeamEpisode = row.Episode
		claims.AnswerLocale = locale
	}
	token, err := onboarding.NewToken(claims)
	if err != nil {
		return nil, fmt.Errorf("mint landing token: %w", err)
	}
	in := reengagement.ParamsInput{
		Template:      decision.Template,
		Variant:       decision.Variant,
		Locale:        locale,
		Location:      reader.SendZone.DisplayLocation(),
		Now:           now,
		SiteUrl:       cfg.EffectiveSiteUrl(),
		Token:         token,
		CompanyLine:   companyLine,
		DailyDataGb:   float64(model.Pro().Free.Data) / float64(model.Gib),
		LastConnectAt: row.LastConnectAt,
		ReasonAt:      row.FixReasonAt,
		// R3 reconnect's button (reengagement.ReconnectUpdate)
		ReconnectUpdate: reconnectUpdate,
		Highlights:      facts.Highlights,
		PqReady:         cfg.PqReady,
	}
	if decision.Template == reengagement.TemplateN1Nudge && decision.Variant == reengagement.VariantSetupHelp {
		// the setup help's device name in the template's language, and its
		// update button (reengagement_never_activated.go)
		in.SetupPlatform = onboarding.DeviceName(row.Platform, locale)
		in.SetupUpdate = facts.SetupUpdate
	}
	if decision.Template == reengagement.TemplateW1Winback {
		in.ProEndedAt = reengagementProEndedAt(ctx, row.NetworkId)
		switch {
		case offer != nil && offer.Store == reengagement.WinbackStoreApple:
			// Apple's offer: the App Store line, never a price or a date of ours
			in.AppleOfferHint = true
		case offer != nil:
			expiresAt := offer.ExpiresAt
			in.OfferExpiresAt = &expiresAt
		case decision.Variant == reengagement.VariantOffer:
			expiresAt := now.Add(cfg.WinbackOfferValidity())
			in.OfferExpiresAt = &expiresAt
		}
	}
	if decision.Template == reengagement.TemplateT1Pro {
		reengagementTrialParams(&in, facts)
	}
	tags := onboarding.CampaignTags("reengagement", decision.Template, decision.Variant, row.ExperimentId, row.Variant)
	if outbound {
		// the wave's tag, under which Brevo counts the wave's spam reports
		// for the campaign's stop line (reengagement.OutboundWaveTag)
		tags = append(tags, reengagement.OutboundWaveTag(reengagement.OutboundStepCampaign(step), row.StartedAt))
	}
	return &ReengagementSendPlan{
		Step:       step,
		Template:   decision.Template,
		Variant:    decision.Variant,
		Locale:     locale,
		TemplateId: templateId,
		Params:     reengagement.BuildParams(in),
		Tags:       tags,
		ReplyTo:    replyTo,
	}, nil
}

// brevoSendReengagementTemplate posts one email; refuses while disabled so no
// path can bypass the switch.
func brevoSendReengagementTemplate(ctx context.Context, to string, plan *ReengagementSendPlan) (string, error) {
	if !ReengagementEnabled() {
		return "", fmt.Errorf("re-engagement is disabled (reengagement.yml enabled: false)")
	}
	cfg := model.Reengagement()
	replyTo := plan.ReplyTo
	if plan.Variant == reengagement.VariantLabs {
		// Both the mailbox and the exact template can change after selection.
		// Never allow the usual default variant here, even in a preview.
		if plan.TemplateId <= 0 || cfg.Outbound.Brevo.Templates[plan.Template][plan.Variant][plan.Locale] != plan.TemplateId {
			return "", fmt.Errorf("missing labs template")
		}
		replyTo = cfg.OutboundHumanMailbox()
		if replyTo == "" {
			return "", fmt.Errorf("human-only reply mailbox unavailable")
		}
	} else if replyTo == "" {
		replyTo = cfg.EffectiveReplyTo()
	}
	return brevoPostSmtpEmail(ctx, &brevoSmtpEmailArgs{
		To:         []brevoEmailAddress{{Email: to}},
		TemplateId: plan.TemplateId,
		Params:     plan.Params,
		Tags:       plan.Tags,
		ReplyTo:    &brevoEmailAddress{Email: replyTo},
		Headers:    map[string]string{"X-Mailin-custom": "reengagement:" + plan.Step + ":" + plan.Template + ":" + plan.Variant},
	})
}

// reengagementMailAddress is the address a stream's email goes to: the
// admin's email login, else a confirmed product-updates address
// (model.GetNetworkMailAddress). Stream T's trial mail goes to email logins
// only (model.ListTrialStartsForReengagement), as onboarding and gift mail
// do: a product-updates address is consent to product news and tips.
func reengagementMailAddress(ctx context.Context, networkId server.Id, stream string) (string, bool) {
	if stream == reengagement.StreamTrial {
		return model.GetNetworkEmailLogin(ctx, networkId)
	}
	return model.GetNetworkMailAddress(ctx, networkId)
}

// sendReengagementEmail renders and sends one step. Returns "sent" or
// "dry_run" and the decision the email went out with (W1 drops to its default
// variant when no offer could be issued); an error means retry. W1 issues its
// win-back offer here, after the one-a-week deferral and right before the
// send, so the offer's deadline starts with the email; a dry run issues
// nothing.
func sendReengagementEmail(ctx context.Context, row *model.NetworkReengagement, reader mailReader, step string, decision reengagement.Decision, facts reengagement.Facts, now time.Time) (string, reengagement.Decision, error) {
	userAuth, ok := reengagementMailAddress(ctx, row.NetworkId, row.Stream)
	if !ok {
		return "", decision, fmt.Errorf("network %s has no admin email", row.NetworkId)
	}
	if !ReengagementEnabled() {
		plan, err := buildReengagementSendPlan(ctx, row, reader, step, decision, facts, nil, now)
		if err != nil {
			return "", decision, err
		}
		glog.V(1).Infof("[reengagement]dry run: would send %s/%s/%s (template %d) to %s for network %s\n",
			plan.Template, plan.Variant, plan.Locale, plan.TemplateId, maskEmail(userAuth), row.NetworkId)
		return "dry_run", decision, nil
	}
	var offer *model.WinbackOffer
	if decision.Template == reengagement.TemplateW1Winback {
		var err error
		offer, decision, err = issueWinbackOfferForSend(ctx, row, decision, now)
		if err != nil {
			return "", decision, err
		}
	}
	plan, err := buildReengagementSendPlan(ctx, row, reader, step, decision, facts, offer, now)
	if err != nil {
		return "", decision, err
	}
	messageId, err := brevoSendReengagementTemplate(ctx, userAuth, plan)
	if err != nil {
		return "", decision, err
	}
	server.Tx(ctx, func(tx server.PgTx) {
		model.AddNetworkReengagementEmailInTx(tx, ctx, &model.NetworkReengagementEmail{
			MessageId:         messageId,
			NetworkId:         row.NetworkId,
			Step:              step,
			Template:          plan.Template,
			Variant:           plan.Variant,
			Experiment:        row.ExperimentId,
			ExperimentVariant: row.Variant,
			TemplateId:        plan.TemplateId,
			Locale:            plan.Locale,
			SentAt:            now,
		})
	})
	writeReengagementEmailEvent(ctx, server.Id{}, row, model.EventReengageEmailSent, plan.Template, plan.Variant, step, now)
	return "sent", decision, nil
}

// Records a reengage.* email event. eventId names the event
// (BrevoWebhookArgs.eventIdFor), so a repeat of what writes it stores it once;
// the zero id names nothing. repeated is true only when an event with eventId
// was stored already. Never fails the caller.
func writeReengagementEmailEvent(ctx context.Context, eventId server.Id, row *model.NetworkReengagement, name string, template string, variant string, step string, at time.Time) (repeated bool) {
	props := map[string]any{"step": template, "flow_step": step, "variant": variant}
	if row.ExperimentId != "" {
		props["experiment"] = row.ExperimentId
		// no arm when every arm is paused: an empty arm is no token and
		// would refuse the event (writeOnboardingEmailEvent)
		if row.Variant != "" {
			props["arm"] = row.Variant
		}
	}
	validated, err := model.ValidateServerEvent(name, props)
	if err != nil {
		glog.Errorf("[reengagement]refusing %s: %s\n", name, err)
		return false
	}
	event := &model.OnboardingEvent{
		EventId:    eventId,
		NetworkId:  row.NetworkId,
		Name:       name,
		At:         at,
		ReceivedAt: server.NowUtc(),
		Platform:   row.Platform,
		Experiment: row.ExperimentId,
		Variant:    row.Variant,
		Props:      validated,
	}
	stored, err := model.AddOnboardingEventOnce(ctx, event)
	if err != nil {
		glog.Errorf("[reengagement]could not write %s for network %s: %s\n", name, row.NetworkId, err)
		return false
	}
	return !stored
}

// ----- the webhook -----

func reengagementEventForWebhook(event string) string {
	switch onboarding.EventForWebhook(event) {
	case model.EventEmailDelivered:
		return model.EventReengageEmailDelivered
	case model.EventEmailClicked:
		return model.EventReengageEmailClicked
	case model.EventEmailBounced:
		return model.EventReengageEmailBounced
	case model.EventEmailComplained:
		return model.EventReengageEmailComplained
	case model.EventEmailUnsubscribed:
		return model.EventReengageEmailUnsubscribed
	}
	// opens are not recorded: they decide nothing (Apple Mail Privacy
	// Protection) and in the EU they need consent
	return ""
}

// handleReengagementBrevoWebhook records a delivery event against the send it
// belongs to. A bounce or complaint suppresses every campaign; an
// unsubscribe ends the episode (the caller turns product updates off). An
// event of a re-engagement send that names no recorded send is only counted
// by template (urnetwork_reengagement_webhook_unattributed_events_total):
// Brevo's anonymous clicks and spam reports, which are never looked up, and
// ids that no send recorded.
func handleReengagementBrevoWebhook(ctx context.Context, args *BrevoWebhookArgs) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[reengagement]webhook %s failed: %v\n", args.Event, r)
		}
	}()
	name := reengagementEventForWebhook(args.Event)
	if name == "" {
		return
	}
	if brevoWebhookAnonymous(args) {
		if template, ok := brevoWebhookCampaignTemplate(args, "reengagement"); ok {
			reengagementWebhookUnattributedEventsTotal.WithLabelValues(name, template, brevoWebhookUnattributedAnonymous).Inc()
			if name == model.EventReengageEmailComplained {
				reportAnonymousBrevoComplaint("reengagement", template)
			}
		}
		return
	}
	email := model.GetNetworkReengagementEmail(ctx, args.MessageId)
	if email == nil {
		if template, ok := brevoWebhookCampaignTemplate(args, "reengagement"); ok {
			reengagementWebhookUnattributedEventsTotal.WithLabelValues(name, template, brevoWebhookUnattributedUnknownSend).Inc()
		}
		return
	}
	at := server.NowUtc()
	if 0 < args.TsEvent {
		at = time.Unix(args.TsEvent, 0).UTC()
	}
	row := model.GetNetworkReengagement(ctx, email.NetworkId)
	if row == nil {
		row = &model.NetworkReengagement{NetworkId: email.NetworkId}
	}
	eventRow := *row
	eventRow.ExperimentId, eventRow.Variant = email.Experiment, email.ExperimentVariant
	// a redelivery stores and counts the event once: N1's hard-bounce stop
	// counts the bounce events. What follows sets state, so it runs again, in
	// case the first delivery stopped before it
	if !writeReengagementEmailEvent(ctx, args.eventIdFor(name), &eventRow, name, email.Template, email.Variant, email.Step, at) {
		reengagementWebhookEventsTotal.WithLabelValues(name, email.Template).Inc()
	}
	switch name {
	case model.EventReengageEmailBounced:
		SuppressNetworkMarketing(ctx, email.NetworkId, reengagement.ExitBounced, at)
		applyReengagementExit(ctx, row, reengagement.ExitBounced, "", "", false, at)
		if email.Step == reengagement.StepN1 {
			// an N1 bounce may trip stream N's hard-bounce stop
			// (reengagement_never_activated.go)
			neverActivatedStreamStopped(ctx, server.NowUtc(), true)
		}
	case model.EventReengageEmailComplained:
		SuppressNetworkMarketing(ctx, email.NetworkId, reengagement.ExitComplained, at)
		applyReengagementExit(ctx, row, reengagement.ExitComplained, "", "", false, at)
	case model.EventReengageEmailUnsubscribed:
		applyReengagementExit(ctx, row, reengagement.ExitOptOut, "", "", false, at)
	}
}

// ----- landing clicks and one-tap answers (onboarding_controller.go routes
// tokens with a re-engagement flow step here) -----

// recordReengagementClick records a landing click; the keep page's click is
// the keep-or-go answer. eventIdFor names each event the click writes, so a
// resent click stores each once (the zero id names nothing). The keep itself
// is set again by a resend, to the same days from its own time.
func recordReengagementClick(clientSession *session.ClientSession, claims *onboarding.TokenClaims, slug string, eventIdFor func(name string) server.Id) {
	ctx := clientSession.Ctx
	now := server.NowUtc()
	writeServerEventOnce(clientSession, claims.NetworkId, eventIdFor(model.EventReengageLandingClicked), model.EventReengageLandingClicked, map[string]any{
		"step":      slug,
		"flow_step": claims.FlowStep,
	}, "")
	if slug == onboarding.SlugKeep && !onboarding.IsOutboundFlowStep(claims.FlowStep) {
		s := model.Reengagement().ScheduleValue()
		model.SetNetworkReengagementKeep(ctx, claims.NetworkId, now.Add(time.Duration(s.KeepDays)*day))
		writeServerEventOnce(clientSession, claims.NetworkId, eventIdFor(model.EventReengageKeep), model.EventReengageKeep, map[string]any{"flow_step": claims.FlowStep}, "")
	}
}

// recordReengagementAnswer records an R2 answer and routes the network. An
// outbound token's link carries no R2 answer, and opening it saves nothing:
// the outbound stream's answers are saved only on the answer page's button
// press (outbound-answer-links), and only onto its own episode.
func recordReengagementAnswer(clientSession *session.ClientSession, claims *onboarding.TokenClaims, reason string) {
	if onboarding.IsOutboundFlowStep(claims.FlowStep) {
		return
	}
	WriteServerEvent(clientSession, claims.NetworkId, model.EventReengageReason, map[string]any{
		"reason":    reason,
		"flow_step": claims.FlowStep,
	}, "")
	applyReengagementAnswer(clientSession.Ctx, claims.NetworkId, reason, server.NowUtc())
}

// applyReengagementAnswer records an answer on the network's episode and
// routes it (reengagement.RouteAnswer): the R2 email's one-tap link and the
// apps' welcome-back sheet (reengage.reason.submitted) give the same five
// answers, with the same effect. A network that never had an episode keeps
// only the event.
func applyReengagementAnswer(ctx context.Context, networkId server.Id, reason string, now time.Time) {
	if !reengagement.IsR2Reason(reason) {
		return
	}
	row := model.GetNetworkReengagement(ctx, networkId)
	if row == nil {
		return
	}
	answer := reengagement.RouteAnswer(reason)
	if row.Stream == reengagement.StreamOutbound && !row.Exited() {
		// an open outbound episode's reason is its one-tap answer, read only
		// by its own follow-up (Q-OB-4): an R2 answer from the apps neither
		// replaces it nor ends the episode. What the answer does to the
		// network still holds
		s := model.Reengagement().ScheduleValue()
		if answer.Suppress != "" {
			SuppressNetworkMarketing(ctx, networkId, answer.Suppress, now)
		}
		if answer.JoinFix != "" {
			model.JoinNetworkReengagementFix(ctx, networkId, answer.JoinFix, row.Platform, now)
		}
		if answer.Quiet {
			model.SetNetworkReengagementQuiet(ctx, networkId, now.Add(time.Duration(s.QuietDays)*day))
		}
		return
	}
	model.SetNetworkReengagementAnswer(ctx, networkId, reason, now)
	if answer.ExitReason != "" {
		applyReengagementExit(ctx, row, answer.ExitReason, answer.Suppress, answer.JoinFix, answer.Quiet, now)
	}
}

// ----- tooling (bringyourctl reengagement) -----

type ReengagementStatus struct {
	Row       *model.NetworkReengagement        `json:"row"`
	MailState *model.NetworkMailState           `json:"mail_state"`
	Emails    []*model.NetworkReengagementEmail `json:"emails"`
	Facts     *reengagement.Facts               `json:"facts,omitempty"`
	// the context a scan would open an episode in now, with its sources
	Context ReengagementContext `json:"context"`
	// what the network's apps and browsers last reported
	MailContext *model.NetworkMailContext `json:"mail_context,omitempty"`
}

func ReengagementNetworkStatus(ctx context.Context, networkId server.Id) *ReengagementStatus {
	status := &ReengagementStatus{
		Row:         model.GetNetworkReengagement(ctx, networkId),
		MailState:   model.GetNetworkMailState(ctx, networkId),
		Emails:      model.ListNetworkReengagementEmails(ctx, networkId),
		MailContext: model.GetNetworkMailContext(ctx, networkId),
	}
	status.Context = reengagementContext(ctx, networkId)
	if status.Row != nil {
		facts := loadReengagementFacts(ctx, status.Row, server.NowUtc())
		status.Facts = &facts
	}
	return status
}

type ReengagementPreview struct {
	Decision reengagement.Decision `json:"decision"`
	Plan     *ReengagementSendPlan `json:"plan,omitempty"`
	Error    string                `json:"error,omitempty"`
}

// ReengagementNetworkPreview renders the decision a step would make now and,
// when it would send, the plan. Nothing is sent.
func ReengagementNetworkPreview(ctx context.Context, networkId server.Id, step string) (*ReengagementPreview, error) {
	row := model.GetNetworkReengagement(ctx, networkId)
	if row == nil {
		return nil, fmt.Errorf("network %s has no re-engagement row", networkId)
	}
	now := server.NowUtc()
	facts := loadReengagementFacts(ctx, row, now)
	decision := reengagement.Decide(step, facts, model.Reengagement().ScheduleValue())
	preview := &ReengagementPreview{Decision: decision}
	if decision.Action == reengagement.ActionSend || decision.Action == reengagement.ActionVirtual {
		plan, err := buildReengagementSendPlan(ctx, row, reengagementMailReader(ctx, row), step, decision, facts, nil, now)
		if err != nil {
			preview.Error = err.Error()
		} else {
			preview.Plan = plan
		}
	}
	return preview, nil
}

// ReengagementSendTest sends ONE template to an explicit address with sample
// data. Behind `enabled`; records nothing.
func ReengagementSendTest(ctx context.Context, to string, template string, variant string, locale string) (string, error) {
	if !ReengagementEnabled() {
		return "", fmt.Errorf("re-engagement is disabled (reengagement.yml enabled: false)")
	}
	if variant == "" {
		variant = reengagement.VariantDefault
	}
	if locale == "" {
		locale = "en"
	}
	cfg := model.Reengagement()
	brevo, companyLine, replyTo := &cfg.Brevo, cfg.EffectiveCompanyLine(), ""
	if reengagement.IsOutboundTemplate(template) {
		// the outbound stream's templates, with its own ids, footer and
		// reply-to, so each version can be seen before its confirmation
		brevo, companyLine, replyTo = &cfg.Outbound.Brevo, cfg.EffectiveOutboundCompanyLine(), cfg.EffectiveOutboundReplyTo()
	}
	templateId, matched, ok := brevo.TemplateIdLocale(template, variant, locale)
	if !ok {
		return "", fmt.Errorf("no Brevo template for %s/%s/%s", template, variant, locale)
	}
	now := server.NowUtc()
	last, answered, ended, expires := now.Add(-35*day), now.Add(-20*day), now.Add(-40*day), now.Add(14*day)
	plan := &ReengagementSendPlan{
		Step: "test", Template: template, Variant: variant, Locale: matched, TemplateId: templateId,
		Params: reengagement.BuildParams(reengagement.ParamsInput{
			Template: template, Variant: variant, Locale: matched, Location: time.UTC, Now: now,
			SiteUrl: cfg.EffectiveSiteUrl(), Token: "test", CompanyLine: companyLine,
			DailyDataGb:   float64(model.Pro().Free.Data) / float64(model.Gib),
			LastConnectAt: &last, ReasonAt: &answered, ProEndedAt: &ended, OfferExpiresAt: &expires,
			Highlights: reengagement.TemplateHighlights, PqReady: cfg.PqReady,
		}),
		Tags:    []string{"reengagement", "test", template, variant},
		ReplyTo: replyTo,
	}
	return brevoSendReengagementTemplate(ctx, to, plan)
}
