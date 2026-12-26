// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// A roll of this release over the one before leaves the old nightly task with
// its limit of 2 minutes: a process of that release may still take it, and its
// code loads the whole window at once with no bound on the events it writes.
// The steps have a task of their own. A process of this release that meets the
// old task ends it.
func TestOnboardingResultsStepsLeaveTheOldTaskItsLimit(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		retryAt := server.NowUtc().Add(10 * time.Minute).Truncate(time.Second)

		// the task as the release before left it: the default limit, retrying
		var taskId server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			taskId = task.ScheduleTaskInTx(
				tx,
				OnboardingResultsRollup,
				&OnboardingResultsRollupArgs{},
				clientSession,
				task.RunOnce("onboarding_results_rollup"),
				task.RunAt(retryAt),
			)
		})

		// the taskworker's start, twice: one chain
		for range 2 {
			server.Tx(ctx, func(tx server.PgTx) {
				ScheduleOnboardingResultsStep(clientSession, tx)
			})
		}
		pending := task.GetTasks(ctx, taskId)[taskId]
		if pending == nil {
			t.Fatal("the old task is gone")
		}
		if got := time.Duration(pending.RunMaxTimeSeconds) * time.Second; got != task.DefaultMaxTime {
			t.Errorf("the old task may run %s, want its %s", got, task.DefaultMaxTime)
		}
		if !pending.RunAt.Equal(retryAt) {
			t.Errorf("the old task runs at %s, want its retry at %s", pending.RunAt, retryAt)
		}
		if got := resultsStepTestPending(t); len(got) != 1 {
			t.Errorf("%d step tasks are pending, want 1", len(got))
		}

		worker := task.NewTaskWorkerWithDefaults(ctx)
		worker.AddTargets(task.NewTaskTarget(OnboardingResultsRollup))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE pending_task SET run_at = $2 WHERE task_id = $1`, taskId, server.NowUtc().Add(-time.Hour)))
		})
		if _, _, _, err := worker.EvalTasks(10); err != nil {
			t.Fatal(err)
		}
		if task.GetTasks(ctx, taskId)[taskId] != nil {
			t.Error("the old task is still pending after a process of this release ran it")
		}
	})
}

func resultsStepTestPending(t testing.TB) (runAts []time.Time) {
	t.Helper()
	server.Db(t.Context(), func(conn server.PgConn) {
		result, err := conn.Query(t.Context(), `SELECT run_at FROM pending_task WHERE function_name LIKE '%.OnboardingResultsStep'`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var runAt time.Time
				server.Raise(result.Scan(&runAt))
				runAts = append(runAts, runAt)
			}
		})
	})
	return
}

// A pass in steps stores the rows the whole window gives at once, a day a
// step, within the limits of a step and of a pass, and ends. A restart on the
// same day does not begin it again.
func TestOnboardingResultsStepsStoreTheRowsOfTheWholeWindow(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		experiment := resultsFunnelTestExperiment()
		experiment.Start = "2026-10-01"
		config := &model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment}}
		config.Results.RollupDays = 13
		defer model.Testing_SetOnboardingConfig(config)()

		// the window's days are 10 to 12 days old: the pass reaches them last
		from, to, networks := resultsRollupTestWindow(t, experiment, 3)
		cohort := model.ListNetworkOnboardingCohort(ctx, from, to.Add(24*time.Hour))
		want := buildOnboardingResultsRows(model.Onboarding(), cohort, model.LoadOnboardingCohortFacts(ctx, cohort), server.NowUtc())

		settings := DefaultOnboardingResultsStepSettings()
		settings.StartHour, settings.WindowLength = 0, 24*time.Hour
		settings.FactsBatchSize = 1
		settings.RetentionEventsPerStep, settings.RetentionEventsPerPass = 3, 5
		settings.CoarsenedConnectDaysPerStep, settings.CoarsenChunk = 1, 1
		settings.CoarsenStepsPerPass = 2
		settings.Saturation = func(context.Context) (string, error) { return "", nil }

		now := server.NowUtc()
		pass := OnboardingResultsPass{}
		steps := 0
		for ; pass.DoneTo.IsZero(); steps += 1 {
			if 40 < steps {
				t.Fatal("the pass does not end")
			}
			result, err := runOnboardingResultsStep(ctx, pass, now, settings)
			if err != nil {
				t.Fatal(err)
			}
			if result.Pass == pass {
				t.Fatalf("a step got nowhere: %s", result.Did)
			}
			if 3 < result.Pass.RetentionEvents-pass.RetentionEvents || 5 < result.Pass.RetentionEvents {
				t.Errorf("a step took the pass from %d to %d retention events", pass.RetentionEvents, result.Pass.RetentionEvents)
			}
			pass = result.Pass
		}
		// opening, a step a day, two that coarsen
		if want := 1 + 13 + 2; steps != want {
			t.Errorf("the pass took %d steps, want %d", steps, want)
		}
		stored, expected := resultsRollupTestStoredRows(t, want, from, to)
		if len(stored) != len(expected) {
			t.Errorf("stored %d rows, want %d", len(stored), len(expected))
		}
		for key, value := range expected {
			if stored[key] != value {
				t.Errorf("row %s:\n  stored %s\n  want   %s", key, stored[key], value)
			}
		}
		retained := 0
		for _, row := range cohort {
			if model.HasOnboardingEvent(ctx, row.NetworkId, model.EventRetentionD7) {
				retained += 1
			}
		}
		if retained != 5 || networks <= 5 {
			t.Errorf("%d of %d networks have a retention event, want the pass's 5", retained, networks)
		}

		result, err := runOnboardingResultsStep(ctx, pass, now, settings)
		if err != nil {
			t.Fatal(err)
		}
		if result.Pass != pass || !result.NextAt.After(now) || result.NextAt.Before(onboarding.CohortDay(now).Add(24*time.Hour)) {
			t.Errorf("after the pass a step gave %+v", result)
		}
	})
}

// The rows a stored window holds for the experiment ids of want, keyed by
// their dimensions, as JSON without the computation time and age.
func resultsRollupTestStoredRows(t testing.TB, want []*model.OnboardingResultsRow, from time.Time, to time.Time) (stored map[string]string, expected map[string]string) {
	t.Helper()
	encode := func(r *model.OnboardingResultsRow) (string, string) {
		c := *r
		c.ComputedAt = time.Time{}
		c.MaturedDays = 0
		b, err := json.Marshal(&c)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%+v", r.Key()), string(b)
	}
	stored = map[string]string{}
	expected = map[string]string{}
	experimentIds := map[string]bool{}
	for _, r := range want {
		key, value := encode(r)
		expected[key] = value
		experimentIds[r.Experiment] = true
	}
	for experimentId := range experimentIds {
		rows, _ := model.ListOnboardingResults(t.Context(), model.OnboardingResultsFilter{Experiment: experimentId, From: from, To: to, Limit: 1000})
		for _, r := range rows {
			key, value := encode(r)
			stored[key] = value
		}
	}
	return
}

// Enrolls the test window: on each cohort day an Android, iOS, web and API
// sign-up, in alternating arms, half with an email, and all but the iOS ones
// connected on their first and third days. Returns the window.
func resultsRollupTestWindow(t testing.TB, experiment *model.OnboardingExperiment, days int) (from time.Time, to time.Time, networks int) {
	t.Helper()
	ctx := t.Context()
	today := onboarding.CohortDay(server.NowUtc())
	from = today.Add(-time.Duration(9+days) * 24 * time.Hour)
	to = from.Add(time.Duration(days-1) * 24 * time.Hour)
	events := []*model.OnboardingEvent{}
	for day := from; !day.After(to); day = day.Add(24 * time.Hour) {
		for i, platform := range []string{"android", "ios", "web", ""} {
			variant := "control"
			if networks%2 == 1 {
				variant = "holdout"
			}
			networks += 1
			createdAt := day.Add(time.Duration(9+i) * time.Hour)
			row := &model.NetworkOnboarding{
				NetworkId: resultsFunnelTestNetworkIn(experiment, variant),
				CreatedAt: createdAt,
				Email:     i%2 == 0,
				Platform:  platform,
				Locale:    "en",
				PriceTier: "standard",
				Path:      "b",
			}
			if !model.CreateNetworkOnboarding(ctx, row) {
				t.Fatalf("enroll %s on %s", platform, day.Format(time.DateOnly))
			}
			if platform == "ios" {
				continue
			}
			for _, after := range []time.Duration{time.Hour, 50 * time.Hour} {
				at := createdAt.Add(after)
				events = append(events, &model.OnboardingEvent{NetworkId: row.NetworkId, Name: model.EventConnectDay, At: at, ReceivedAt: at, Props: map[string]any{}})
			}
		}
	}
	if err := model.AddOnboardingEvents(ctx, events); err != nil {
		t.Fatal(err)
	}
	return
}

// The rollup recomputes each cohort day on its own, newest first, loading the
// day's facts in batches (OnboardingResultsRollupSettings.FactsBatchSize), so
// memory and every statement are bounded by one day where it once loaded the
// whole window at once. The stored rows are the rows the whole window gives
// at once, with one network a batch.
func TestOnboardingResultsRollupRecomputesEachCohortDayAlone(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		experiment := resultsFunnelTestExperiment()
		experiment.Start = "2026-10-01"
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment}})()

		from, to, networks := resultsRollupTestWindow(t, experiment, 3)
		cohort := model.ListNetworkOnboardingCohort(ctx, from, to.Add(24*time.Hour))
		want := buildOnboardingResultsRows(model.Onboarding(), cohort, model.LoadOnboardingCohortFacts(ctx, cohort), server.NowUtc())

		result, err := runOnboardingResultsRollup(ctx, from, to, &OnboardingResultsRollupSettings{
			FactsBatchSize:        1,
			RetentionEventsPerRun: -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		if result.Days != 3 || result.CohortNetworks != networks || result.Rows != len(want) {
			t.Fatalf("rollup %d days, %d networks, %d rows, want 3 days, %d networks, %d rows", result.Days, result.CohortNetworks, result.Rows, networks, len(want))
		}
		// every network is 10 or more days old: its retention.d7 is due
		if result.RetentionEvents != networks || result.DeferredRetentionEvents != 0 {
			t.Errorf("rollup wrote %d retention events and deferred %d, want %d and 0", result.RetentionEvents, result.DeferredRetentionEvents, networks)
		}
		stored, expected := resultsRollupTestStoredRows(t, want, from, to)
		if len(stored) != len(expected) {
			t.Errorf("stored %d rows, want %d", len(stored), len(expected))
		}
		for key, value := range expected {
			if stored[key] != value {
				t.Errorf("row %s:\n  stored %s\n  want   %s", key, stored[key], value)
			}
		}
	})
}

// A run writes at most RetentionEventsPerRun retention events and leaves the
// rest due to the next run, which finds them missing; the rows are written
// whatever the events. The waves left 1.4 million events due on 2026-12-21,
// more than one run should write.
func TestOnboardingResultsRollupLeavesRetentionEventsPastItsLimitToTheNextRun(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		experiment := resultsFunnelTestExperiment()
		experiment.Start = "2026-10-01"
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment}})()

		from, to, networks := resultsRollupTestWindow(t, experiment, 2)
		settings := &OnboardingResultsRollupSettings{FactsBatchSize: 3, RetentionEventsPerRun: 3}
		written := 0
		for run, want := range []struct {
			written  int
			deferred int
		}{
			{3, networks - 3},
			{3, networks - 6},
			{networks - 6, 0},
			{0, 0},
		} {
			result, err := runOnboardingResultsRollup(ctx, from, to, settings)
			if err != nil {
				t.Fatal(err)
			}
			if result.RetentionEvents != want.written || result.DeferredRetentionEvents != want.deferred {
				t.Errorf("run %d wrote %d retention events and deferred %d, want %d and %d", run, result.RetentionEvents, result.DeferredRetentionEvents, want.written, want.deferred)
			}
			if result.Days != 2 || result.CohortNetworks != networks || result.Rows == 0 {
				t.Errorf("run %d recomputed %d days, %d networks, %d rows", run, result.Days, result.CohortNetworks, result.Rows)
			}
			written += result.RetentionEvents
		}
		if written != networks {
			t.Errorf("the runs wrote %d retention events, want one for each of the %d networks", written, networks)
		}
		for _, row := range model.ListNetworkOnboardingCohort(ctx, from, to.Add(24*time.Hour)) {
			if !model.HasOnboardingEvent(ctx, row.NetworkId, model.EventRetentionD7) {
				t.Errorf("a network has no retention.d7")
			}
		}
	})
}

// A send of an experiment whose every arm was paused names the experiment and
// no arm. Its events are kept: an empty variant is no event token, so the
// event was refused whole, and the 5,536 onboarding sends of 2026-12-05..09
// left no sent, delivered or unsubscribed event, which the results and the
// unsubscribe guardrail count. A re-engagement event of a send with no arm is
// kept the same way.
func TestAnEmailEventOfASendWithNoArmIsKept(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		sentAt := server.NowUtc().Add(-time.Hour).Truncate(time.Second)

		networkId := server.NewId()
		messageId := fmt.Sprintf("<%s@smtp-relay.example>", server.NewId())
		server.Tx(ctx, func(tx server.PgTx) {
			model.AddNetworkOnboardingEmailInTx(tx, ctx, &model.NetworkOnboardingEmail{
				MessageId:         messageId,
				NetworkId:         networkId,
				Step:              onboarding.StepE1,
				Template:          "e1_connect",
				Variant:           "default",
				Experiment:        "email_sequence_test",
				ExperimentVariant: "",
				TemplateId:        30,
				Locale:            "en",
				SentAt:            sentAt,
			})
		})
		// the send's own event, then Brevo's
		writeOnboardingEmailEvent(ctx, server.Id{}, networkId, model.EventEmailSent, "e1_connect", onboarding.StepE1, "email_sequence_test", "", "android", sentAt)
		for i, event := range []string{"delivered", "unsubscribed"} {
			handleOnboardingBrevoWebhook(ctx, &BrevoWebhookArgs{
				Event:     event,
				Email:     "synthetic-no-arm@example.invalid",
				MessageId: messageId,
				Tags:      []string{"onboarding", "e1_connect", "default"},
				TsEvent:   sentAt.Add(time.Duration(i+1) * time.Minute).Unix(),
			})
		}
		for _, name := range []string{model.EventEmailSent, model.EventEmailDelivered, model.EventEmailUnsubscribed} {
			if !model.HasOnboardingEvent(ctx, networkId, name) {
				t.Errorf("the send with no arm has no %s", name)
			}
		}

		reengagedId := server.NewId()
		writeReengagementEmailEvent(ctx, server.Id{}, &model.NetworkReengagement{
			NetworkId:    reengagedId,
			Stream:       "lapsed",
			Platform:     "android",
			ExperimentId: "reengage_test",
			Variant:      "",
		}, model.EventReengageEmailUnsubscribed, "r1_miss_you", "default", "r1", sentAt)
		if !model.HasOnboardingEvent(ctx, reengagedId, model.EventReengageEmailUnsubscribed) {
			t.Errorf("the re-engagement send with no arm has no %s", model.EventReengageEmailUnsubscribed)
		}
	})
}
