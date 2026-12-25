//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-9 on Dana's own subscription: its models have one provider. Neither side of the alternates list takes one, though
// engy and her other plan list the same model, and a refused call asks her what to do instead of going to either.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Engy's entry of the model both plans list.
const parPlanModelAtEngy = "engy-judge-off"

// Runs the case over the two plan companies and engy, each of which lists the model.
func withParSubscriptions(t *testing.T, closing *caseClose, run func(ctx context.Context, plans *userPlanWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		// the network keeps a plan's login only in the newer format of its encrypted store
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		configureComputeLedgerWorld(settings, "")
		closing.join(settings)
		ledger := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer ledger.Close()
		if err := ledger.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := ledger.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		world := newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, &directComputeExtension{
			provider: func(args *computetest.FakeInferenceProviderArgs) {
				args.Models = append(args.Models, &computetest.FakeInferenceModel{ModelId: "judge", ContextWindow: parSellerWindow, MaxOutput: parSellerOutput,
					InputMicroUsdPerMillion: 1_000_000, OutputMicroUsdPerMillion: 1_000_000, ZeroRetention: true})
			},
		})
		run(ctx, newUserPlanWorld(t, ctx, world))
	})
}

// PAR-9 for a person whose one plan has one provider: its model takes no alternate, and at its limit they are offered
// to wait.
func parPlanAlone(ctx context.Context, plans *userPlanWorld, executable string, qualification *userPlanQualification, closing *caseClose) {
	t := plans.t
	t.Helper()
	dana := plans.enrollAlone(t, ctx, "dana-one-provider", 1, nil)
	laptop, chat := dana.devices[0], plans.companies.chat
	screens := closing.Screens()
	terminal := laptop.terminal(t, ctx, executable)
	connectUserPlanChatGpt(t, ctx, plans, terminal, plans.companies.name, "connect")
	awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop)
	qualification.at(t, ctx, plans, 0, laptop)
	models := terminal.planRun(t, ctx, "models")
	for _, name := range []string{userPlanChatGptModel, parPlanModelAtEngy} {
		if !strings.Contains(models, name) {
			t.Fatalf("ur models does not list %s:\n%s", name, models)
		}
	}
	screens.Showed("laptop", "ur models", models)
	screens.Says("laptop", "ur models", userPlanChatGptModel, parPlanModelAtEngy)
	for _, pair := range [][2]string{{userPlanChatGptModel, parPlanModelAtEngy}, {parPlanModelAtEngy, userPlanChatGptModel}} {
		shown, err := terminal.planConverse(t, ctx, []userPlanStep{{prompt: "set the models key?", answer: "y"}},
			"models", "set", "--alternate="+pair[0]+"="+pair[1])
		if err == nil || !strings.Contains(shown, userPlanChatGptModel+" is a subscription's model, which has one provider and takes no alternates") {
			t.Fatalf("naming %s as an alternate of %s ended %v:\n%s", pair[1], pair[0], err, shown)
		}
		screens.Showed("laptop", "ur models set --alternate="+pair[0], shown)
		screens.Says("laptop", "ur models set --alternate="+pair[0], userPlanChatGptModel+" is a subscription's model, which has one provider and takes no alternates")
	}

	qualification.at(t, ctx, plans, 1, laptop)

	app := laptop.app(t, ctx)
	agent := newUserPlanChat(t, ctx, app, laptop, "one-provider", userPlanChatGptModel)
	called := len(userPlanCalls(t, chat))
	if err := chat.Script(computetest.FakePlanTurn{Model: "judge", Status: 429, ResetAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	prompt := "Count the boxes. " + plans.T3().Net().Capture().CanaryText("PAR-9 plan prompt")
	question := agent.limit(t, ctx, prompt)
	if slices.Contains(question.Options, sidecar.HarnessFailureAnotherProvider) || !slices.Contains(question.Options, sidecar.PlanLimitWait) {
		t.Fatalf("Dana is offered %q for a plan with one provider", question.Options)
	}
	if calls := len(userPlanCalls(t, chat)) - called; calls != 1 || len(plans.provider.Calls()) != 0 || plans.authorizeCount.Load() != 0 {
		t.Fatalf("the refused call reached the company %d times, engy %d and the broker %d, want the company once alone",
			calls, len(plans.provider.Calls()), plans.authorizeCount.Load())
	}
	screens.Showed("laptop", "the question at the plan's limit", strings.Join(slices.Concat([]string{question.Title, question.Message}, question.Options), "\n"))
	screens.Says("laptop", "the question at the plan's limit", sidecar.PlanLimitWait)
	record, err := laptop.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	userBot4Flush(ctx, t, record)
	screens.Showed("laptop", parSignedRuns, parSignedHistory(ctx, t, record, dana.vault))
	screens.Says("laptop", parSignedRuns, prompt)
	closing.finish(ctx, t)
	qualification.complete()
}
