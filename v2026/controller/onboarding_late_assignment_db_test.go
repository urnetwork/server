// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// A sequence test that ran and stopped at the start of today, its successor
// not in the registry yet: what a server on the older config sees from the
// stop on.
func testStoppedSequence(now time.Time) *model.OnboardingExperiment {
	return &model.OnboardingExperiment{
		Id:         "email_sequence_stopped_test",
		Surface:    model.ExperimentSurfaceEmailSequence,
		Status:     model.ExperimentStatusRunning,
		Start:      now.Add(-30 * 24 * time.Hour).Format("2006-01-02"),
		Stop:       now.Format("2006-01-02"),
		Allocation: map[string]float64{"control": 50, model.ExperimentVariantHoldout: 50},
		Variants:   map[string]map[string]any{"control": {"template": "default"}, model.ExperimentVariantHoldout: {"template": "none"}},
	}
}

// Its successor, running from that same day with every network in `arm`.
func testSequenceSuccessor(now time.Time, arm string) *model.OnboardingExperiment {
	allocation := map[string]float64{"control": 0, model.ExperimentVariantHoldout: 0}
	allocation[arm] = 100
	return &model.OnboardingExperiment{
		Id:         "email_sequence_successor_test",
		Surface:    model.ExperimentSurfaceEmailSequence,
		Status:     model.ExperimentStatusRunning,
		Start:      now.Format("2006-01-02"),
		Allocation: allocation,
		Variants:   map[string]map[string]any{"control": {"template": "default"}, model.ExperimentVariantHoldout: {"template": "none"}},
	}
}

// testingSequenceConfig runs the campaign with sends enabled over the given
// registry, until the returned function restores the previous config.
func testingSequenceConfig(experiments ...*model.OnboardingExperiment) func() {
	return model.Testing_SetOnboardingConfig(&model.OnboardingConfig{
		Enabled: true,
		Brevo: model.OnboardingBrevoConfig{Templates: map[string]map[string]map[string]int{
			onboarding.TemplateE1Connect:    {onboarding.VariantDefault: {"en": 30}},
			onboarding.TemplateE4bSetupHelp: {onboarding.VariantDefault: {"en": 510}},
		}},
		Experiments: experiments,
	})
}

// testingBrevoStandIn accepts every template send and returns the ones so
// far; every other call succeeds and is not counted.
func testingBrevoStandIn() (sends func() []map[string]any, restore func()) {
	var lock sync.Mutex
	accepted := []map[string]any{}
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/smtp/email") {
			body, _ := io.ReadAll(r.Body)
			var send map[string]any
			_ = json.Unmarshal(body, &send)
			lock.Lock()
			accepted = append(accepted, send)
			lock.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"messageId":"<synthetic-` + server.NewId().String() + `@smtp.example>"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	previousBaseUrl, previousApiKey := brevoApiBaseUrl, brevoApiKey
	brevoApiBaseUrl = testServer.URL + "/v3"
	brevoApiKey = func() string { return "synthetic-brevo-key" }
	sends = func() []map[string]any {
		lock.Lock()
		defer lock.Unlock()
		return slices.Clone(accepted)
	}
	restore = func() {
		testServer.Close()
		brevoApiBaseUrl, brevoApiKey = previousBaseUrl, previousApiKey
	}
	return
}

// The 2026-12-22 gap: a test of the mail sequence stops, and for a while the
// servers' config holds no successor. A sign-up in the gap has no arm and
// waits for its day 1 email. When the config with the successor at 100%
// holdout is live before that email, the network takes the successor's
// holdout and is mailed nothing. Two such rows: one enrolled here in the gap,
// run from the task its enrollment stored, and one as an earlier release left
// it, row and task written before this one started, claimed by the worker.
// The unassigned rows used to be mailed the whole sequence.
func TestOnboardingGapSignupTakesTheSuccessorsHoldout(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		sends, restoreBrevo := testingBrevoStandIn()
		defer restoreBrevo()
		now := server.NowUtc()
		restoreGap := testingSequenceConfig(testStoppedSequence(now))
		defer restoreGap()

		target := task.NewTaskTargetWithPost(OnboardingCampaignStep, OnboardingCampaignStepPost)
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()

		// signs up in the gap
		signup, signupUser := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, signup, "synthetic-gap-signup-"+signup.String(), signupUser)
		model.AccountPreferencesSetForNetwork(ctx, signup, true)
		signupSession := session.NewLocalClientSession(ctx, "", &session.ByJwt{NetworkId: signup, UserId: signupUser})
		defer signupSession.Cancel()
		EnrollNetworkOnboarding(signupSession, signup, "synthetic-gap-signup@example.com", false)
		row := model.GetNetworkOnboarding(ctx, signup)
		if row == nil || row.Exited() || row.ExperimentId != "" || row.NextStep != onboarding.StepE1 {
			tb.Fatalf("the gap sign-up is not an unassigned row waiting for e1: %+v", row)
		}
		var signupTask server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT task_id FROM pending_task WHERE function_name=$1 AND args_json::jsonb->>'network_id'=$2`,
				target.TargetFunctionName(), signup.String()).Scan(&signupTask))
		})

		// the row and task an earlier release left, its e1 due
		earlier := server.NewId()
		model.Testing_CreateNetwork(ctx, earlier, "synthetic-gap-earlier-"+earlier.String(), server.NewId())
		model.AccountPreferencesSetForNetwork(ctx, earlier, true)
		if !model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{NetworkId: earlier, CreatedAt: now.Add(-24 * time.Hour),
			Email: true, NextStep: onboarding.StepE1, NextSendAt: &now}) {
			tb.Fatal("campaign fixture missing")
		}
		testingReportUtcMailZone(tb, ctx, earlier)
		earlierTask := task.ScheduleTask(OnboardingCampaignStep, &OnboardingCampaignStepArgs{NetworkId: earlier, Step: onboarding.StepE1}, owner,
			task.RunAt(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)))

		// the config with the successor is live before either email
		successor := testSequenceSuccessor(now, model.ExperimentVariantHoldout)
		restoreSuccessor := testingSequenceConfig(testStoppedSequence(now), successor)
		defer restoreSuccessor()

		if _, _, err := target.RunSpecific(ctx, task.GetTasks(ctx, signupTask)[signupTask]); err != nil {
			tb.Fatal("the gap sign-up's e1", err)
		}
		settings := task.DefaultTaskWorkerSettings()
		settings.ClaimRegisteredTargetsOnly = true
		worker := task.NewTaskWorker(ctx, settings)
		defer worker.Close()
		worker.AddTargets(target)
		finished, retried, posts, err := worker.EvalTasks(1)
		if err != nil || !slices.Equal(finished, []server.Id{earlierTask}) || len(retried)+len(posts) != 0 {
			tb.Fatal("the earlier release's e1 did not run", finished, retried, posts, err)
		}

		if mail := sends(); len(mail) != 0 {
			tb.Errorf("%d emails went to networks the running test holds out", len(mail))
		}
		for _, networkId := range []server.Id{signup, earlier} {
			row := model.GetNetworkOnboarding(ctx, networkId)
			connect.AssertEqual(tb, row.ExperimentId, successor.Id)
			connect.AssertEqual(tb, row.EmailVariant, model.ExperimentVariantHoldout)
			connect.AssertEqual(tb, row.ExitReason, onboarding.ExitHoldout)
			connect.AssertEqual(tb, row.NextStep, "")
			connect.AssertEqual(tb, len(model.ListNetworkOnboardingEmails(ctx, networkId)), 0)
		}
	})
}

// The other rows the rule meets at their next email. An unassigned one that
// was never mailed takes the running test's mailed arm, and its email carries
// it; with no test running after one closed it exits as paused and gets no
// email; in a registry that never tested the sequence it is mailed as before.
// A row mailed already, by its own send time or only by the email's record,
// and a row with an arm of the stopped test go on as they began.
func TestOnboardingLateAssignmentLeavesOtherRowsAlone(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		sends, restoreBrevo := testingBrevoStandIn()
		defer restoreBrevo()
		now := server.NowUtc()
		stopped := testStoppedSequence(now)
		held := testSequenceSuccessor(now, model.ExperimentVariantHoldout)
		mailed := testSequenceSuccessor(now, "control")
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()

		// one step of a network, a day old unless changed, under a registry: how many emails it
		// sent, and the row after it
		step := func(name string, step string, change func(row *model.NetworkOnboarding), recorded bool, experiments ...*model.OnboardingExperiment) (int, *model.NetworkOnboarding) {
			defer testingSequenceConfig(experiments...)()
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "synthetic-late-"+name+"-"+networkId.String(), server.NewId())
			model.AccountPreferencesSetForNetwork(ctx, networkId, true)
			row := &model.NetworkOnboarding{NetworkId: networkId, CreatedAt: now.Add(-24 * time.Hour), Email: true, NextStep: step, NextSendAt: &now}
			if change != nil {
				change(row)
			}
			if !model.CreateNetworkOnboarding(ctx, row) {
				tb.Fatal(name, "campaign fixture missing")
			}
			if row.E1SentAt != nil {
				server.Tx(ctx, func(tx server.PgTx) {
					model.AdvanceNetworkOnboardingInTx(tx, ctx, networkId, onboarding.StepE1, row.E1SentAt, row.Path, step, &now, now)
				})
			}
			if recorded {
				server.Tx(ctx, func(tx server.PgTx) {
					model.AddNetworkOnboardingEmailInTx(tx, ctx, &model.NetworkOnboardingEmail{MessageId: "<synthetic-" + networkId.String() + "@smtp.example>",
						NetworkId: networkId, Step: onboarding.StepE1, Template: onboarding.TemplateE1Connect, Variant: onboarding.VariantDefault, TemplateId: 30, Locale: "en", SentAt: now})
				})
			}
			testingReportUtcMailZone(tb, ctx, networkId)
			before := len(sends())
			if _, err := OnboardingCampaignStep(&OnboardingCampaignStepArgs{NetworkId: networkId, Step: step}, owner); err != nil {
				tb.Fatal(name, err)
			}
			return len(sends()) - before, model.GetNetworkOnboarding(ctx, networkId)
		}

		// the running test mails it: the arm is recorded, on the email too
		count, row := step("mailed-arm", onboarding.StepE1, nil, false, stopped, mailed)
		connect.AssertEqual(tb, count, 1)
		connect.AssertEqual(tb, row.ExperimentId, mailed.Id)
		connect.AssertEqual(tb, row.EmailVariant, "control")
		emails := model.ListNetworkOnboardingEmails(ctx, row.NetworkId)
		connect.AssertEqual(tb, len(emails), 1)
		connect.AssertEqual(tb, emails[0].Experiment, mailed.Id)
		connect.AssertEqual(tb, emails[0].ExperimentVariant, "control")

		// no test runs, and one has: no email
		count, row = step("closed", onboarding.StepE1, nil, false, stopped)
		connect.AssertEqual(tb, count, 0)
		connect.AssertEqual(tb, row.ExitReason, onboarding.ExitPaused)
		connect.AssertEqual(tb, row.ExperimentId, "")

		// the sequence was never tested: the plain sequence
		count, row = step("untested", onboarding.StepE1, nil, false)
		connect.AssertEqual(tb, count, 1)
		connect.AssertEqual(tb, row.Exited(), false)

		// mailed already: on as it began, with no arm, to its last email
		sentAt := now.Add(-6 * 24 * time.Hour)
		count, row = step("mailed", onboarding.StepE4, func(row *model.NetworkOnboarding) {
			row.CreatedAt, row.Path, row.E1SentAt = now.Add(-7*24*time.Hour), onboarding.PathA, &sentAt
		}, false, stopped, held)
		connect.AssertEqual(tb, count, 1)
		connect.AssertEqual(tb, row.ExperimentId, "")
		connect.AssertEqual(tb, row.ExitReason, onboarding.ExitDone)

		// sent, and the step failed before the row recorded it
		_, row = step("recorded", onboarding.StepE1, nil, true, stopped, held)
		connect.AssertEqual(tb, row.ExperimentId, "")
		connect.AssertEqual(tb, row.Exited(), false)

		// an arm of the stopped test stands
		count, row = step("assigned", onboarding.StepE1, func(row *model.NetworkOnboarding) { row.ExperimentId, row.EmailVariant = stopped.Id, "control" }, false, stopped, held)
		connect.AssertEqual(tb, count, 1)
		connect.AssertEqual(tb, row.ExperimentId, stopped.Id)
		connect.AssertEqual(tb, row.EmailVariant, "control")
	})
}
