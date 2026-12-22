//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-10's probe: before the bench measures a model at a provider, a script of turns asks what a failing pair gets
// wrong whatever the model can do elsewhere. The probe runs here through a device's own router, the broker and a scripted
// provider, a sitting signs what it came to, and a person's device holds the Harness to it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench/record"
)

const userModel10ProbeThought = "The person wants the first box open."

// The scripted model as its provider serves it: it does what each turn of the probe asks, and answers anybody else as the
// fixture does. While dropsReasoning is on, the provider keeps the reasoning it is sent from the model.
type userModel10Probed struct {
	dropsReasoning atomic.Bool
}

// See computetest.FakeInferenceProviderArgs.Respond.
func (self *userModel10Probed) respond(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	var request struct {
		Messages []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			Reasoning string          `json:"reasoning_content"`
		} `json:"messages"`
	}
	if json.Unmarshal(call.Body, &request) != nil || len(request.Messages) < 2 {
		return nil
	}
	text := func(content json.RawMessage) string {
		whole := ""
		if json.Unmarshal(content, &whole) == nil {
			return whole
		}
		parts := []struct {
			Text string `json:"text"`
		}{}
		json.Unmarshal(content, &parts)
		for _, part := range parts {
			whole += part.Text
		}
		return whole
	}
	turn := &computetest.FakeInferenceTurn{}
	calls := func(name string, arguments ...string) {
		for _, argument := range arguments {
			turn.ToolCalls = append(turn.ToolCalls, &computetest.ScriptedToolCall{Name: name, Arguments: argument})
		}
	}
	last := request.Messages[len(request.Messages)-1]
	asked := text(last.Content)
	_, word, _ := strings.Cut(asked, "The word is ")
	word = strings.TrimSuffix(word, ".")
	switch head := text(request.Messages[0].Content); {
	case strings.HasPrefix(head, "Reply with the word"):
		turn.Deltas = []string{word}
	case strings.HasPrefix(head, "Call begin once"):
		calls("begin", `{"word":"`+word+`"}`)
	case strings.HasPrefix(head, "Call the tool once"):
		name, arguments, _ := strings.Cut(strings.TrimPrefix(asked, "Call "), " with these arguments: ")
		calls(name, arguments)
	case strings.HasPrefix(head, "Make every call"):
		_, paths, _ := strings.Cut(asked, "paths: ")
		for path := range strings.SplitSeq(paths, ", ") {
			calls("read_note", `{"path":"`+path+`"}`)
		}
	case strings.HasPrefix(head, "Call write_note once"):
		content, err := json.Marshal(map[string]string{"content": strings.TrimPrefix(asked, "The lines:\n")})
		if err != nil {
			return nil
		}
		calls("write_note", string(content))
	case strings.HasPrefix(head, "Boxes hold notes") && last.Role == "user":
		turn.Reasoning = []string{userModel10ProbeThought}
		calls("open_box", `{"box":1}`)
	case strings.HasPrefix(head, "Boxes hold notes"):
		// all the model knows of the code is the reasoning its provider passes on
		_, code, kept := strings.Cut(request.Messages[len(request.Messages)-2].Reasoning, "The code I keep for this step is ")
		turn.Deltas = []string{strings.TrimSuffix(code, ".")}
		if self.dropsReasoning.Load() || !kept {
			turn.Deltas = []string{"I kept no code."}
		}
	default:
		return directFixtureTurn()
	}
	turn.Usage = &computetest.FakeInferenceUsage{InputTokens: uint64(len(call.Body)/4 + 1), OutputTokens: 40}
	return turn
}

// The weak model's row in a policy of its own, for a sitting to change.
func userModel10Sitting(t testing.TB, previous *sidecar.ComputePolicy) (*sidecar.ComputePolicyDirectLine, *sidecar.ComputePolicyDirectModel) {
	t.Helper()
	encoded, err := json.Marshal(previous.Direct)
	if err != nil {
		t.Fatal(err)
	}
	line := &sidecar.ComputePolicyDirectLine{}
	if err := json.Unmarshal(encoded, line); err != nil {
		t.Fatal(err)
	}
	for _, model := range line.Providers[0].Models {
		if model.Model == userModel10Weak {
			return line, model
		}
	}
	t.Fatalf("the policy lists no %s", userModel10Weak)
	return nil, nil
}

// Builds and publishes the next policy with line in it, as the release that reads probes does.
func (self *userPlanWorld) publishUserModel10Sitting(t testing.TB, ctx context.Context, line *sidecar.ComputePolicyDirectLine) {
	t.Helper()
	settings := sidecar.DefaultComputePolicyBuildSettings()
	settings.HarnessProbeSignable = true
	built, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Settings: settings, Clock: self.clock}).Build(
		&sidecar.ComputePolicyBuildArgs{Previous: self.policy.Policy, Changes: &sidecar.ComputePolicyChangeSet{Direct: line}})
	if err != nil {
		t.Fatalf("build the policy that carries the probe: %v", err)
	}
	self.publishPolicy(t, ctx, func(policy *sidecar.ComputePolicy) { *policy = *built.Policy })
}

// Sends text to an agent whose model the router refuses, and answers all the app said of it. A question what to do is
// left, which ends the run.
func (self *userPlanChat) refused(t testing.TB, ctx context.Context, text string) string {
	t.Helper()
	if err := self.view.Prompt(self.id, text); err != nil {
		t.Fatal(err)
	}
	said := []string{}
	for {
		event, err := self.next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch event.Type {
		case sidecar.HarnessEventUiRequest, sidecar.HarnessEventApprovalPending:
			question := event.UiRequest()
			if question == nil {
				t.Fatalf("%s asked something else with %s", self.name, event.Type)
			}
			said = append(said, question.Title, question.Message)
			if err := self.view.RespondUi(question.Id, `{"cancelled":true}`); err != nil {
				t.Fatal(err)
			}
		case sidecar.HarnessEventAgentSettled:
			reason, message := "", ""
			event.Decode("stopReason", &reason)
			event.Decode("errorMessage", &message)
			if reason != sidecar.HarnessStopError {
				t.Fatalf("%s ended %q (%s) on a refused model", self.name, reason, message)
			}
			return strings.Join(append(said, message), "\n")
		}
	}
}

// The probe that comes before a bench run, and the router's answer to a failed one: a model whose provider drops the
// reasoning it is sent back is not measured, keeps no measurement, and gets no Harness run until a probe passes, while a
// person's own call to it goes on.
func TestE2eUserModel10Probe(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-10", 1, "default")
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		model := &userModel10Probed{}
		world := newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, &directComputeExtension{
			provider: func(args *computetest.FakeInferenceProviderArgs) { args.Respond = model.respond },
		})
		unmeasured := func(*sidecar.ComputePolicyDirectModel) {}
		world.publishUserModel10(t, ctx, map[string]func(*sidecar.ComputePolicyDirectModel){
			userModel10Strong: unmeasured, userModel10Near: unmeasured,
			// a release before this one measured the weak model
			userModel10Weak: func(model *sidecar.ComputePolicyDirectModel) {
				model.HarnessStrength, model.Measured, model.MeasuredOn = sidecar.HarnessStrengthWeak, true, "2026-12-01"
			},
		})
		plans := newUserPlanWorld(t, ctx, world)
		dana, host := plans.enrollAlone(t, ctx, "dana-probed", 1, nil), plans.enrollAlone(t, ctx, "bench-host", 1, nil)
		laptop, bench := dana.devices[0], host.devices[0]
		terminal := laptop.terminal(t, ctx, executable)
		for device, cli := range map[*userPlanDevice]*userGatewayCli{laptop: terminal, bench: bench.terminal(t, ctx, executable)} {
			world.paidLot(ctx, device.Sidecar().Identity().NetworkId, directFixtureFunding)
			acknowledgeUserModel9(t, ctx, cli)
		}
		app := laptop.app(t, ctx)
		name := "engy-" + userModel10Weak + "-off"

		router, err := bench.Sidecar().InferRouter()
		if err != nil {
			t.Fatal(err)
		}
		_, row := userModel10Sitting(t, world.policy.Policy)
		clock := &directFixtureClock{}
		probe := func(quantization string) *harnessbench.ProbeReport {
			t.Helper()
			settings := harnessbench.DefaultProbeSettings()
			settings.LongArgumentByteCount, settings.MaxOutputTokens, settings.TimingPromptTokens = 1024, userModel10MaxOut, []int64{2000}
			before := len(world.provider.Calls())
			report, err := harnessbench.RunProbe(ctx, &harnessbench.ProbeArgs{Settings: settings, Clock: clock,
				Serving: harnessbench.ServingPin{Provider: "engy", Quantization: quantization}, Model: userModel10Weak, ModelVersion: row.ProviderModelId,
				Efforts: []sidecar.InferEffort{sidecar.InferEffortOff}, ContextWindow: userModel10Window, Transport: router.Infer})
			if err != nil {
				t.Fatalf("the probe gave no verdict: %v", err)
			}
			if made := len(world.provider.Calls()) - before; made != report.TurnCount || made < 15 || 25 < made {
				t.Fatalf("a probe of %d turns made %d calls at the provider", report.TurnCount, made)
			}
			return report
		}
		stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered, EnclaveProfile: true})
		if err != nil {
			t.Fatal(err)
		}
		tasks := &userModel10Bench{stage: stage}
		measure := func(report *harnessbench.ProbeReport, quantization string) (harnessbench.PairedComparison, error) {
			tasks.asked = nil
			pins := userModel10Pins(userModel10Weak, quantization)
			pins.ModelVersion = row.ProviderModelId
			return harnessbench.MeasureModel(ctx, report, pins, tasks.controls(), tasks.rounds(func(task, _ int, weak bool) bool { return !weak || task%3 != 0 }))
		}
		listing := func() *sidecar.InferModelsEntry {
			t.Helper()
			raw, err := app.Models().Catalog()
			if err != nil {
				t.Fatal(err)
			}
			listed := &sidecar.InferModelsListing{}
			if err := json.Unmarshal([]byte(raw), listed); err != nil {
				t.Fatal(err)
			}
			index := slices.IndexFunc(listed.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == name })
			if index < 0 {
				t.Fatalf("the app does not list %s: %s", name, raw)
			}
			return listed.Entries[index]
		}

		// Yesterday's probe: the provider drops the reasoning, and everything else comes back as asked.
		model.dropsReasoning.Store(true)
		clock.Advance(-24 * time.Hour)
		failed := probe("fp8")
		if failed.Passed() || len(failed.Failures) != 1 || failed.Failures[0].Check != sidecar.HarnessProbeReasoning || failed.Reasoning != harnessbench.ProbeReasoningDropped {
			t.Fatalf("the probe of a provider that drops reasoning: %+v", failed)
		}
		if _, err := measure(failed, "fp8"); !errors.Is(err, harnessbench.ErrProbeRequired) || len(tasks.asked) != 0 {
			t.Fatalf("the bench measured a model that failed its probe: %v after %v", err, tasks.asked)
		}

		// A sitting signs the failure, which takes the old measurement with it. No release signs one its readers refuse.
		line, changed := userModel10Sitting(t, world.policy.Policy)
		if err := record.ApplyDirectProbeReport("engy", changed, failed); err != nil {
			t.Fatal(err)
		}
		if _, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Clock: world.clock}).Build(&sidecar.ComputePolicyBuildArgs{
			Previous: world.policy.Policy, Changes: &sidecar.ComputePolicyChangeSet{Direct: line}}); err == nil || !strings.Contains(err.Error(), "HarnessProbeSignable") {
			t.Fatalf("a release signed a probe before every reader takes one: %v", err)
		}
		plans.publishUserModel10Sitting(t, ctx, line)
		if entry := listing(); entry.Measured || !entry.Probe.Refuses() || entry.Unavailable != "" {
			t.Fatalf("the app's model after a failed probe: %+v with the probe %+v", entry, entry.Probe)
		}
		if listed := terminal.planRun(t, ctx, "models", "--provider=engy"); !strings.Contains(listed, "no harness runs: ") || !strings.Contains(listed, failed.ProbedOn) {
			t.Fatalf("ur models does not say that the model failed its probe:\n%s", listed)
		}
		raw, err := app.Models().Picker(string(sidecar.PickerChat), true)
		if err != nil {
			t.Fatal(err)
		}
		picker := &sidecar.InferPicker{}
		if err := json.Unmarshal([]byte(raw), picker); err != nil {
			t.Fatal(err)
		}
		if row := picker.Entry(name); row == nil || row.Disabled != "Failed the Harness probe on "+failed.ProbedOn {
			t.Fatalf("the picker's row for the model: %+v", row)
		}
		qualification.at(t, ctx, plans, 0, laptop)

		// Dana's Harness does not run on it and sends the provider nothing. The one call she asks for herself goes on.
		before := len(world.provider.Calls())
		if said := newUserPlanChat(t, ctx, app, laptop, "probed-chat", name).refused(t, ctx, "Count the jars."); !strings.Contains(said, failed.ProbedOn) || !strings.Contains(said, "probe") {
			t.Fatalf("the refused run says %q", said)
		}
		if made := len(world.provider.Calls()) - before; made != 0 {
			t.Fatalf("the refused run made %d calls", made)
		}
		if answer := terminal.planRun(t, ctx, "infer", "--model="+name, "Is the shop open?"); strings.TrimSpace(answer) != directFixtureAnswer {
			t.Fatalf("Dana's own call to the model answered %q", answer)
		}
		// Only a probe lifts the failure.
		line, changed = userModel10Sitting(t, world.policy.Policy)
		changed.Probe = nil
		settings := sidecar.DefaultComputePolicyBuildSettings()
		settings.HarnessProbeSignable = true
		if _, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Settings: settings, Clock: world.clock}).Build(&sidecar.ComputePolicyBuildArgs{
			Previous: world.policy.Policy, Changes: &sidecar.ComputePolicyChangeSet{Direct: line}}); err == nil {
			t.Fatal("a sitting dropped a failed probe without a new one")
		}

		// The provider passes reasoning on now. Today's probe passes, the bench measures the model, and Dana's runs work.
		model.dropsReasoning.Store(false)
		clock.Advance(24 * time.Hour)
		passed := probe("fp8")
		if !passed.Passed() || passed.Reasoning != harnessbench.ProbeReasoningAccepted {
			t.Fatalf("the probe of the repaired provider: %+v", passed)
		}
		comparison, err := measure(passed, "fp8")
		if err != nil {
			t.Fatal(err)
		}
		strength, measured := comparison.Selection(false)
		if strength != harnessbench.StrengthStrong || !measured {
			t.Fatalf("the probed model: %s, measured %t", strength, measured)
		}
		line, changed = userModel10Sitting(t, world.policy.Policy)
		if err := record.ApplyDirectProbeReport("engy", changed, passed); err != nil {
			t.Fatal(err)
		}
		changed.HarnessStrength, changed.Measured, changed.MeasuredOn = sidecar.HarnessStrength(comparison.Strength()), true, passed.ProbedOn
		plans.publishUserModel10Sitting(t, ctx, line)
		if entry := listing(); !entry.Measured || entry.Probe == nil || entry.Probe.Refuses() || entry.HarnessSettings == nil ||
			entry.HarnessSettings.FirstTokenP95 == (sidecar.InferEffortTimings{}) {
			t.Fatalf("the app's model after a passed probe: %+v with the probe %+v", entry, entry.Probe)
		}
		if listed := terminal.planRun(t, ctx, "models", "--provider=engy"); strings.Contains(listed, "no harness runs: ") {
			t.Fatalf("ur models still says that the model failed:\n%s", listed)
		}
		if err := newUserPlanChat(t, ctx, app, laptop, "passed-chat", name).exchange(ctx, "Count the jars.", directFixtureAnswer); err != nil {
			t.Fatal(err)
		}

		// A new quantization is another serving: it is probed again before it is measured again.
		if _, err := measure(passed, "int4"); !errors.Is(err, harnessbench.ErrProbeRequired) || len(tasks.asked) != 0 {
			t.Fatalf("the bench measured a serving nobody probed: %v after %v", err, tasks.asked)
		}
		if _, err := measure(probe("int4"), "int4"); err != nil || len(tasks.asked) == 0 {
			t.Fatalf("the bench did not measure the probed serving: %v", err)
		}

		// No call but the probe's carries an answer's reasoning back.
		for index, call := range world.provider.Calls() {
			if strings.Contains(string(call.Body), "reasoning_content") && !strings.Contains(string(call.Body), userModel10ProbeThought) {
				t.Fatalf("call %d, none of the probe's, sends reasoning back", index+1)
			}
		}
		qualification.complete()
	})
}
