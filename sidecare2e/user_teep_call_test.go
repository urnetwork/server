//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-1 to TEEP-5 (INTEGRATION.md 11.3.30): a person's own device decides which of a seller's machines may open her
// call, seals the call to one of them alone, and checks what she is charged against the usage sealed inside the answer.
// The world is user_tee_world_test.go's, with what user_teep_world_test.go adds. The seller is Chutes' stand-in, the one
// TEE seller a build has an adapter for; the second one's own gate is TestE2eUserTeep1PartnerGate's.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/mlkem"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// See INTEGRATION.md, TEEP-1. The stand-in is the seller the broker's TEE adapter is for: Partner P's adapter, name and
// recorded vectors are not in any build (TestE2eUserTeep1PartnerGate).
func runUserTeep1(t *testing.T) {
	// each of the seller's machines has a GPU, as each of Chutes' has
	machines, seconds := userTeeMachines(2), userTeepMachines("second", 2)
	for _, machine := range slices.Concat(machines, seconds) {
		machine.Gpus = []string{machine.Id + "-gpu"}
	}
	runUserTeeCaseOf(t, "TEEP-1", &userTeeWorldArgs{
		Instances: machines, Mentor: seconds, GpuModel: "h100", Evidence: userTeeGpuEvidence(t), FirstTokenP95: 2 * time.Second, Close: func(closing *caseClose) {
			leaveUserTeeChecks(closing, userTeeRecorded)
			closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: it opens at seven.", sidecar.ComputePolicySchemeChutesE2e)
			closing.Screens().Says(userTeePhone, userTeeView, "Alder canary: nobody.", sidecar.ComputePolicySchemeChutesE2e)
			closing.Screens().Says(userTeeLaptop, userTeePicker, userTeeGpuPlacementLine)
			closing.Screens().Says(userTeeLaptop, userTeeTerminal, userTeeGpuPlacementLine)
		},
	}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		service := world.seller.service
		started := world.seller.clock.Now()
		world.publishGpuPolicy(nil)
		// Also: every catalog the broker answers names a third model of the seller's, which the signed policy does not.
		unpinned := *world.seller.model
		unpinned.ModelId, unpinned.CanonicalModel = userTeepUnpinnedId, userTeepUnpinnedPart
		var relisted atomic.Int64
		world.ingress.setRelist(func(answer *protocol.InferCatalogAnswer) {
			answer.Models = append(answer.Models, world.listedModel(&unpinned, userTeeRegion))
			relisted.Add(1)
		})
		dana := world.addPerson(ctx, "user-teep-1-dana")
		salts := newUserTeepSalts(world)

		// Step 2: both models are hers to pick, each badge the label and the seller, and nothing asks first.
		checkUserTeepPicks(t, dana, map[string]string{
			userTeeModel: "$0.01 in / $0.04 out per M", userTeeMentor: "$0.04 in / $0.16 out per M",
		})
		// and beside each, what no check shows of the seller's GPUs
		dana.requireGpuNotes(ctx, userTeeModel, false)
		dana.requireGpuNotes(ctx, userTeeMentor, false)
		checkUserTeepUnpinned(ctx, t, dana)
		if relisted.Load() == 0 {
			t.Fatal("her device never read the catalog that names the unpinned model")
		}

		// Step 3: her device reads the list and the evidence itself, through the broker's tunnel, before it seals.
		tunnels, reads, lists := world.ingress.count(http.MethodGet, "/v1/tunnel"), len(service.EvidenceReads()), len(service.ListReads())
		chat := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		chat.requireServed(ctx, "Juniper canary: when does the harbor open?", "Maple canary: it opens at seven.", userTeeRegion)
		if world.ingress.count(http.MethodGet, "/v1/tunnel") <= tunnels || len(service.EvidenceReads()) <= reads || len(service.ListReads()) <= lists {
			t.Fatal("she was answered before her device read the seller's list and evidence itself")
		}
		requireUserTeeServedBy(t, chat.requireServed(ctx, "And when does it close?", "It closes at nine.", userTeeRegion), chat.requirePair().First.InstanceId)
		// the terminal's badge says it on the run that used a GPU
		world.script("On Sundays too.")
		shown := chat.terminal(ctx, "And on Sundays?")
		showUserTee(userTeeLaptop, userTeeTerminal, shown)
		if !strings.Contains(shown, "On Sundays too.") || !strings.Contains(shown, " · provider trusted · "+userTeeGpuPlacementLine) {
			t.Fatalf("the terminal's badge does not say what no check shows of the machine's GPU:\n%s", shown)
		}
		salts.take("her chat", 3)
		world.cutAt(ctx, 0, 1, dana)

		// Each of her runs has a salt of its own, and an agent her chat launches sends her chat's.
		checkUserTeeOtherRuns(ctx, world, dana, chat)
		salts.take("her other agent", 3)
		salts.take("her chat", 5)

		// Step 4: her Codex through the gateway, her terminal on the second model, and an agent on her phone.
		gateway := dana.openGateway(ctx)
		defer gateway.close()
		token, exit := gateway.codex(ctx)
		for range 2 {
			world.script("Willow canary: three berths.")
			if status, answer, err := gateway.call(ctx, token, "Hazel canary: count the berths.", "dana-codex-session"); err != nil || status != http.StatusOK || !strings.Contains(answer, "Willow canary: three berths.") {
				t.Fatalf("the gateway's answer: %d %s, %v", status, answer, err)
			}
		}
		exit()
		salts.take("her Codex", 2)
		world.script("Rowan canary: a ketch.")
		if output := dana.ur(ctx, "infer", "--model="+userTeeMentor, "Aspen canary: which boat is in?"); !strings.Contains(output, "Rowan canary: a ketch.") {
			t.Fatalf("ur infer on the second model: %s", output)
		}
		salts.take("her terminal", 1)
		phone := dana.openPhone(ctx)
		pier := phone.newAgent("pier", userTeeModel, sidecar.HarnessHedgeOff)
		for _, attestation := range pier.requireServed(ctx, "Linden canary: who is on the pier?", "Alder canary: nobody.", userTeeRegion).attestations {
			requireUserTeeGpuSaid(t, "her phone's badge", attestation)
		}
		pier.requireServed(ctx, "And now?", "Still nobody.", userTeeRegion)
		salts.take("her phone's agent", 2)
		world.requireScriptSpent(0)

		// Her other device reads each call with the whole result of its own check.
		if err := phone.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		served, recorded, runs := userTeeCallCounts(service.Calls()), map[string]int{}, map[sidecar.Id]bool{}
		for _, call := range dana.modelCalls(ctx) {
			world.requireTeepAttested(call.body, started)
			recorded[call.body.GetAttestation().GetInstanceId()] += 1
			runs[call.runId] = true
		}
		// her chat, its child, her other agent, her Codex, her terminal and her phone's agent
		if !maps.Equal(served, recorded) || len(runs) != 6 || !runs[chat.runId] || !runs[pier.runId] {
			t.Fatalf("the seller served %v and the record holds %v of %d runs: %s", served, recorded, len(runs), dana.recordState())
		}

		texts := []string{"Juniper canary", "Maple canary", "Hazel canary", "Willow canary", "Aspen canary", "Rowan canary", "Linden canary", "Alder canary"}
		private := salts.needles()
		for _, line := range private {
			texts = append(texts, line)
		}
		world.requireTeepSealed(texts...)
		for _, text := range texts[:8] {
			private["TEEP-1 "+text] = text
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(private)
	})
}

// Each model of prices is in her app's list with its label, seller and price, and can be picked with nothing asked: the
// seller's disclosure is one line there, on a text that asks nothing.
func checkUserTeepPicks(t testing.TB, dana *userTeePerson, prices map[string]string) {
	t.Helper()
	models := dana.app.Models()
	encoded, err := models.Picker("chat", true)
	if err != nil {
		t.Fatal(err)
	}
	picker := &sidecar.InferPicker{}
	if err := json.Unmarshal([]byte(encoded), picker); err != nil {
		t.Fatal(err)
	}
	for model, price := range prices {
		row := picker.Entry(model)
		if row == nil || row.Worker == nil || row.Disabled != "" || row.Acknowledge {
			t.Fatalf("her app does not offer %s without a question: %+v", model, row)
		}
		if line := row.Privacy + " · " + row.Price; line != "In a TEE at chutes · AP · anonymous holder · per token · "+price {
			t.Fatalf("the row of %s reads %q", model, line)
		}
		if row.Worker.Label != sidecar.ComputeLabelAp {
			t.Fatalf("%s is labeled %q", model, row.Worker.Label)
		}
	}
	encoded, err = dana.app.Disclosures()
	if err != nil {
		t.Fatal(err)
	}
	disclosures := &sidecar.ComputeDisclosureList{}
	if err := json.Unmarshal([]byte(encoded), disclosures); err != nil {
		t.Fatal(err)
	}
	signed := dana.world.verified.Load().Disclosure(userTeeDisclosure).Locales[0].Summary
	if view := dana.disclosure(disclosures, 1); signed == "" || view.Summary != signed {
		t.Fatalf("the seller's disclosure is summed up as %q, the policy signs %q", view.Summary, signed)
	}
	for model := range prices {
		if entry := userTeepEntry(dana.listing(), model); entry == nil || entry.DisclosureId != userTeeDisclosure || entry.DisclosureLine != signed {
			t.Fatalf("the row of %s does not carry the summary line: %+v", model, entry)
		}
	}
	if err := models.SetPick("chat", userTeeModel, false); err != nil {
		t.Fatalf("pick the seller's model: %v", err)
	}
	if encoded, err = models.Picker("chat", true); err != nil {
		t.Fatal(err)
	}
	picked := &sidecar.InferPicker{}
	if err := json.Unmarshal([]byte(encoded), picked); err != nil || picked.Pick != userTeeModel {
		t.Fatalf("her pick is %q, %v", picked.Pick, err)
	}
}

// A TEE model no signed policy pins is offered on no surface, whatever the broker lists, and asking for it by name sends
// nothing and reads no evidence. The device takes a TEE model from the policy and only its price from the broker, so
// there is no row to show it unusable on.
func checkUserTeepUnpinned(ctx context.Context, t testing.TB, dana *userTeePerson) {
	t.Helper()
	encoded, err := dana.app.Models().Catalog()
	if err != nil {
		t.Fatal(err)
	}
	listed := dana.teepListing(ctx)
	if !strings.Contains(encoded, userTeeModelPart) || strings.Contains(encoded, userTeepUnpinnedPart) ||
		slices.ContainsFunc(listed.Entries, func(entry *sidecar.InferModelsEntry) bool { return strings.Contains(entry.Name, userTeepUnpinnedPart) }) {
		t.Fatalf("a model no policy pins is offered to her: %s", encoded)
	}
	service := dana.world.seller.service
	reads, lists := len(service.EvidenceReads()), len(service.ListReads())
	dana.requireInferRefused(ctx, userTeepUnpinned, sidecar.InferErrorModelRefused, userModel4Unlisted)
	if len(service.EvidenceReads()) != reads || len(service.ListReads()) != lists {
		t.Fatal("her device asked the seller about a model no policy pins")
	}
}

// TEEP-1's step 1: the gate of the second seller on its recorded vectors.
func TestE2eUserTeep1PartnerGate(t *testing.T) {
	t.Skip("not run: no build has Partner P (QD-1836). Its adapter, its agreed name and label, its evidence scheme and the vectors " +
		"G-PROV-partner-p checks (E1 to E7) are not in sidecar/computeservice or in any testdata; the broker's TEE routes admit provider " +
		"chutes alone (teeRouteBroker). TestE2eUserTeep1 runs steps 2 to 4 on chutes with two models of two machines each, whose " +
		"machines have one GPU each: one with eight passes in no build, since nothing measures its mode (QD-2142; TestE2eUserTee11Ppcie)")
}

// See INTEGRATION.md, TEEP-2.
func runUserTeep2(t *testing.T) {
	nras, err := url.Parse(sidecar.DefaultAttestSettings().NrasUrl)
	if err != nil {
		t.Fatal(err)
	}
	evidence := computetest.DefaultFakeTeeEvidenceSettings()
	// the broker's tunnel opens NVIDIA's service at its one fixed name, which this world's own network answers
	evidence.NrasHost = nras.Hostname()
	evidence.TcbEvaluationDataNumber, evidence.LowTcbEvaluationDataNumber = userTeeFloorEvaluation, userTeeFloorOldEvaluation
	runUserTeeCaseOf(t, "TEEP-2", &userTeeWorldArgs{
		Instances: userTeeMachines(2), FirstTokenP95: 2 * time.Second, SharedClock: true, GpuModel: "h100", Evidence: evidence,
		// the runs' clock steps over a nonce's lifetime at once, which leaves no time to renew a claim
		Harness: func(settings *sidecar.HarnessSettings) {
			settings.SessionClaimDuration, settings.SessionClaimMaxDuration = 48*time.Hour, 48*time.Hour
			settings.SessionClaimRenewAfter = 16 * time.Hour
		},
		Close: func(closing *caseClose) {
			leaveUserTeeChecks(closing, userTeeRecorded)
			// each refusal names the check a machine failed
			closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: filed.", string(sidecar.InferErrorTeeUnverified),
				sidecar.AttestTeeCheckMeasurement, sidecar.AttestTeeCheckTcb, sidecar.AttestTeeCheckDebug, sidecar.AttestTeeCheckBinding,
				sidecar.AttestCheckBody, sidecar.AttestCheckGpu, sidecar.AttestTeeCheckCollateral)
		},
	}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		// the policy pins a machine with one GPU too, sets a floor on Intel's evaluation, and lets one advisory pass
		pin := func(advisories ...string) {
			world.publishPolicy(func(policy *sidecar.ComputePolicy) {
				world.seller.evidence.ApplyGpuPolicy(policy)
				policy.Tcb.Tdx.MinTcbEvaluationDataNumber = userTeeFloorEvaluation
				policy.Tcb.Tdx.Statuses = []string{sidecar.ComputePolicyTdxUpToDate, sidecar.ComputePolicyTdxSwHardeningNeeded}
				policy.Tcb.Tdx.Advisories = advisories
				for _, profile := range policy.Provider(world.seller.service.Slug()).Profiles {
					if profile.GpuCount != 0 {
						profile.GpuTopology = "single"
						profile.GpuDriverMin = "570.86.15"
						profile.GpuVbiosReleases = []*sidecar.ComputePolicyGpuVbiosRelease{{Version: "97.00.88.00.0f", Release: "1.8.0"}}
					}
				}
			})
		}
		world.listTeepMachines(&userTeepMachine{id: "pinned"}, &userTeepMachine{id: "pinned-gpu", gpus: 1})
		pin(userTeepAdvisory)
		dana := world.addPerson(ctx, "user-teep-2-dana")
		dana.cli.confirm(t, ctx, "set the models key?", "models", "set", "--tee-only=on")
		prepares := world.watchTeepPrepares()

		// Steps 1 and 2: each machine fails in its own way, and her call is refused naming each check. The last passes
		// every check there is, and the seller's own list does not name it.
		failing := []*userTeepMachine{
			{id: "measurement", cpu: computetest.FakeTeeFaultMeasurement, checks: []string{sidecar.AttestTeeCheckMeasurement}},
			{id: "out-of-date", cpu: computetest.FakeTeeFaultTcbStale, checks: []string{sidecar.AttestTeeCheckTcb}},
			{id: "unnamed-advisory", cpu: computetest.FakeTeeFaultSwHardening, checks: []string{sidecar.AttestTeeCheckTcb}},
			{id: "debug", cpu: computetest.FakeTeeFaultDebug, checks: []string{sidecar.AttestTeeCheckDebug}},
			{id: "unbound-key", wrapper: computetest.FakeInstanceFaultKey, checks: []string{sidecar.AttestTeeCheckBinding}},
			// the quote's report data names the nonce too, so a machine that answers another fails to bind its key as well
			{id: "other-nonce", wrapper: computetest.FakeInstanceFaultReplay, checks: []string{sidecar.AttestCheckBody, sidecar.AttestTeeCheckBinding}},
			{id: "gpu-cc-off", gpus: 1, gpu: computetest.FakeGpuFaultCcOff, claims: userTeepGpuUnmeasured, checks: []string{sidecar.AttestCheckGpu}},
			{id: "gpu-devtools", gpus: 1, gpu: computetest.FakeGpuFaultDevTools, claims: append([]string{"dbgstat"}, userTeepGpuUnmeasured...), checks: []string{sidecar.AttestCheckGpu}},
			// Also: the vendor's collateral past the policy's age, and under its evaluation number.
			{id: "old-collateral", cpu: computetest.FakeTeeFaultCollateralAged, checks: []string{sidecar.AttestTeeCheckCollateral}},
			{id: "low-evaluation", cpu: computetest.FakeTeeFaultTcbEvaluationLow, checks: []string{sidecar.AttestTeeCheckCollateral}},
		}
		unlisted := &userTeepMachine{id: "unlisted", wrapper: computetest.FakeInstanceFaultUnlisted}
		checks := []string{}
		for _, machine := range failing {
			checks = append(checks, machine.checks...)
		}
		world.listTeepMachines(append(slices.Clone(failing), unlisted)...)
		refused := []sidecar.Id{dana.requireTeepRefused(ctx, "every-machine-fails", 0, len(failing), checks...)}
		world.requireTeepPresented(append(slices.Clone(failing), unlisted)...)
		offered := prepares.all()
		if len(offered) == 0 || !slices.ContainsFunc(offered[len(offered)-1].Instances, func(instance *protocol.InferPreparedInstance) bool { return instance.InstanceId == unlisted.id }) {
			t.Fatal("the broker never offered the machine the seller does not list")
		}
		world.reached("every machine failing")

		// Each failure where the machine beside it fails by another check alone, so neither hides the other.
		for _, machine := range failing {
			beside := &userTeepMachine{id: "beside-" + machine.id, cpu: computetest.FakeTeeFaultDebug, checks: []string{sidecar.AttestTeeCheckDebug}}
			if slices.Contains(machine.checks, sidecar.AttestTeeCheckDebug) {
				beside.cpu, beside.checks = computetest.FakeTeeFaultMeasurement, []string{sidecar.AttestTeeCheckMeasurement}
			}
			alone := *machine
			alone.id = "one-" + machine.id
			world.listTeepMachines(&alone, beside)
			judged := len(world.seller.evidence.NrasCalls())
			refused = append(refused, dana.requireTeepRefused(ctx, alone.id, 0, 2, append(slices.Clone(alone.checks), beside.checks...)...))
			world.requireTeepJudged(&alone, judged)
		}
		// NVIDIA's verdict is under a key no policy pins, on a machine whose GPU is sound.
		asked := len(world.seller.evidence.NrasCalls())
		if err := world.seller.evidence.ScriptNras(computetest.FakeNrasFaultRoot, computetest.FakeNrasFaultRoot); err != nil {
			t.Fatal(err)
		}
		world.listTeepMachines(&userTeepMachine{id: "gpu-other-root", gpus: 1}, &userTeepMachine{id: "beside-other-root", cpu: computetest.FakeTeeFaultDebug})
		refused = append(refused, dana.requireTeepRefused(ctx, "gpu-other-root", 0, 2, sidecar.AttestCheckGpu, sidecar.AttestTeeCheckDebug))
		verdicts := world.seller.evidence.NrasCalls()[asked:]
		if len(verdicts) != 2 || slices.ContainsFunc(verdicts, func(call *computetest.FakeNrasCall) bool {
			return call.Fault != computetest.FakeNrasFaultRoot || !call.Passed
		}) {
			t.Fatalf("NVIDIA answered %d times, wanted two verdicts under another root", len(verdicts))
		}
		dana.requireTeepGpusRead(ctx)
		world.reached("each failure alone")
		world.cutAt(ctx, 0, 2, dana)

		// One sound machine is fewer than half of those listed, and is not called either.
		few := []*userTeepMachine{{id: "sound-of-three"}, failing[0], failing[4]}
		for _, machine := range few[1:] {
			copied := *machine
			copied.id = "two-of-three-" + machine.id
			few[slices.Index(few, machine)] = &copied
		}
		world.listTeepMachines(few...)
		refused = append(refused, dana.requireTeepRefused(ctx, "one-of-three", 1, len(few), append(slices.Clone(few[1].checks), few[2].checks...)...))

		// Step 3: one of two passes, and every call goes to it.
		world.listTeepMachines(&userTeepMachine{id: "sound"}, &userTeepMachine{id: "beside-sound", cpu: computetest.FakeTeeFaultDebug})
		agent := dana.newAgent("lease", userTeeModel, sidecar.HarnessHedgeOff)
		requireUserTeeServedBy(t, agent.requireServed(ctx, "Juniper canary: file the lease.", "Maple canary: filed.", userTeeRegion), "sound")
		requireUserTeeServedBy(t, agent.requireServed(ctx, "And the copy.", "Filed too.", userTeeRegion), "sound")
		for range 3 {
			world.script("Maple canary: noted.")
			if output := dana.ur(ctx, "infer", "--model="+userTeeModel, "Juniper canary: note it."); !strings.Contains(output, "Maple canary: noted.") {
				t.Fatalf("ur infer: %s", output)
			}
		}
		if served := userTeeCallCounts(world.seller.service.Calls()); len(served) != 1 || served["sound"] != 5 {
			t.Fatalf("the calls went to %v, wanted 5 on the one sound machine", served)
		}
		world.cutAt(ctx, 1, 2, dana)

		// The next policy names the advisory, and the same platform's state passes: it was the name it lacked.
		pin(userTeepAdvisory, computetest.FakeTeeSwHardeningAdvisory)
		dana.fetchPolicy(ctx)
		world.listTeepMachines(&userTeepMachine{id: "named-advisory", cpu: computetest.FakeTeeFaultSwHardening})
		hardened := dana.newAgent("hardened", userTeeModel, sidecar.HarnessHedgeOff).requireServed(ctx, "File it there.", "Filed there.", userTeeRegion)
		if tcb := hardened.attestations[0].GetTcb(); hardened.attestations[0].GetInstanceId() != "named-advisory" || tcb != sidecar.ComputePolicyTdxSwHardeningNeeded {
			t.Fatalf("the machine under the named advisory is shown at %q: %v", tcb, hardened.attestations[0])
		}
		world.reached("the sound machines")

		// Holds: the record names each refusal, and only the answered calls have a result.
		dana.requireTeepRefusalsRecorded(ctx, refused...)
		calls := dana.modelCalls(ctx)
		if len(calls) != 6 {
			t.Fatalf("the record holds %d model calls, wanted the six answered: %s", len(calls), dana.recordState())
		}
		for _, call := range calls {
			if machine := call.body.GetAttestation().GetInstanceId(); slices.Contains(refused, call.runId) || machine != "sound" && machine != "named-advisory" {
				t.Fatalf("the record holds a result of %q for run %s", machine, call.runId)
			}
		}
		world.requireScriptSpent(0)
		world.requireTeepSealed("Juniper canary", "Maple canary")
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-2 prompt": "Juniper canary", "TEEP-2 answer": "Maple canary"})
	})
}

// See INTEGRATION.md, TEEP-3, on the seller's own binding scheme, chutes-e2e-v1.
func runUserTeep3(t *testing.T) {
	const machineCount, runCount = 4, 200
	machines := userTeeMachines(machineCount)
	for _, machine := range machines {
		machine.LoadHintMilli = 990
	}
	// the seller says this one is idle and every other full
	machines[2].LoadHintMilli = 1
	runUserTeeCaseOf(t, "TEEP-3", &userTeeWorldArgs{
		Instances: machines, Mentor: userTeepMachines("second", 3), FirstTokenP95: 2 * time.Second, Close: func(closing *caseClose) {
			leaveUserTeeChecks(closing, userTeeRecorded)
			closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: four moorings.", string(sidecar.InferErrorTeeUnverified),
				sidecar.AttestTeeCheckBinding, sidecar.AttestCheckBody, "prepare covers 1 of 4 instances")
		},
	}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		service := world.seller.service
		started := world.seller.clock.Now()
		prepares := world.watchTeepPrepares()
		broker := world.openTeepFaults()
		dana := world.addPerson(ctx, "user-teep-3-dana")
		const prompt, answer = "Juniper canary: list the moorings.", "Maple canary: four moorings."

		// Step 1: a prepare names every machine with the key it holds and nonces nobody else was given.
		first := dana.newAgent("moorings", userTeeModel, sidecar.HarnessHedgeOff)
		first.requireServed(ctx, prompt, answer, userTeeRegion)
		nonces := map[string]bool{}
		for _, prepared := range prepares.all() {
			if len(prepared.Instances) != machineCount {
				t.Fatalf("a prepare gave %d machines, wanted %d", len(prepared.Instances), machineCount)
			}
			for _, instance := range prepared.Instances {
				if !bytes.Equal(instance.E2EPublicKey, service.Instance(instance.InstanceId).PublicKey()) || len(instance.Nonces) == 0 {
					t.Fatalf("a prepare gave %s another key, or no nonce", instance.InstanceId)
				}
				for _, nonce := range instance.Nonces {
					if nonces[nonce] {
						t.Fatalf("a prepare gave %s a nonce given before", instance.InstanceId)
					}
					nonces[nonce] = true
				}
			}
		}
		if used := service.Calls()[0].Nonce; !nonces[used] {
			t.Fatal("her call spent a nonce no prepare gave her")
		}

		// Step 2: the broker swaps two machines' keys. Beside a third that fails its own check, neither is taken.
		listed := prepares.all()[0].Instances
		last := service.Instance(listed[machineCount-1].InstanceId)
		if err := last.SetFaults(&computetest.FakeTeeInstanceFaults{Cpu: []computetest.FakeTeeFault{computetest.FakeTeeFaultDebug}}); err != nil {
			t.Fatal(err)
		}
		world.lieTeep(broker, computetest.FakeBrokerFaultSwapKeys)
		dana.requireTeepRefused(ctx, "swapped", 1, machineCount, sidecar.AttestTeeCheckBinding, sidecar.AttestTeeCheckDebug)
		if err := last.SetFaults(nil); err != nil {
			t.Fatal(err)
		}
		// with the two others sound she is answered, and by none whose key was swapped
		swapped := map[string]bool{}
		for number := range 4 {
			agent := dana.newAgent(fmt.Sprintf("around-the-swap-%d", number), userTeeModel, sidecar.HarnessHedgeOff)
			agent.requireServed(ctx, prompt, answer, userTeeRegion)
			for _, prepared := range prepares.all() {
				for _, instance := range prepared.Instances {
					if !bytes.Equal(instance.E2EPublicKey, service.Instance(instance.InstanceId).PublicKey()) {
						swapped[instance.InstanceId] = true
					}
				}
			}
			if pair := agent.requirePair(); len(swapped) != 2 || swapped[pair.First.InstanceId] || swapped[pair.Second.InstanceId] {
				t.Fatalf("with the keys of %v swapped the run drew %+v", swapped, pair)
			}
		}
		// It withholds all but one: too few to choose from.
		withheld := fmt.Sprintf("prepare covers 1 of %d instances, fewer than the required %d", machineCount, machineCount/2)
		world.lieTeep(broker, computetest.FakeBrokerFaultWithholdKeys)
		dana.newAgent("withheld", userTeeModel, sidecar.HarnessHedgeOff).requireRefused(ctx, prompt, sidecar.InferErrorTeeUnverified, withheld)
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorTeeUnverified, withheld)
		for _, fault := range []computetest.FakeBrokerFault{computetest.FakeBrokerFaultSwapKeys, computetest.FakeBrokerFaultWithholdKeys} {
			if broker.Count(fault) == 0 {
				t.Fatalf("the broker never did %s", fault)
			}
		}
		world.lieTeep(broker)
		world.reached("the swapped and withheld keys")
		world.cutAt(ctx, 0, 2, dana)

		// Also: the seller's own machines of another model, sound and with their own keys, in the place of this one's.
		others := service.Instances(userTeeMentorId)
		prepares.setEdit(func(answer *protocol.InferPrepareAnswer) {
			answer.Instances = answer.Instances[:1]
			for _, other := range others {
				answer.Instances = append(answer.Instances, &protocol.InferPreparedInstance{
					InstanceId: other.Id(), E2EPublicKey: other.PublicKey(), Nonces: []string{"nonce-for-" + other.Id()},
				})
			}
		})
		dana.newAgent("another-models", userTeeModel, sidecar.HarnessHedgeOff).requireRefused(ctx, prompt, sidecar.InferErrorTeeUnverified, withheld)
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorTeeUnverified, withheld)
		prepares.setEdit(nil)
		world.script(answer)
		if output := dana.ur(ctx, "infer", "--model="+userTeeMentor, prompt); !strings.Contains(output, answer) {
			t.Fatalf("the other model's own machines do not answer for it: %s", output)
		}

		// Step 3: three machines offer the evidence of an earlier call's nonce, whole or its quote alone.
		for index, faults := range []*computetest.FakeTeeInstanceFaults{
			{Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultReplay}},
			{Cpu: []computetest.FakeTeeFault{computetest.FakeTeeFaultReplayedNonce}},
			{Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultReplay}},
		} {
			if err := service.Instance(listed[index].InstanceId).SetFaults(faults); err != nil {
				t.Fatal(err)
			}
		}
		dana.requireTeepRefused(ctx, "replayed", 1, machineCount, sidecar.AttestCheckBody, sidecar.AttestTeeCheckBinding)
		for _, instance := range listed {
			if err := service.Instance(instance.InstanceId).SetFaults(nil); err != nil {
				t.Fatal(err)
			}
		}
		asked := map[string]bool{}
		for _, read := range service.EvidenceReads() {
			if asked[read.Nonce] {
				t.Fatal("her device asked for evidence twice under one nonce")
			}
			asked[read.Nonce] = true
		}
		world.reached("the replayed evidence")
		world.cutAt(ctx, 1, 2, dana)

		// Step 4: over 200 runs of one call each her device draws its two among the four verified at random. The load
		// hints weigh nothing, since the seller signs none of them (§6.6.1).
		gateway := dana.openGateway(ctx)
		defer gateway.close()
		runs := &userTeeRuns{person: dana, gateway: gateway, atOnce: userTeeCodexCount}
		runs.reset()
		for _, pair := range dana.pairs() {
			runs.seen[pair.RunId] = true
		}
		runs.codex(ctx, runCount)
		drawn := map[string]int{}
		for _, pair := range runs.pairs {
			drawn[pair.First.InstanceId] += 1
			drawn[pair.Second.InstanceId] += 1
		}
		highest := userTeeShareMax(runCount, 2.0/machineCount)
		for _, machine := range machines {
			if count := drawn[machine.Id]; highest < count || count < runCount-highest {
				t.Fatalf("%s was drawn for %d of %d runs, wanted %d to %d: %v", machine.Id, count, runCount, runCount-highest, highest, drawn)
			}
		}
		if served, kept := userTeeCallCounts(service.Calls()[runs.base:]), runs.keptCounts(); !maps.Equal(served, kept) {
			t.Fatalf("the seller served %v, and the runs kept %v", served, kept)
		}
		world.reached("the 200 draws")

		// Holds: every call was sealed to the key its machine's evidence binds, as the record keeps it.
		world.requireScriptSpent(0)
		calls := dana.modelCalls(ctx)
		if want := len(service.Calls()); len(calls) != want {
			t.Fatalf("the record holds %d model calls, the seller served %d: %s", len(calls), want, dana.recordState())
		}
		for _, call := range calls {
			world.requireTeepAttested(call.body, started)
		}
		world.requireTeepSealed(prompt, answer)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-3 prompt": "Juniper canary", "TEEP-3 answer": "Maple canary"})
	})
}

// See INTEGRATION.md, TEEP-4, on whole answers, the only form a build relays (TestE2eUserTeep4Stream).
func runUserTeep4(t *testing.T) {
	runUserTeeCaseOf(t, "TEEP-4", &userTeeWorldArgs{Instances: userTeeMachines(2), FirstTokenP95: 2 * time.Second, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: at six.", string(sidecar.InferErrorTeeUnverified), userTeepUnopened)
	}}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		service := world.seller.service
		started := world.seller.clock.Now()
		broker := world.openTeepFaults()
		dana := world.addPerson(ctx, "user-teep-4-dana")

		// Steps 1 and 2: a prompt, a tool call and its answer, each sealed to the machine that served it and to no other.
		agent := dana.newAgent("tides", userTeeModel, sidecar.HarnessHedgeOff)
		agent.writeFile("tides.txt", "Cedar canary: high water at six.\n")
		world.scriptTool("read", map[string]string{"path": "tides.txt"})
		turn := agent.requireServed(ctx, "Juniper canary: when is high water?", "Maple canary: at six.", userTeeRegion)
		if answers := turn.toolAnswers(); len(answers) != 1 || !strings.Contains(answers[0], "Cedar canary: high water at six.") {
			t.Fatalf("the tool call sealed in the answer did not run: %q", answers)
		}
		requireUserTeeServedBy(t, turn, agent.requirePair().First.InstanceId)
		calls, relayed := service.Calls(), broker.Envelopes()
		if len(calls) != 2 || len(relayed) != 2 || calls[0].Nonce == calls[1].Nonce {
			t.Fatalf("the seller opened %d calls of %d relayed, wanted two under nonces of their own", len(calls), len(relayed))
		}
		for index, call := range calls {
			if !bytes.Equal(call.Envelope, relayed[index]) || broker.Opens(relayed[index]) {
				t.Fatalf("call %d reached the machine changed, or the broker can open it", index)
			}
			for _, instance := range service.Instances(userTeeModelId) {
				opened, err := instance.OpenRequest(call.Envelope)
				if serves := instance.Id() == call.InstanceId; serves != (err == nil) || serves && !bytes.Equal(opened, call.Body) {
					t.Fatalf("call %d of %s at %s: %v", index, call.InstanceId, instance.Id(), err)
				}
			}
		}
		// a fresh key for each call: its ciphertext, which opens the envelope, never comes again
		if bytes.Equal(calls[0].Envelope[:mlkem.CiphertextSize768], calls[1].Envelope[:mlkem.CiphertextSize768]) {
			t.Fatal("two calls were sealed under one ephemeral key")
		}
		world.cutAt(ctx, 0, 1, dana)

		// Step 3: a relay that changes an answer, sends part of it, none of it or the one before. The seller answered, so
		// each call was made once, and nothing of it is shown.
		const hidden = "Osprey canary"
		refused := []sidecar.Id{}
		for _, fault := range []computetest.FakeBrokerFault{
			computetest.FakeBrokerFaultFlipAnswer, computetest.FakeBrokerFaultCutAnswer, computetest.FakeBrokerFaultDropAnswer, computetest.FakeBrokerFaultReplayAnswer,
		} {
			world.lieTeep(broker, fault)
			before := len(service.Calls())
			world.script(hidden+": the buoy moved.", hidden+": the buoy moved again.")
			altered := dana.newAgent(strings.ReplaceAll(string(fault), "_", "-"), userTeeModel, sidecar.HarnessHedgeOff)
			for _, event := range altered.awaitRefusal(ctx, altered.send("Juniper canary: where is the buoy?"), sidecar.InferErrorTeeUnverified, userTeepUnopened).events {
				if encoded, err := event.Json(); err != nil || bytes.Contains(encoded, []byte(hidden)) {
					t.Fatalf("%s: her app was shown the answer it could not open: %s, %v", fault, encoded, err)
				}
			}
			output, err := runUserCliWithoutTty(dana.cli.command(ctx, dana.cli.executable, "infer", "--model="+userTeeModel, "Juniper canary: where is the buoy?"))
			if err == nil || !strings.Contains(string(output), string(sidecar.InferErrorTeeUnverified)) || !strings.Contains(string(output), userTeepUnopened) || strings.Contains(string(output), hidden) {
				t.Fatalf("%s: ur infer says %q, %v", fault, output, err)
			}
			if made := len(service.Calls()) - before; made != 2 || broker.Count(fault) != 2 {
				t.Fatalf("%s: the seller opened %d calls and the broker altered %d, wanted two of each", fault, made, broker.Count(fault))
			}
			refused = append(refused, altered.runId)
		}
		world.lieTeep(broker)
		agent.requireServed(ctx, "And low water?", "At noon.", userTeeRegion)
		world.requireScriptSpent(0)

		// Step 4: the same envelope under the same nonce again.
		opened := len(service.Calls())
		if status, answer := world.resendTeep(ctx, calls[0]); status != http.StatusForbidden || !world.teepNonceSpent() {
			t.Fatalf("a nonce sent a second time was answered %d %s", status, answer)
		}
		if len(service.Calls()) != opened {
			t.Fatal("a nonce sent a second time opened a call")
		}

		// Her record holds a verified result for each answer that opened, and of the others that they were refused.
		kept := dana.modelCalls(ctx)
		if len(kept) != 3 {
			t.Fatalf("the record holds %d model calls, wanted the three whose answers opened: %s", len(kept), dana.recordState())
		}
		for _, call := range kept {
			world.requireTeepAttested(call.body, started)
			if call.runId != agent.runId {
				t.Fatalf("the record holds a result for run %s, whose answer never opened", call.runId)
			}
		}
		dana.requireTeepRefusalsRecorded(ctx, refused...)

		// Holds: nothing of a request or an answer is outside her device and the machine.
		texts := []string{"Juniper canary", "Maple canary", "Cedar canary", hidden}
		world.requireTeepSealed(texts...)
		private := map[string]string{}
		for _, text := range texts {
			private["TEEP-4 "+text] = text
		}
		// the seller bills what it answered, whoever altered it after
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(private)
	})
}

// TEEP-4's vectors, its stream and the live leg.
func TestE2eUserTeep4Stream(t *testing.T) {
	t.Skip("not run: no build streams a sealed answer. The device seals X-E2E-Stream: false and the broker relays each answer whole, as " +
		"one e2e_buffered event, until Chutes' streamed frames are recorded (QD-1832), so there are no 40 chunks to relay with " +
		"keepalives, no chunk 7, 12 or 1 to alter, and nothing to cut at the hold; a bill past the hold is never charged " +
		"(TestE2eUserModel4PastTheHold). No provider's E2E vectors are in testdata to match byte for byte (K-112, QD-1836), and the " +
		"live leg is Partner P's staging endpoint. Whole answers changed, cut, dropped and replayed are in TestE2eUserTeep4")
}

// See INTEGRATION.md, TEEP-5.
func runUserTeep5(t *testing.T) {
	runUserTeeCaseOf(t, "TEEP-5", &userTeeWorldArgs{Instances: userTeeMachines(2), FirstTokenP95: 2 * time.Second, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: two coils.", "the provider's answer sealed no usage")
		closing.Screens().Says(userTeeLaptop, userTeepStatus, "charge_mismatch on "+userTeeModel, "disputed: the charge is held for review")
		if err := closing.Surprises().Expect("the seller bills over what its machine sealed, or the broker reports twice the charge: ten a day are held and one is only shown, and her laptop raises each and its app shows it",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventChargeMismatch)+`\b`, 22, 22); err != nil {
			t.Fatal(err)
		}
	}}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		service := world.seller.service
		ledger := world.computeLedgerWorld.settings
		started := world.seller.clock.Now()
		broker := world.openTeepFaults()
		dana := world.addPerson(ctx, "user-teep-5-dana")
		networkId := dana.running.Identity().NetworkId
		shown := dana.openCharges()
		catalog := world.teepCatalog(ctx)
		agent := dana.newAgent("chandlery", userTeeModel, sidecar.HarnessHedgeOff)
		// What the machine seals in each answer here, and the clear usage the seller records 5% over it.
		sealed := &computetest.FakeInferenceUsage{InputTokens: 4000, OutputTokens: 300}
		over := &computetest.FakeInferenceUsage{InputTokens: 4200, OutputTokens: 315}
		// She is answered, the seller recording recorded beside the sealed usage: the call's charge, once booked.
		charged := func(recorded *computetest.FakeInferenceUsage) *sidecar.ComputeChargeRow {
			t.Helper()
			before := world.chargesByOperation(ctx, dana.device)
			world.scriptTurn(&computetest.FakeTeeTurn{Text: "Maple canary: two coils.", Usage: sealed, RecordedUsage: recorded})
			if turn := agent.prompt(ctx, "Juniper canary: how much rope is left?"); turn.failure != "" || turn.answer != "Maple canary: two coils." {
				t.Fatalf("she was not answered: %q, %q", turn.answer, turn.failure)
			}
			world.bookNetworks(ctx, networkId)
			added := []*sidecar.ComputeChargeRow{}
			for id, row := range world.chargesByOperation(ctx, dana.device) {
				if before[id] == nil {
					added = append(added, row)
				}
			}
			if len(added) != 1 {
				t.Fatalf("one call made %d charges", len(added))
			}
			return added[0]
		}

		// Step 1: the two counts agree, and the charge is theirs at the prices of the catalog the call named.
		agreed := charged(nil)
		calls := dana.modelCalls(ctx)
		if len(calls) != 1 || calls[0].body.GetCatalogVersion() != catalog.Version || calls[0].body.GetInputTokens() != sealed.InputTokens || calls[0].body.GetOutputTokens() != sealed.OutputTokens {
			t.Fatalf("the record holds %d calls, wanted one at catalog %d: %s", len(calls), catalog.Version, dana.recordState())
		}
		if want := userTeepPrice(t, catalog, sealed); agreed.AmountNanoUsd != want || agreed.Units.InputTokens != int64(sealed.InputTokens) || agreed.Units.OutputTokens != int64(sealed.OutputTokens) {
			t.Fatalf("the charge is %d nano-USD of %+v, wanted %d", agreed.AmountNanoUsd, agreed.Units, want)
		}
		if mismatches := shown.mismatches(); len(mismatches) != 0 {
			t.Fatalf("a charge that agrees was disputed: %+v", mismatches[0])
		}

		// 60 input tokens more are over 50 and under 2%: her device lets them stand, as it does 6 output tokens.
		near := &computetest.FakeInferenceUsage{InputTokens: 4060, OutputTokens: 306}
		if row := charged(near); row.AmountNanoUsd != userTeepPrice(t, catalog, near) || len(shown.mismatches()) != 0 {
			t.Fatalf("a charge of %+v against %+v sealed was disputed %d times", row.Units, sealed, len(shown.mismatches()))
		}

		// Step 2: the seller's clear usage is 5% over what the machine sealed.
		disputed := charged(over)
		mismatches := shown.mismatches()
		if len(mismatches) != 1 {
			t.Fatalf("her device raised %d mismatches, wanted one", len(mismatches))
		}
		mismatch := mismatches[0]
		if mismatch.RequestId != disputed.SubjectRef || mismatch.Name != userTeeModel || mismatch.Provider != userTeeSlug || !mismatch.Disputed ||
			mismatch.Device.InputTokens != sealed.InputTokens || mismatch.Device.OutputTokens != sealed.OutputTokens ||
			mismatch.Charged.InputTokens != over.InputTokens || mismatch.Charged.OutputTokens != over.OutputTokens {
			t.Fatalf("her device keeps %+v of the charge %+v", mismatch, disputed)
		}
		shown.await(ctx, mismatch.RequestId)
		shown.requireStatus(ctx, mismatch)
		held := world.teepDispute(ctx, mismatch.RequestId)
		if held == nil || held.State != computemodel.ComputeDisputeStateOpen || held.NetworkId != networkId || held.ChargeId == nil || *held.ChargeId != disputed.ChargeId ||
			held.DeviceUnits.InputTokens != int64(sealed.InputTokens) || held.ProviderUnits.InputTokens != int64(over.InputTokens) {
			t.Fatalf("the charge is held as %+v", held)
		}
		world.reached("the held charge")

		// Step 3: the seller's record of the request, once it is read again, agrees with the machine. A person at
		// URnetwork settles the charge at it, by the two calls `sidecarctl compute adjust` makes, first with --refund and
		// --amount and then with --dispute and --uphold. Deciding again moves nothing more.
		sold := service.Calls()
		call := sold[len(sold)-1]
		record, err := service.Records().ByProviderRequestId(call.InvocationId)
		if err != nil || !service.Records().Drop(call.InvocationId) {
			t.Fatalf("the seller's record of the call: %v", err)
		}
		record.Usage, record.RequestId = call.Usage, mismatch.RequestId.Bytes()
		service.Records().Add(record)
		if record, err = service.Records().ByRequestId(mismatch.RequestId.Bytes()); err != nil || record.Usage.InputTokens != mismatch.Device.InputTokens || record.Usage.OutputTokens != mismatch.Device.OutputTokens {
			t.Fatalf("the seller's record by the request id: %+v, %v", record, err)
		}
		back := disputed.AmountNanoUsd - world.authority.units(userTeeUsage(record))
		if want := userTeepPrice(t, catalog, over) - userTeepPrice(t, catalog, sealed); back != want {
			t.Fatalf("the review returns %d nano-USD, wanted %d", back, want)
		}
		refund, err := computeledger.ComputeRefundCharge(world.env, ctx, ledger, &computeledger.ComputeRefundChargeRequest{
			NetworkId: &networkId, ChargeId: disputed.ChargeId, AmountNanoUsd: back, CostBackNanoUsd: back,
		})
		if err != nil || refund.Write == nil || !refund.Write.Written {
			t.Fatalf("return what the seller did not bill: %+v, %v", refund, err)
		}
		for number := range 2 {
			decided, err := computeledger.ComputeDecideDispute(world.env, ctx, ledger, mismatch.RequestId, true)
			if err != nil || decided.Decided != (number == 0) || decided.Dispute.State != computemodel.ComputeDisputeStateUpheld ||
				decided.Refund == nil || decided.Refund.Write == nil || decided.Refund.Write.Written {
				t.Fatalf("decide the dispute, time %d: %+v, %v", number+1, decided, err)
			}
		}
		world.bookNetworks(ctx, networkId)
		settled := int64(0)
		for _, row := range world.chargesByOperation(ctx, dana.device) {
			if row.ChargeId == disputed.ChargeId || row.SubjectRef == disputed.ChargeId {
				settled += row.AmountNanoUsd
			}
		}
		if want := userTeepPrice(t, catalog, sealed); settled != want {
			t.Fatalf("the disputed call came to %d nano-USD, wanted the sealed usage's %d", settled, want)
		}
		world.reached("the settled dispute")
		world.cutAt(ctx, 0, 1, dana)

		// Holds: the device's side is the sealed usage, whatever the broker reports. This one doubles an honest charge.
		world.lieTeep(broker, computetest.FakeBrokerFaultCharge)
		honest := charged(nil)
		world.lieTeep(broker)
		doubled := shown.mismatches()
		if honest.AmountNanoUsd != userTeepPrice(t, catalog, sealed) || len(doubled) != 2 || doubled[0].RequestId != honest.SubjectRef ||
			doubled[0].Device.InputTokens != sealed.InputTokens || doubled[0].Charged.InputTokens != 2*sealed.InputTokens {
			t.Fatalf("her device keeps %+v of a doubled charge", doubled[0])
		}
		shown.await(ctx, honest.SubjectRef)

		// Ten disputes a day are held; the next is only shown. None moves the catalog or stops the model.
		for number := len(doubled); number < ledger.DisputeNetworkDayMaxCount+1; number += 1 {
			shown.await(ctx, charged(over).SubjectRef)
		}
		mismatches = shown.mismatches()
		if len(mismatches) != ledger.DisputeNetworkDayMaxCount+1 {
			t.Fatalf("her device keeps %d mismatches, wanted %d", len(mismatches), ledger.DisputeNetworkDayMaxCount+1)
		}
		for index, kept := range mismatches {
			dispute := world.teepDispute(ctx, kept.RequestId)
			if past := index == 0; kept.Disputed == past || (dispute == nil) != past || past && !strings.Contains(kept.DisputeError, "dispute_limit") {
				t.Fatalf("dispute %d of the day is held %t (%q)", len(mismatches)-index, kept.Disputed, kept.DisputeError)
			}
		}
		if next := world.teepCatalog(ctx); next.Version != catalog.Version || !proto.Equal(next.Answer, catalog.Answer) {
			t.Fatalf("the disputes moved the catalog from %d to %d", catalog.Version, next.Version)
		}
		agent.requireServed(ctx, "Is the chandlery open?", "Until six.", userTeeRegion)
		world.reached("the day's disputes")

		// Step 4: she stops a call before its answer comes. The seller bills what it had made by then, and that is what she
		// pays. The hour the broker waits for the seller's record comes last, since the disputes above are counted by the UTC
		// day.
		stall := computetest.NewScriptedStall(0)
		defer stall.Release()
		world.scriptTurn(&computetest.FakeTeeTurn{Text: "Never shown.", Usage: sealed, Stall: stall})
		after := agent.send("Juniper canary: and the shackles?")
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatal("the machine never opened the call she stops")
		}
		opened := service.Calls()
		stopped := opened[len(opened)-1]
		nonce := sha256.Sum256([]byte(stopped.Nonce))
		early := &computetest.FakeInferenceUsage{InputTokens: 4100, OutputTokens: 37}
		service.Records().Add(&computetest.FakeUsageRecord{
			ProviderRequestId: stopped.InvocationId, ModelId: stopped.ModelId, InstanceId: stopped.InstanceId, NonceDigest: nonce[:], Usage: early, Started: stopped.Started,
		})
		dana.view.Abort(agent.id)
		if turn := agent.await(ctx, after); turn.answer != "" {
			t.Fatalf("the stopped call showed %q", turn.answer)
		}
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.bookNetworks(ctx, networkId)
		if !slices.ContainsFunc(slices.Collect(maps.Values(world.chargesByOperation(ctx, dana.device))), func(row *sidecar.ComputeChargeRow) bool {
			return row.AmountNanoUsd == userTeepPrice(t, catalog, early) && row.Units.OutputTokens == int64(early.OutputTokens)
		}) {
			t.Fatal("no charge is the stopped call's, as the seller billed it")
		}
		if still := shown.mismatches(); len(still) != len(mismatches) {
			t.Fatalf("her device keeps %d mismatches after a call it saw no usage of, wanted the %d before", len(still), len(mismatches))
		}
		world.reached("the stopped call")

		// Also: her device can check no charge against an answer with no usage inside, so the turn fails.
		if err := service.Script(&computetest.FakeTeeTurn{Text: "Osprey canary: unmetered.", UsageNone: true, RecordedUsage: sealed}); err != nil {
			t.Fatal(err)
		}
		unmetered := dana.newAgent("unmetered", userTeeModel, sidecar.HarnessHedgeOff)
		unmetered.awaitRefusal(ctx, unmetered.send("Juniper canary: how much is it?"), sidecar.InferErrorTeeUnverified, "the provider's answer sealed no usage")
		dana.requireTeepRefusalsRecorded(ctx, unmetered.runId)

		// Her record holds each answered call with its verified result, and none of the one she stopped. The unmetered
		// call was read above, by its refusal.
		kept := slices.DeleteFunc(dana.modelCalls(ctx), func(call *userTeeModelCall) bool { return call.runId == unmetered.runId })
		if answered := len(service.Calls()) - 2; len(kept) != answered {
			t.Fatalf("the record holds %d model calls, wanted the %d answered: %s", len(kept), answered, dana.recordState())
		}
		for _, call := range kept {
			world.requireTeepAttested(call.body, started)
		}

		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requireTeepSealed("Juniper canary", "Maple canary", "Osprey canary")
		world.requirePrivate(map[string]string{"TEEP-5 prompt": "Juniper canary", "TEEP-5 answer": "Maple canary", "TEEP-5 unmetered answer": "Osprey canary"})
	})
}

// TEEP-5's Also, where the gate and the canary refuse such a seller.
func TestE2eUserTeep5Canary(t *testing.T) {
	t.Skip("not run: the hourly provider canary is deferred (DESIGN-COMPUTE D-BAL-11, §19's prov-m12-04) and an operator records " +
		"E3 of G-PROV-chutes by hand, so nothing but her own device's refusal " +
		"(TestE2eUserTeep5) sees that an answer sealed no usage. Neither is an answer stopped partway: with whole answers alone " +
		"(QD-1832) she stops a call before any of its answer has come")
}
