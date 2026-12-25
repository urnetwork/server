//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-17's priced leg: the signed policy turns step reviews on for the cheap model, and each consult of its default mentor
// is charged on the meter's mentor line.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The priced leg's mentor, and what one call of the worker and of the mentor costs, in nano-USD.
const (
	par17PaidMentor       = "chutes-mentor-off"
	par17WorkerCharge     = 3_000_000
	par17MentorCharge     = 40_000_000
	par17PaidMentorAnswer = "PASS"
)

// Models of one signed TEE provider that answer from a script behind the provider's verified evidence.
type parTeeModels struct {
	clock sidecar.Clock
	model sidecar.InferLocalEngine
	// The time each call takes to its first token, on the host's clock.
	firstToken time.Duration
}

// Each call goes out under the policy the router verified, naming the called model's own evidence.
func (self *parTeeModels) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	provider := call.Policy.Provider(call.Entry.Provider)
	if provider == nil || len(provider.Profiles) != 1 || provider.ProviderModelId(call.Entry.Model) == "" || call.Policy.ProfileRevoked(provider.Profiles[0].Id) {
		return errors.New("the call's model has no profile in the verified policy")
	}
	profile, evidence, key := provider.Profiles[0], sha256.Sum256([]byte(userTeeEvidence)), sha256.Sum256([]byte(userTeeKeyLabel))
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventStart})
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventAttestation, Attest: &protocol.AttestationResult{
		Provider: provider.Id, Label: string(provider.Label), Scheme: userTeeScheme, Cpu: profile.Cpu,
		ProfileId: profile.Id, ProfileReview: profile.Review, PolicyVersion: call.Policy.Version, EvidenceSha256: evidence[:],
		KeySha256: key[:], InstanceId: userTeeInstance, VerifiedMillis: self.clock.Now().UnixMilli(), Verifier: "fixture",
		ProviderModelId: provider.ProviderModelId(call.Entry.Model),
	}})
	if err := par16Take(ctx, self.firstToken); err != nil {
		return err
	}
	return self.model.Generate(ctx, call, emit)
}

// Signs a policy whose one TEE provider serves models, each entry beside the fixture's own first model, which change may
// set. The devices of the world enroll on it afterward.
func parSignTeePolicy(t testing.TB, world *directComputeWorld, version uint64, change func(first *sidecar.ComputePolicyModel) []*sidecar.ComputePolicyModel) *computetest.FakeSignedPolicy {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(version)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	provider := policy.Provider(userTeeProvider)
	if provider == nil || len(provider.Models) != 1 {
		t.Fatal("the fixture policy lost its TEE model")
	}
	provider.Models = append(provider.Models, change(provider.Models[0])...)
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	world.policy = signed
	world.tickets.Publish(signed)
	parFollowPolicy(world)
	return signed
}

// Has the broker read the world's policy from its next start on: publishUserPolicyTeeListing holds it to the one of its
// time, under which it lists none of a later policy's models.
func parFollowPolicy(world *directComputeWorld) {
	world.edits = append(world.edits, func(_ *sidecar.ServiceHost, deps *computeservice.ComputeEngineDeps, _ *computeservice.ComputeEngineTestDeps) {
		deps.Policy = world.brokerPolicy
	})
}

// Lists the signed policy's added models in the broker's catalog at price nano-USD a million tokens, each way.
func parPublishTeeModels(t testing.TB, ctx context.Context, world *directComputeWorld, prices map[string]int64) {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the fixture catalog: %v", err)
	}
	version := versions[0]
	provider := world.policy.Policy.Provider(userTeeProvider)
	for name, price := range prices {
		id := provider.ProviderModelId(name)
		if id == "" {
			t.Fatalf("the signed policy does not list %s", name)
		}
		row := &protocol.InferCatalogModel{Provider: provider.Id, Model: name, ProviderModelId: id}
		listed := false
		for _, model := range version.Answer.Models {
			if model.Provider == provider.Id && model.Model == name {
				row, listed = model, true
			}
		}
		row.Kind, row.Label = protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE, string(provider.Label)
		row.ServingCodeUnmeasured = provider.Label == sidecar.ComputeLabelAp
		row.Efforts, row.DefaultEffort = []string{"off"}, "off"
		row.ContextWindow, row.MaxOutput, row.Tools, row.Modalities = 65536, 4096, true, []string{"text"}
		row.InputNanoUsdPerMillion, row.OutputNanoUsdPerMillion = price, price
		if !listed {
			version.Answer.Models = append(version.Answer.Models, row)
		}
	}
	version.Version++
	version.PublishedTime = world.clock.Now()
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
}

// Enrolls a funded laptop on the signed policy, its TEE models answered by path.
func parPaidLaptop(t testing.TB, ctx context.Context, world *directComputeWorld, name string, path sidecar.InferRemotePath) *directComputeCaller {
	t.Helper()
	caller := world.addCallersWithFunding(ctx, name, 1, 0)[0]
	core := caller.device.Sidecar()
	infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: caller.policyDevice.Gate, PolicyStore: caller.policyDevice.Store,
		BrokerHttp: world.apiClient(), Egress: caller.egress, ProviderRoots: world.provider.RootCAs(),
		Marks: directFixtureMarks{device: core}, TeePath: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := infer.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	return caller
}

// Sam pairs the stronger model as the default for cheaper ones. The policy turns step reviews on for the worker, so its
// two finished steps and its delivery are three consults, each charged on the mentor line.
func runPar17Charges(t *testing.T, stock *parDeskStock) {
	t.Helper()
	closing := openParClose(t, "PAR-17", "the case holds the run's meter and its mentor line to the nano-USD", "TestE2eUserPar17 reads a mentored run's signed record")
	executable := parDeskExecutable(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		installBotHiringTee(t, ctx, world)
		signed := parSignTeePolicy(t, world, 1, func(first *sidecar.ComputePolicyModel) []*sidecar.ComputePolicyModel {
			first.HarnessSettings = &sidecar.HarnessModelSettings{MeasuredOn: "2026-11-20", StepReviews: sidecar.HarnessSwitchOn}
			return []*sidecar.ComputePolicyModel{{Model: "mentor", Family: "synthetic-mentor", ProviderModelId: sidecar.NewId().String()}}
		})
		parPublishTeeModels(t, ctx, world, map[string]int64{"testmodel": 1_000_000_000, "mentor": 5_000_000_000})
		const answer = "The week is planned."
		prompt := "Plan the week. " + closing.currentCapture().CanaryText("PAR-17 private prompt")
		paid := func(turn *computetest.ScriptedTurn, charge uint64) *computetest.ScriptedTurn {
			turn.Usage.ChargeNanoUsd = charge
			return turn
		}
		consult := func() *computetest.ScriptedTurn {
			return paid(parDeskText(&computetest.ScriptedMatch{Model: par17PaidMentor}, par17PaidMentorAnswer), par17MentorCharge)
		}
		reviews := []*computetest.ScriptedStall{computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)}
		first, second := consult(), consult()
		first.Stall, second.Stall = reviews[0], reviews[1]
		next := []*computetest.ScriptedStall{computetest.NewScriptedStall(0), computetest.NewScriptedStall(0)}
		workerAfter := func(id string) *computetest.ScriptedMatch {
			return &computetest.ScriptedMatch{Model: userPolicyTee, ToolCallId: id}
		}
		beside := paid(parDeskCalls(workerAfter("plan-1"), par17Plan(t, 2)), par17WorkerCharge)
		beside.Stall = next[0]
		last := paid(parDeskText(workerAfter("plan-2"), answer), par17WorkerCharge)
		last.Stall = next[1]
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{
			paid(parDeskCalls(&computetest.ScriptedMatch{Model: userPolicyTee, UserText: prompt}, par17Plan(t, 0)), par17WorkerCharge),
			paid(parDeskCalls(workerAfter("plan-0"), par17Plan(t, 1)), par17WorkerCharge),
			beside, last, first, second, consult(),
		}})
		if err != nil {
			t.Fatal(err)
		}
		parDeskExplain(t, model)
		sam := parPaidLaptop(t, ctx, world, "sam-paid", &parTeeModels{clock: world.clock, model: model})
		if held, err := sam.policyDevice.Gate.PolicyCurrent(); err != nil || !bytes.Equal(signed.Document, held.Document()) {
			t.Fatalf("the laptop did not take the signed test policy: %v", err)
		}
		// a run takes its session's claim in the member's own vault before it starts
		prepareUserBotFileRecord(ctx, t, sam.device.Sidecar())
		desk := newParDesk(t, ctx, executable, sam.device.Sidecar())
		desk.cli.confirm(t, ctx, "Send the run transcript to", "harness", "mentor", par17PaidMentor, "--default")
		agent, workspace := desk.agent(t, map[string]any{"name": "sam-paid", "model": userPolicyTee, "tools": []string{sidecar.AgentToolWorkPlan}})
		events, closeEvents := desk.watch(t, ctx, agent)
		defer closeEvents()
		if err := desk.view.Prompt(agent.Id().String(), prompt); err != nil {
			t.Fatal(err)
		}
		for index := range reviews {
			parDeskAwait(t, ctx, "a step review", reviews[index].Reached())
			parDeskAwait(t, ctx, "the request beside it", next[index].Reached())
			if stock.cutsAt(uint64(index), uint64(len(reviews))) {
				restartParBroker(t, ctx, world, sam.device, stock, nil)
			}
			reviews[index].Release()
			events.until(t, "the review's charge", func(event *sidecar.HarnessEvent) bool {
				var model string
				var charge uint64
				return event.Type == sidecar.HarnessEventUsage && event.Decode("model", &model) && model == par17PaidMentor && event.Decode("chargeNanoUsd", &charge) && charge == par17MentorCharge
			})
			next[index].Release()
		}
		if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
			t.Fatalf("the paid run ended as %q: %s", reason, message)
		}
		consults, charged := par17Meter(t, events)
		if consults != 3 || charged != 3*par17MentorCharge || model.Remaining() != 0 {
			t.Fatalf("the mentor line shows %d consults at %d nano-USD, with %d turns unplayed", consults, charged, model.Remaining())
		}
		var shown strings.Builder
		terminal, run := sidecar.NewHarnessTerminalRenderer(&sidecar.HarnessTerminalRendererArgs{Out: &shown}), uint64(0)
		for _, event := range events.seen {
			terminal.Render(ctx, event)
			if event.Type == sidecar.HarnessEventUsage {
				event.Decode("runNanoUsd", &run)
			}
		}
		if !strings.Contains(shown.String(), "mentor 3 consults, $0.12") || run != 3*par17MentorCharge+4*par17WorkerCharge {
			t.Fatalf("the terminal shows %d nano-USD for the run and reads\n%s", run, shown.String())
		}
		closing.parRunShown(t, "laptop", "the agent's run", events.seen, prompt, answer)
		closing.Screens().Showed("laptop", "the terminal", shown.String())
		closing.Screens().Says("laptop", "the terminal", "mentor 3 consults, $0.12")
		desk.close(t, agent, workspace)
		closing.finish(ctx, t)
	})
}
