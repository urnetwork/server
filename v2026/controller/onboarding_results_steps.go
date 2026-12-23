// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The results rollup in small steps.
//
// The rollup of a night reads every sign-up of the last `results.rollup_days`
// days, 3.2 million on 2026-12-22. One run did it all: from 2026-12-13 it met
// the task framework's limit of 2 minutes and wrote nothing, and with a longer
// limit it would read for the most part of an hour without a pause, on a
// primary that has no quiet hour.
//
// So a pass over the window is a chain of steps. A step does one thing (it
// opens the pass, or recomputes one cohort day, or coarsens some old events)
// and hands its place to the next in the task's arguments. Before a step the
// primary's load is asked, and after it the chain rests for as long as the step
// took, at least MinPause. Steps run only within the window of hours of the
// settings. A pass the window ends goes on where it was the next night, and
// the next pass starts after it.
//
// The chain has a task and a key of its own. The task of the release before,
// OnboardingResultsRollup, is not touched: raising its limit would hand the
// longer limit to a process of that release, which loads the whole window at
// once and has no bound on the events it writes. A process of this release
// that meets it does nothing and does not schedule it again.

type OnboardingResultsStepSettings struct {
	// how long one step may take. The largest cohort day held 736,000 networks
	// (2026-12-12).
	MaxTime time.Duration
	// the hours of the UTC day in which steps start: from StartHour until
	// WindowLength after it
	StartHour    time.Duration
	WindowLength time.Duration
	// the chain rests for the time a step took, and at least this long
	MinPause time.Duration
	// how long after a step that found the primary loaded it is tried again
	LoadedPause time.Duration
	// see OnboardingResultsRollupSettings
	FactsBatchSize int
	// the most retention events one step writes, and one pass. The networks
	// past it are written by a later pass.
	RetentionEventsPerStep int
	RetentionEventsPerPass int
	// the most connect.day events one step coarsens, in transactions of
	// CoarsenChunk, and the most such steps of a pass
	CoarsenedConnectDaysPerStep int
	CoarsenChunk                int
	CoarsenStepsPerPass         int
	// the most events past their retention one pass deletes
	PrunedEventsPerPass int
	// why the primary should be left alone now, or ""
	Saturation func(ctx context.Context) (string, error)
}

func DefaultOnboardingResultsStepSettings() *OnboardingResultsStepSettings {
	return &OnboardingResultsStepSettings{
		MaxTime: 10 * time.Minute,
		// 21:00 to 23:30 UTC holds the lowest peaks of the primary's cpu, and
		// keeps clear of the midnight grant and of the 01:00 export
		StartHour:                   21 * time.Hour,
		WindowLength:                150 * time.Minute,
		MinPause:                    15 * time.Second,
		LoadedPause:                 5 * time.Minute,
		FactsBatchSize:              10000,
		RetentionEventsPerStep:      20000,
		RetentionEventsPerPass:      200000,
		CoarsenedConnectDaysPerStep: 50000,
		CoarsenChunk:                2000,
		CoarsenStepsPerPass:         20,
		PrunedEventsPerPass:         10000,
		Saturation:                  server.DbSaturation,
	}
}

// The first moment from now on at which a step may start.
func (self *OnboardingResultsStepSettings) nextStart(now time.Time) time.Time {
	start := onboarding.CohortDay(now).Add(self.StartHour)
	switch {
	case now.Before(start):
		return start
	case now.Before(start.Add(self.WindowLength)):
		return now
	default:
		return self.nextDay(now)
	}
}

// The start of the next day's hours.
func (self *OnboardingResultsStepSettings) nextDay(now time.Time) time.Time {
	return onboarding.CohortDay(now).Add(24*time.Hour + self.StartHour)
}

// Where a pass is. Without To no pass is under way, and the next step opens
// one.
type OnboardingResultsPass struct {
	// the newest cohort day of the last pass that ended. It is not done again:
	// a taskworker's start brings the chain's next step forward.
	DoneTo time.Time `json:"done_to,omitzero"`
	// the cohort days of the pass, and the day recomputed next, newest first:
	// before From when all are done
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	Day  time.Time `json:"day"`
	// spent of the pass's limits
	RetentionEvents int `json:"retention_events,omitempty"`
	CoarsenSteps    int `json:"coarsen_steps,omitempty"`
}

func (self *OnboardingResultsPass) open() bool {
	return !self.To.IsZero()
}

type OnboardingResultsStepArgs struct {
	Pass OnboardingResultsPass `json:"pass"`
}

type OnboardingResultsStepResult struct {
	Pass OnboardingResultsPass `json:"pass"`
	// when the next step starts
	NextAt time.Time `json:"next_at"`
	// what the step did, for the log and the finished task
	Did string `json:"did"`
}

const onboardingResultsStepTaskKey = "onboarding_results_step"

// ScheduleOnboardingResultsStep schedules the chain once. A chain under way
// keeps its place and its time.
func ScheduleOnboardingResultsStep(clientSession *session.ClientSession, tx server.PgTx) {
	settings := DefaultOnboardingResultsStepSettings()
	scheduleOnboardingResultsStep(clientSession, tx, OnboardingResultsPass{}, settings.nextStart(server.NowUtc()), settings)
}

func scheduleOnboardingResultsStep(clientSession *session.ClientSession, tx server.PgTx, pass OnboardingResultsPass, at time.Time, settings *OnboardingResultsStepSettings) {
	task.ScheduleTaskInTx(
		tx,
		OnboardingResultsStep,
		&OnboardingResultsStepArgs{Pass: pass},
		clientSession,
		task.RunOnce(onboardingResultsStepTaskKey),
		task.RunAt(at),
		task.MaxTime(settings.MaxTime),
	)
}

// OnboardingResultsStep is one step of the chain. Every step can be repeated:
// it replaces the rows it computes and writes only the events a network lacks.
func OnboardingResultsStep(
	args *OnboardingResultsStepArgs,
	clientSession *session.ClientSession,
) (*OnboardingResultsStepResult, error) {
	result, err := runOnboardingResultsStep(clientSession.Ctx, args.Pass, server.NowUtc(), DefaultOnboardingResultsStepSettings())
	if err != nil {
		onboardingResultsRollupTotal.WithLabelValues("failed").Inc()
	}
	return result, err
}

func OnboardingResultsStepPost(
	args *OnboardingResultsStepArgs,
	result *OnboardingResultsStepResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	scheduleOnboardingResultsStep(clientSession, tx, result.Pass, result.NextAt, DefaultOnboardingResultsStepSettings())
	return nil
}

func runOnboardingResultsStep(ctx context.Context, pass OnboardingResultsPass, now time.Time, settings *OnboardingResultsStepSettings) (result *OnboardingResultsStepResult, returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			returnErr = fmt.Errorf("onboarding results step: %v", r)
			glog.Errorf("[onboarding]results step failed: %v\n", r)
		}
	}()
	result = &OnboardingResultsStepResult{Pass: pass}
	if start := settings.nextStart(now); now.Before(start) {
		result.Did, result.NextAt = "outside the hours", start
		return result, nil
	}
	if reason, err := settings.Saturation(ctx); err != nil {
		return result, err
	} else if reason != "" {
		result.Did, result.NextAt = "waited: "+reason, settings.nextStart(now.Add(settings.LoadedPause))
		return result, nil
	}

	start := time.Now()
	config := model.Onboarding()
	next := &result.Pass
	done := false
	switch {
	case !next.open():
		// yesterday is the newest day: today's cohort is still being written
		to := onboarding.CohortDay(now).Add(-24 * time.Hour)
		if !next.DoneTo.Before(to) {
			result.Did, result.NextAt = "done for today", settings.nextDay(now)
			return result, nil
		}
		next.To = to
		next.From = next.To.Add(-time.Duration(config.EffectiveRollupDays()-1) * 24 * time.Hour)
		next.Day = next.To
		replaced := server.ReplaceKeptMailCountriesAfterTheMigration(ctx) +
			model.ReplaceKeptPurchaseCountriesAfterTheMigration(ctx) +
			model.ReplaceKeptPriceTierEvidenceCountriesAfterTheMigration(ctx) +
			ReplaceKeptMailLanguages(ctx)
		// before the days, so their rows read what it decides
		backstops := runTrialBackstop(ctx, now)
		result.Did = fmt.Sprintf("opened %s..%s: %d kept values replaced, %d trial backstops",
			next.From.Format(time.DateOnly), next.To.Format(time.DateOnly), replaced, backstops)

	case !next.Day.Before(next.From):
		day := next.Day
		limit := max(0, min(settings.RetentionEventsPerStep, settings.RetentionEventsPerPass-next.RetentionEvents))
		recomputed, err := recomputeOnboardingResultsDay(ctx, config, day, now, settings.FactsBatchSize, limit)
		if err != nil {
			return result, err
		}
		next.RetentionEvents += recomputed.queuedRetentionEvents
		next.Day = day.Add(-24 * time.Hour)
		result.Did = fmt.Sprintf("day %s: %d networks, %d rows, %d retention events (%d deferred)",
			day.Format(time.DateOnly), recomputed.Networks, recomputed.Rows, recomputed.RetentionEvents, recomputed.DeferredRetentionEvents)
		// the guardrails read the newest days only, so they don't wait for the
		// rest of the pass
		guardrailFrom := next.To.Add(-time.Duration(config.EffectiveGuardrailDays()-1) * 24 * time.Hour)
		if guardrailFrom.Before(next.From) {
			guardrailFrom = next.From
		}
		if day.Equal(guardrailFrom) {
			result.Did += fmt.Sprintf(", %d guardrail pauses", checkOnboardingGuardrails(ctx, config, now))
		}

	default:
		if next.CoarsenSteps == 0 {
			result.Did = fmt.Sprintf("pruned %d events, ", model.PruneOnboardingEvents(ctx, now, settings.PrunedEventsPerPass))
		}
		coarsened := model.CoarsenConnectDayEvents(ctx, now, settings.CoarsenedConnectDaysPerStep, settings.CoarsenChunk, settings.MaxTime/2)
		next.CoarsenSteps += 1
		result.Did += fmt.Sprintf("coarsened %d connect days", coarsened)
		done = coarsened < int64(settings.CoarsenedConnectDaysPerStep) || settings.CoarsenStepsPerPass <= next.CoarsenSteps
	}

	took := time.Since(start)
	if done {
		onboardingResultsRollupTotal.WithLabelValues("ok").Inc()
		result.Did += fmt.Sprintf("; pass %s..%s done", next.From.Format(time.DateOnly), next.To.Format(time.DateOnly))
		// a pass for the next cohort day
		*next = OnboardingResultsPass{DoneTo: next.To}
		result.NextAt = settings.nextDay(now)
	} else {
		result.NextAt = settings.nextStart(now.Add(took + max(settings.MinPause, took)))
	}
	glog.Infof("[onboarding]results step in %.1fs: %s; next at %s\n", took.Seconds(), result.Did, result.NextAt.Format(time.RFC3339))
	return result, nil
}
