//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-10's probe: before the bench measures a model at a provider, a script of turns asks what a failing pair gets
// wrong whatever the model can do elsewhere. The probe runs here through a device's own router, the broker and two scripted
// providers of one model, a sitting signs what it came to, and a person's device holds the Harness to it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench/record"
)

const (
	userModel10ProbeThought = "The person wants the first box open."
	// the provider that drops the reasoning it is sent, and the other one of the same model
	userModel10Dropper = "engy"
	userModel10Keeper  = "saygm"
)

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
	// the run's cache salt is the system text's first line
	_, head, _ := strings.Cut(text(request.Messages[0].Content), "\n")
	switch {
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

// The world's two sellers of the weak model, each scripted by its own provider's answers.
func userModel10Sellers(t testing.TB, dropper, keeper *userModel10Probed) *directComputeExtension {
	return &directComputeExtension{
		provider: func(args *computetest.FakeInferenceProviderArgs) { args.Respond = dropper.respond },
		sellers: func(clock *directFixtureClock, signer *directFixtureSigner) []*directFixtureSeller {
			provider, err := computetest.NewFakeInferenceProvider(&computetest.FakeInferenceProviderArgs{
				Clock: clock, Seed: t.Name() + " " + userModel10Keeper, Host: "api." + userModel10Keeper + ".example", Respond: keeper.respond,
				Senders: []*computetest.FakeBtauthSigner{signer.key}, Models: []*computetest.FakeInferenceModel{{
					ModelId: userModel10Weak, ContextWindow: userModel10Window, MaxOutput: userModel10MaxOut,
					InputMicroUsdPerMillion: 1_000_000, OutputMicroUsdPerMillion: 1_000_000, ZeroRetention: true}},
			})
			if err != nil {
				t.Fatal(err)
			}
			return []*directFixtureSeller{{id: computeservice.ComputeProviderIdSaygm, provider: provider}}
		},
		adapters: func(*computetest.FakeInferenceProvider) (map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor, error) {
			adapter, err := computeservice.ComputeReceiptProviderForTest(computeservice.ComputeProviderIdSaygm)
			if err != nil {
				return nil, err
			}
			return map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor{computeservice.ComputeProviderIdSaygm: adapter}, nil
		},
	}
}

// The weak model's row at provider in a policy of its own, for a sitting to change.
func userModel10Sitting(t testing.TB, previous *sidecar.ComputePolicy) (*sidecar.ComputePolicyDirectLine, func(provider string) *sidecar.ComputePolicyDirectModel) {
	t.Helper()
	encoded, err := json.Marshal(previous.Direct)
	if err != nil {
		t.Fatal(err)
	}
	line := &sidecar.ComputePolicyDirectLine{}
	if err := json.Unmarshal(encoded, line); err != nil {
		t.Fatal(err)
	}
	return line, func(provider string) *sidecar.ComputePolicyDirectModel {
		t.Helper()
		for _, direct := range line.Providers {
			for _, model := range direct.Models {
				if direct.Slug == provider && model.Model == userModel10Weak {
					return model
				}
			}
		}
		t.Fatalf("the policy lists no %s at %s", userModel10Weak, provider)
		return nil
	}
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

// The run of a chat's agent on device.
func userModel10Run(t testing.TB, device *userPlanDevice, agent string) sidecar.Id {
	t.Helper()
	harness, err := device.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	agents := harness.Agents()
	index := slices.IndexFunc(agents, func(open sidecar.HarnessAgent) bool { return open.Id().String() == agent })
	if index < 0 {
		t.Fatalf("%s holds no agent %s", device.Name, agent)
	}
	return agents[index].Run().Id()
}

// The newest run of agent on device as its signed record holds it, read at the writer's last push to vault.
func userModel10Observe(t testing.TB, ctx context.Context, device *userPlanDevice, vault sidecar.Id, agent string) *record.Observation {
	t.Helper()
	runId := userModel10Run(t, device, agent)
	source, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, source); err != nil {
		t.Fatal(err)
	}
	reader, writer := source.Reader(), device.Sidecar().Identity().SidecarId
	if err := reader.Sync(ctx, vault); err != nil {
		t.Fatal(err)
	}
	streams, complete := reader.Streams(vault)
	if !complete {
		t.Fatalf("%s's vault did not sync", device.Name)
	}
	for _, stream := range streams {
		if stream.StreamSidecarId != writer || len(stream.Pushes) == 0 {
			continue
		}
		push := stream.Pushes[len(stream.Pushes)-1]
		last, found := reader.EntryOfLeaf(vault, push.Leaves[len(push.Leaves)-1].Leaf)
		if !found {
			break
		}
		observed, err := record.ReadAtCut(ctx, source, record.WriterCut{LogId: vault, RunId: runId, WriterSidecarId: writer, StreamRefId: stream.RefId,
			Last: record.EntryRef{EntryId: last.EntryId, Seq: last.Header.Header.GetSeq(), Version: push.Version, Leaf: last.Leaf}})
		if err != nil {
			t.Fatal(err)
		}
		if observed.HarnessVersion != userModel10Harness {
			t.Fatalf("the run's record names the release %q, want %q", observed.HarnessVersion, userModel10Harness)
		}
		return observed
	}
	t.Fatalf("%s's vault holds none of its pushes", device.Name)
	return nil
}

// The probe that comes before a bench run, and the router's answer to a failed one. One of the model's two providers drops
// the reasoning it is sent back: nothing is measured there, it keeps no measurement, and no Harness run goes there until a
// probe passes, while the other is measured, Dana's Harness runs on it, and her own call to the first goes on.
func TestE2eUserModel10Probe(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-10", 1, "default")
	closing := newUserModelClose(t, "MODEL-10", "the case counts what each provider was called for after each probe, bench run and chat", "the case reads in the run's record which release made it and what it chose")
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		dropper, keeper := &userModel10Probed{}, &userModel10Probed{}
		world := newExtendedDirectComputeWorld(t, ctx, ledger, &directFixtureClock{}, userModel10Sellers(t, dropper, keeper))
		serving := map[string]*computetest.FakeInferenceProvider{userModel10Dropper: world.provider, userModel10Keeper: world.sellers[0].provider}
		made := func() int { return len(world.provider.Calls()) + len(world.sellers[0].provider.Calls()) }
		unmeasured := func(*sidecar.ComputePolicyDirectModel) {}
		// the plans' policy lists engy alone, so the two sellers' comes after it
		plans := newUserPlanWorld(t, ctx, world)
		plans.closing = closing
		world.publishUserModel10(t, ctx, map[string]func(*sidecar.ComputePolicyDirectModel){
			userModel10Strong: unmeasured, userModel10Near: unmeasured,
			// a release before this one measured the weak model
			userModel10Weak: func(model *sidecar.ComputePolicyDirectModel) {
				model.HarnessStrength, model.Measured, model.MeasuredOn = sidecar.HarnessStrengthWeak, true, "2026-12-01"
			},
		})
		// a run's record names the release that made it, which a test build has none of
		plans.adjust = func(_ string, settings *sidecar.SidecarSettings) { settings.AppVersion = userModel10Harness }
		plans.route = func(args *sidecar.EnrolledDirectInferTestArgs) {
			half, err := sidecar.NewInferReceiptHalfForTest(userModel10Keeper, nil)
			if err != nil {
				t.Fatal(err)
			}
			args.Halves = map[string]sidecar.InferProviderHalf{userModel10Keeper: half}
		}
		dana, host := plans.enrollAlone(t, ctx, "dana-probed", 1, nil), plans.enrollAlone(t, ctx, "bench-host", 1, nil)
		laptop, bench := dana.devices[0], host.devices[0]
		terminal := laptop.terminal(t, ctx, executable)
		for device, cli := range map[*userPlanDevice]*userGatewayCli{laptop: terminal, bench: bench.terminal(t, ctx, executable)} {
			world.paidLot(ctx, device.Sidecar().Identity().NetworkId, directFixtureFunding)
			acknowledgeUserModel9(t, ctx, cli)
			acknowledgeUserPlanDisclosure(t, ctx, cli, "inference:"+userModel10Keeper)
		}
		app := laptop.app(t, ctx)
		name := func(provider string) string { return provider + "-" + userModel10Weak + "-off" }

		router, err := bench.Sidecar().InferRouter()
		if err != nil {
			t.Fatal(err)
		}
		_, row := userModel10Sitting(t, world.policy.Policy)
		clock := &directFixtureClock{}
		probe := func(provider, quantization string) *harnessbench.ProbeReport {
			t.Helper()
			settings := harnessbench.DefaultProbeSettings()
			settings.LongArgumentByteCount, settings.MaxOutputTokens, settings.TimingPromptTokens = 1024, userModel10MaxOut, []int64{2000}
			before := len(serving[provider].Calls())
			report, err := harnessbench.RunProbe(ctx, &harnessbench.ProbeArgs{Settings: settings, Clock: clock,
				Serving: harnessbench.ServingPin{Provider: provider, Quantization: quantization}, Model: userModel10Weak, ModelVersion: row(provider).ProviderModelId,
				Efforts: []sidecar.InferEffort{sidecar.InferEffortOff}, ContextWindow: userModel10Window, Transport: router.Infer})
			if err != nil {
				t.Fatalf("the probe at %s gave no verdict: %v", provider, err)
			}
			if calls := len(serving[provider].Calls()) - before; calls != report.TurnCount || calls < 15 || 25 < calls {
				t.Fatalf("a probe of %d turns made %d calls at %s", report.TurnCount, calls, provider)
			}
			return report
		}
		stage, err := harnessbench.StageTasks(harnessbench.StageArgs{Milestone: harnessbench.MilestoneM11, Billing: harnessbench.BillingMetered, EnclaveProfile: true})
		if err != nil {
			t.Fatal(err)
		}
		tasks := &userModel10Bench{stage: stage}
		measure := func(report *harnessbench.ProbeReport, provider, quantization string) (harnessbench.PairedComparison, error) {
			tasks.asked = nil
			pins := userModel10Pins(userModel10Weak, quantization)
			pins.Serving.Provider, pins.Model, pins.ModelVersion = provider, name(provider), row(provider).ProviderModelId
			return harnessbench.MeasureModel(ctx, report, pins, tasks.controls(), tasks.rounds(func(task, _ int, weak bool) bool { return !weak || task%3 != 0 }))
		}
		listing := func(provider string) *sidecar.InferModelsEntry {
			t.Helper()
			raw, err := app.Models().Catalog()
			if err != nil {
				t.Fatal(err)
			}
			listed := &sidecar.InferModelsListing{}
			if err := json.Unmarshal([]byte(raw), listed); err != nil {
				t.Fatal(err)
			}
			index := slices.IndexFunc(listed.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == name(provider) })
			if index < 0 {
				t.Fatalf("the app does not list %s: %s", name(provider), raw)
			}
			return listed.Entries[index]
		}
		// Measures a probed pair and puts what the bench decided on its row.
		decide := func(report *harnessbench.ProbeReport, provider string, changed *sidecar.ComputePolicyDirectModel) {
			t.Helper()
			comparison, err := measure(report, provider, report.Serving.Quantization)
			if err != nil {
				t.Fatal(err)
			}
			strength, measured := comparison.Selection(false)
			if strength != harnessbench.StrengthStrong || !measured {
				t.Fatalf("the model probed at %s: %s, measured %t", provider, strength, measured)
			}
			if err := record.ApplyDirectProbeReport(provider, changed, report); err != nil {
				t.Fatal(err)
			}
			changed.HarnessStrength, changed.Measured, changed.MeasuredOn = sidecar.HarnessStrength(comparison.Strength()), true, report.ProbedOn
		}
		requireMeasured := func(provider string) {
			t.Helper()
			if entry := listing(provider); !entry.Measured || entry.Probe == nil || entry.Probe.Refuses() || entry.HarnessSettings == nil ||
				entry.HarnessSettings.FirstTokenP95 == (sidecar.InferEffortTimings{}) {
				t.Fatalf("the app's model at %s after a passed probe: %+v with the probe %+v", provider, entry, entry.Probe)
			}
		}

		// Yesterday's probe: one provider drops the reasoning, and everything else comes back as asked at both.
		dropper.dropsReasoning.Store(true)
		clock.Advance(-24 * time.Hour)
		failed, kept := probe(userModel10Dropper, "fp8"), probe(userModel10Keeper, "fp8")
		if failed.Passed() || len(failed.Failures) != 1 || failed.Failures[0].Check != sidecar.HarnessProbeReasoning || failed.Reasoning != harnessbench.ProbeReasoningDropped {
			t.Fatalf("the probe of a provider that drops reasoning: %+v", failed)
		}
		if !kept.Passed() || kept.Reasoning != harnessbench.ProbeReasoningAccepted {
			t.Fatalf("the probe of the provider that passes reasoning on: %+v", kept)
		}
		if _, err := measure(failed, userModel10Dropper, "fp8"); !errors.Is(err, harnessbench.ErrProbeRequired) || len(tasks.asked) != 0 {
			t.Fatalf("the bench measured a model that failed its probe: %v after %v", err, tasks.asked)
		}
		// a pass at one provider says nothing of the other
		if _, err := measure(kept, userModel10Dropper, "fp8"); !errors.Is(err, harnessbench.ErrProbeRequired) || len(tasks.asked) != 0 {
			t.Fatalf("the bench measured one provider on the other's probe: %v after %v", err, tasks.asked)
		}

		// A sitting signs both, and the failure takes the old measurement with it. A release signs one only where its readers take it.
		line, changed := userModel10Sitting(t, world.policy.Policy)
		if err := record.ApplyDirectProbeReport(userModel10Dropper, changed(userModel10Dropper), failed); err != nil {
			t.Fatal(err)
		}
		decide(kept, userModel10Keeper, changed(userModel10Keeper))
		changes := &sidecar.ComputePolicyBuildArgs{Previous: world.policy.Policy, Changes: &sidecar.ComputePolicyChangeSet{Direct: line}}
		// a release may hold probes back; ours signs them
		holding := sidecar.DefaultComputePolicyBuildSettings()
		holding.HarnessProbeSignable = false
		if _, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Settings: holding, Clock: world.clock}).Build(changes); err == nil || !strings.Contains(err.Error(), "HarnessProbeSignable") {
			t.Fatalf("a release that holds probes back signed one: %v", err)
		}
		if _, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Clock: world.clock}).Build(changes); err != nil {
			t.Fatalf("our release signs no probe: %v", err)
		}
		plans.publishUserModel10Sitting(t, ctx, line)
		if entry := listing(userModel10Dropper); entry.Measured || !entry.Probe.Refuses() || entry.Unavailable != "" {
			t.Fatalf("the app's model after a failed probe: %+v with the probe %+v", entry, entry.Probe)
		}
		requireMeasured(userModel10Keeper)
		if listed := terminal.planRun(t, ctx, "models", "--provider="+userModel10Dropper); !strings.Contains(listed, "no harness runs: ") || !strings.Contains(listed, failed.ProbedOn) {
			t.Fatalf("ur models does not say that the model failed its probe:\n%s", listed)
		}
		if listed := terminal.planRun(t, ctx, "models", "--provider="+userModel10Keeper); strings.Contains(listed, "no harness runs: ") {
			t.Fatalf("ur models says that the model failed where it passed:\n%s", listed)
		}
		raw, err := app.Models().Picker(string(sidecar.PickerChat), true)
		if err != nil {
			t.Fatal(err)
		}
		picker := &sidecar.InferPicker{}
		if err := json.Unmarshal([]byte(raw), picker); err != nil {
			t.Fatal(err)
		}
		if row := picker.Entry(name(userModel10Dropper)); row == nil || row.Disabled != "Failed the Harness probe on "+failed.ProbedOn {
			t.Fatalf("the picker's row for the model that failed: %+v", row)
		}
		if row := picker.Entry(name(userModel10Keeper)); row == nil || row.Disabled != "" {
			t.Fatalf("the picker's row for the model that passed: %+v", row)
		}
		qualification.at(t, ctx, plans, 0, laptop)

		// The bench host's own run at the provider that passed is counted from its record, beside that probe and no other: a
		// call of a tool it has not, one without its argument, and one read twice over. A file under another name than path
		// would be no wrong call: the Harness reads it as the path (CO-252, DESIGN-COMPUTE 31.5).
		counting := newUserPlanChat(t, ctx, bench.app(t, ctx), bench, "bench-run", name(userModel10Keeper))
		if err := os.WriteFile(filepath.Join(counting.workspace(t), "jars.txt"), []byte("three jars\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, call := range []*computetest.ScriptedToolCall{{Name: "count_jars", Arguments: `{}`}, {Name: "read", Arguments: `{}`},
			{Name: "read", Arguments: `{"path":"jars.txt"}`}, {Name: "read", Arguments: `{"path":"jars.txt"}`}} {
			world.sellers[0].provider.Script(&computetest.FakeInferenceTurn{ToolCalls: []*computetest.ScriptedToolCall{call},
				Usage: &computetest.FakeInferenceUsage{InputTokens: 70, OutputTokens: 20}})
		}
		world.sellers[0].provider.Script(directFixtureTurn())
		if err := counting.exchange(ctx, "Count the jars.", directFixtureAnswer); err != nil {
			t.Fatal(err)
		}
		observed := userModel10Observe(t, ctx, bench, host.vault, counting.id)
		rates, err := record.ReportCalls(kept, []record.CallRun{{Observation: observed, Checker: harnessbench.CheckerFail}})
		if err != nil {
			t.Fatal(err)
		}
		if want := (record.CallCounts{Calls: 4, WellFormed: 2, Lacked: 1, LongestIdentical: 2}); rates.Serving != kept.Serving || rates.Counts != want ||
			rates.Reasoning != harnessbench.ProbeReasoningAccepted || rates.Runs != 1 || rates.UnreadRuns != 0 || rates.NoResultRuns != 0 || rates.RefutedClaims != 1 {
			t.Fatalf("the bench counts its run as %+v, want %+v and one claim the checker refutes, of the calls %+v at the nodes %+v", rates, want, observed.ToolAttempts, observed.Nodes)
		}
		if _, err := record.ReportCalls(failed, nil); !errors.Is(err, harnessbench.ErrProbeRequired) {
			t.Fatalf("a pair that failed its probe has call rates: %v", err)
		}

		// Dana's Harness does not run at the provider that failed, and no provider hears of the run. At the other it does,
		// and the one call she asks for herself goes on at both.
		before := made()
		if said := newUserPlanChat(t, ctx, app, laptop, "probed-chat", name(userModel10Dropper)).refused(t, ctx, "Count the jars."); !strings.Contains(said, failed.ProbedOn) || !strings.Contains(said, "probe") {
			t.Fatalf("the refused run says %q", said)
		}
		if calls := made() - before; calls != 0 {
			t.Fatalf("the refused run made %d calls", calls)
		}
		dropped := len(world.provider.Calls())
		if err := newUserPlanChat(t, ctx, app, laptop, "kept-chat", name(userModel10Keeper)).exchange(ctx, "Count the jars.", directFixtureAnswer); err != nil {
			t.Fatal(err)
		}
		if calls := len(world.provider.Calls()) - dropped; calls != 0 {
			t.Fatalf("a run at %s made %d calls at %s", userModel10Keeper, calls, userModel10Dropper)
		}
		if answer := terminal.planRun(t, ctx, "infer", "--model="+name(userModel10Dropper), "Is the shop open?"); strings.TrimSpace(answer) != directFixtureAnswer {
			t.Fatalf("Dana's own call to the model answered %q", answer)
		}
		// Only a probe lifts the failure.
		line, changed = userModel10Sitting(t, world.policy.Policy)
		changed(userModel10Dropper).Probe = nil
		settings := sidecar.DefaultComputePolicyBuildSettings()
		settings.HarnessProbeSignable = true
		if _, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Settings: settings, Clock: world.clock}).Build(&sidecar.ComputePolicyBuildArgs{
			Previous: world.policy.Policy, Changes: &sidecar.ComputePolicyChangeSet{Direct: line}}); err == nil {
			t.Fatal("a sitting dropped a failed probe without a new one")
		}

		// The provider passes reasoning on now. Today's probe passes, the bench measures the model there, and Dana's runs work.
		dropper.dropsReasoning.Store(false)
		clock.Advance(24 * time.Hour)
		passed := probe(userModel10Dropper, "fp8")
		if !passed.Passed() || passed.Reasoning != harnessbench.ProbeReasoningAccepted {
			t.Fatalf("the probe of the repaired provider: %+v", passed)
		}
		line, changed = userModel10Sitting(t, world.policy.Policy)
		decide(passed, userModel10Dropper, changed(userModel10Dropper))
		plans.publishUserModel10Sitting(t, ctx, line)
		requireMeasured(userModel10Dropper)
		requireMeasured(userModel10Keeper)
		if listed := terminal.planRun(t, ctx, "models", "--provider="+userModel10Dropper); strings.Contains(listed, "no harness runs: ") {
			t.Fatalf("ur models still says that the model failed:\n%s", listed)
		}
		if err := newUserPlanChat(t, ctx, app, laptop, "passed-chat", name(userModel10Dropper)).exchange(ctx, "Count the jars.", directFixtureAnswer); err != nil {
			t.Fatal(err)
		}

		// A day later the provider serves another quantization. It is probed again before it is measured again, no sitting signs
		// the new probe beside what was measured before it, and the measured serving is what Dana's app lists.
		clock.Advance(24 * time.Hour)
		if _, err := measure(passed, userModel10Dropper, "int4"); !errors.Is(err, harnessbench.ErrProbeRequired) || len(tasks.asked) != 0 {
			t.Fatalf("the bench measured a serving nobody probed: %v after %v", err, tasks.asked)
		}
		requantized := probe(userModel10Dropper, "int4")
		line, changed = userModel10Sitting(t, world.policy.Policy)
		changed(userModel10Dropper).Probe = requantized.Signed()
		if _, err := sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Settings: settings, Clock: world.clock}).Build(&sidecar.ComputePolicyBuildArgs{
			Previous: world.policy.Policy, Changes: &sidecar.ComputePolicyChangeSet{Direct: line}}); err == nil || !strings.Contains(err.Error(), "served another way") {
			t.Fatalf("a sitting kept what was measured of the serving before: %v", err)
		}
		line, changed = userModel10Sitting(t, world.policy.Policy)
		decide(requantized, userModel10Dropper, changed(userModel10Dropper))
		plans.publishUserModel10Sitting(t, ctx, line)
		requireMeasured(userModel10Dropper)
		if entry := listing(userModel10Dropper); entry.Probe.Quantization != "int4" || entry.MeasuredOn != requantized.ProbedOn || entry.HarnessSettings.MeasuredOn != requantized.ProbedOn {
			t.Fatalf("the app's model served another way: %+v with the probe %+v", entry, entry.Probe)
		}

		// No call but the probe's carries an answer's reasoning back.
		for provider, fake := range serving {
			for index, call := range fake.Calls() {
				if strings.Contains(string(call.Body), "reasoning_content") && !strings.Contains(string(call.Body), userModel10ProbeThought) {
					t.Fatalf("call %d at %s, none of the probe's, sends reasoning back", index+1, provider)
				}
			}
		}
		plans.finishClose(ctx, t, map[[2]string][]string{{laptop.Name, userModelTerminalView}: {"no harness runs: ", failed.ProbedOn}, {laptop.Name, userModelChatView}: {directFixtureAnswer}, {bench.Name, userModelChatView}: {directFixtureAnswer}})
		qualification.complete()
	})
}
