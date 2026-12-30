//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-11: the GPU states a device refuses before it seals anything, each by what NVIDIA's own answer found or by the device's
// own reading before NVIDIA is asked, and those it takes: a sound machine whose other GPUs are other customers', and a whole
// board, each with the sentences that are true of it.
package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// How many GPUs the seller's model uses, and how many its machines have, whose others other customers use.
	userTeeGpuCount        = 2
	userTeeGpuMachineCount = 8
	// A whole board of Hopper GPUs, and its NVSwitches.
	userTeeGpuBoardCount       = 8
	userTeeGpuBoardSwitchCount = 4
	// The driver on the seller's machines, which has the hole of CVE-2026-65152 (owner decision 1703).
	userTeeGpuDriver = "595.91.07"
)

const (
	// What the app and ur say beside a model whose machines have that driver, and on a run that used one.
	userTeeGpuDriverLine = "The graphics driver on the machines of Chutes has a known security hole. Until Chutes updates it, another customer on the same machine could use the hole to read your text."
	// The same beside a model that uses some of a machine's GPUs (owner decision 1705).
	userTeeGpuSharedLine = "Other customers may use other graphics cards in the same machine."
	// The same beside a model on whole boards of Hopper's, before a run and on it (CO-116).
	userTeeGpuLinksLine     = "Where the model runs on several GPUs, they may talk to each other unencrypted."
	userTeeGpuOpenLinksLine = "This machine’s GPUs talk to each other unencrypted."
)

// What TEE-11's and TEEP-1's worlds have for a seller whose machines have GPUs: the broker's tunnel opens NVIDIA's service
// at its one fixed name, which this world's own network answers.
func userTeeGpuEvidence(t testing.TB) *computetest.FakeTeeEvidenceSettings {
	t.Helper()
	nras, err := url.Parse(sidecar.DefaultAttestSettings().NrasUrl)
	if err != nil {
		t.Fatal(err)
	}
	evidence := computetest.DefaultFakeTeeEvidenceSettings()
	evidence.NrasHost, evidence.GpuDriverVersion = nras.Hostname(), userTeeGpuDriver
	return evidence
}

// Publishes a policy that admits the seller's machines with GPUs that are listed now: for each shape the topology and the
// floors that the evidence's driver and VBIOS stand at, as adjust leaves them.
func (self *userTeeWorld) publishGpuPolicy(adjust func(*sidecar.ComputePolicyProfile)) {
	self.t.Helper()
	self.publishPolicy(func(policy *sidecar.ComputePolicy) {
		for _, profile := range policy.Provider(self.seller.service.Slug()).Profiles {
			if 0 < profile.GpuCount && adjust != nil {
				adjust(profile)
			}
		}
	})
}

// Her app's picker and ur models say want of the GPUs of the seller's model, and nothing else.
func (self *userTeePerson) requireGpuNotes(ctx context.Context, model string, want ...string) {
	t := self.world.t
	t.Helper()
	encoded, err := self.app.Models().Picker("chat", true)
	if err != nil {
		t.Fatal(err)
	}
	picker := &sidecar.InferPicker{}
	if err := json.Unmarshal([]byte(encoded), picker); err != nil {
		t.Fatal(err)
	}
	row := picker.Entry(model)
	if row == nil {
		t.Fatalf("the picker does not list %s", model)
	}
	said := []string{}
	for _, note := range row.GpuNotes() {
		said = append(said, note.Text)
	}
	if !slices.Equal(said, want) {
		t.Fatalf("the picker says %q beside %s, wanted %q", said, model, want)
	}
	showUserTee(self.events.device, userTeePicker, strings.Join(said, "\n"))
	output := self.ur(ctx, "models", "--tee")
	for _, line := range want {
		if !strings.Contains(output, line) {
			t.Fatalf("ur models --tee does not say %q:\n%s", line, output)
		}
	}
}

// A result of the device's check of a machine names the count GPUs of model that its instance has, how they run together, and
// want, in the words every app and ur draw.
func requireUserTeeGpuSaid(t testing.TB, surface string, result *protocol.AttestationResult, model string, count int, topology string, want ...string) {
	t.Helper()
	if !slices.Equal(result.GetGpus(), slices.Repeat([]string{model}, count)) || !result.GetGpuDriverUnrepaired() || result.GetGpuTopology() != topology ||
		sidecar.AttestGpuNotesText(sidecar.AttestGpuNotes(result)) != strings.Join(want, " ") {
		t.Fatalf("%s says of the machine's GPUs: %v", surface, result)
	}
}

// The same of the shape that TEE-11's policy pins.
func requireUserTeeGpusSaid(t testing.TB, surface string, result *protocol.AttestationResult) {
	t.Helper()
	requireUserTeeGpuSaid(t, surface, result, "b200", userTeeGpuCount, "mpt", userTeeGpuDriverLine)
}

// A state of the seller's machines with GPUs.
type userTeeGpuState struct {
	name string
	// How many GPUs each instance has, and its machine; 0 for the model's own and its machines'.
	gpus    int
	machine int
	// Whether the machines answer with the same GPUs, and whether one gives its first GPU's report as every one's.
	shared bool
	twice  bool
	// The last GPU's, or the machine's own; neither for a sound machine.
	fault   computetest.FakeGpuFault
	wrapper computetest.FakeInstanceFault
	// What NVIDIA's service does with every question; empty for its own answer.
	nras computetest.FakeNrasFault
	// Whether the device asks NVIDIA about it, rather than see it itself, and the claims NVIDIA then does not hold true.
	asked  bool
	claims []string
	// Whether the policy refuses the shape itself, so the sound machine with the other two.
	policy bool
	// The check the device's refusal names.
	check string
}

// The seller's machines in state: a sound one, and two as state has them, each on a chip and with GPUs nobody has read
// before, so neither the device nor the broker's cache holds anything of theirs. What a run fetched of the last ones for its
// next call lapses with its nonces.
func (self *userTeeWorld) listGpuMachines(state *userTeeGpuState) []*computetest.FakeTeeInstance {
	self.t.Helper()
	or := func(count int, otherwise int) int {
		if count == 0 {
			return otherwise
		}
		return count
	}
	service := self.seller.service
	listed := service.Instances(userTeeModelId)
	machines := []*computetest.FakeTeeInstance{}
	for index := range 3 {
		args := &computetest.FakeTeeInstanceArgs{Id: fmt.Sprintf("%s-%d", state.name, index), Region: userTeeRegion, MachineGpuCount: userTeeGpuMachineCount}
		host, count := args.Id, userTeeGpuCount
		if 0 < index {
			count, args.MachineGpuCount = or(state.gpus, count), or(state.machine, args.MachineGpuCount)
			if state.shared {
				host = state.name
			}
		}
		for gpu := range count {
			if 0 < index && state.twice {
				gpu = 0
			}
			args.Gpus = append(args.Gpus, fmt.Sprintf("%s-gpu-%d", host, gpu))
		}
		instance, err := service.AddInstance(userTeeModelId, args)
		if err != nil {
			self.t.Fatal(err)
		}
		if 0 < index {
			faults := &computetest.FakeTeeInstanceFaults{}
			if state.fault != "" {
				faults.Gpu = map[string][]computetest.FakeGpuFault{args.Gpus[count-1]: {state.fault}}
			}
			if state.wrapper != "" {
				faults.Wrapper = []computetest.FakeInstanceFault{state.wrapper}
			}
			if err := instance.SetFaults(faults); err != nil {
				self.t.Fatal(err)
			}
			machines = append(machines, instance)
		}
	}
	for _, instance := range listed {
		instance.Withdraw()
	}
	self.seller.clock.Advance(service.Settings().NonceLifetime)
	return machines
}

// Two sound machines with GPUs of their own, of which nothing was read before, in place of every other of the seller's.
func (self *userTeeWorld) listSoundGpuMachines(name string) []*computetest.FakeTeeInstance {
	self.t.Helper()
	machines := self.listGpuMachines(&userTeeGpuState{name: name})
	for _, instance := range self.seller.service.Instances(userTeeModelId) {
		if !slices.Contains(machines, instance) {
			instance.Withdraw()
		}
	}
	return machines
}

// The device's own way out to the hardware vendors, which notes each host it looks up.
type userTeeHeardRoute struct {
	userTeeVendorRoute

	stateLock sync.Mutex
	hosts     []string
}

// See sidecar.ServiceEgressDialer.
func (self *userTeeHeardRoute) Session(ctx context.Context, args *sidecar.ServiceEgressDialArgs) (sidecar.ServiceEgressDialSession, error) {
	if _, err := self.userTeeVendorRoute.Session(ctx, args); err != nil {
		return nil, err
	}
	return &userTeeHeardSession{userTeeVendorRoute: self.userTeeVendorRoute, route: self}, nil
}

// Whether the route has reached host.
func (self *userTeeHeardRoute) heard(host string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Contains(self.hosts, host)
}

// One connection of that route, which adds each host it looks up to the route's.
type userTeeHeardSession struct {
	userTeeVendorRoute
	route *userTeeHeardRoute
}

// See sidecar.ServiceEgressDialSession.
func (self *userTeeHeardSession) Resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	self.route.stateLock.Lock()
	self.route.hosts = append(self.route.hosts, host)
	self.route.stateLock.Unlock()
	return self.userTeeVendorRoute.Resolve(ctx, host)
}

// NVIDIA is reached through the broker's tunnel and never from her address: neither its attestation service nor its OCSP
// responder.
func (self *userTeeWorld) requireNvidiaBehindBroker(route *userTeeHeardRoute) {
	self.t.Helper()
	settings := self.seller.evidence.AttestSettings()
	for _, base := range []string{settings.NrasUrl, settings.CollateralNvidiaOcspUrl} {
		parsed, err := url.Parse(base)
		if err != nil {
			self.t.Fatal(err)
		}
		if route.heard(parsed.Hostname()) {
			self.t.Fatalf("her device looked up %s from her own address", parsed.Hostname())
		}
		if base == settings.NrasUrl && !slices.ContainsFunc(self.seller.net.Calls(), func(call *computetest.FakeEvidenceNetCall) bool {
			return call.Lookup && call.Host == parsed.Hostname()
		}) {
			self.t.Fatal("the broker's tunnel never reached NVIDIA's service")
		}
	}
}

// What the app says and asks once text is refused, which she leaves there, or how the agent ended where it asks nothing.
func (self *userTeeAgent) refusal(ctx context.Context, text string) string {
	t := self.person.world.t
	t.Helper()
	after := self.send(text)
	events := self.person.events.until(ctx, self.id, after, sidecar.HarnessEventUiRequest, sidecar.HarnessEventAgentSettled)
	question := events[len(events)-1].UiRequest()
	if question == nil {
		turn := self.await(ctx, after)
		return fmt.Sprintf("no question, the answer %q and the failure %q", turn.answer, turn.failure)
	}
	if err := self.person.view.RespondUi(question.Id, `{"cancelled":true}`); err != nil {
		t.Fatal(err)
	}
	self.await(ctx, after)
	return question.Title + ": " + question.Message
}

// The seller's machines are two with sound GPUs, of which nothing was read before, and her agent is answered from one of
// them. NVIDIA found nothing against it, and the badge says what is true of its GPUs.
func (self *userTeePerson) requireGpuServed(ctx context.Context, agent *userTeeAgent, name string, text string, answer string) {
	world := self.world
	world.t.Helper()
	machines := world.listSoundGpuMachines(name)
	answered := len(world.seller.evidence.NrasCalls())
	for _, attestation := range agent.requireServed(ctx, text, answer, userTeeRegion).attestations {
		if !slices.ContainsFunc(machines, func(machine *computetest.FakeTeeInstance) bool { return machine.Id() == attestation.GetInstanceId() }) {
			world.t.Fatalf("%s: machine %s answered, wanted a sound one", name, attestation.GetInstanceId())
		}
		requireUserTeeGpusSaid(world.t, name+"'s badge", attestation)
	}
	calls := world.seller.evidence.NrasCalls()[answered:]
	if len(calls) == 0 || slices.ContainsFunc(calls, func(call *computetest.FakeNrasCall) bool {
		return call.Err != nil || !call.Passed || call.GpuCount != userTeeGpuCount
	}) {
		world.t.Fatalf("%s: NVIDIA was asked %d times, wanted sound GPUs each time", name, len(calls))
	}
	world.reached(name)
}

// Her agent and ur infer are refused while the seller's machines are in state, with one sound machine short of the two a
// call needs, and nothing is sent. NVIDIA found what the state is, over the nonce its machine's key and the device's
// challenge give. A state that does not hold fails the case, and the next is still tried.
func (self *userTeePerson) requireGpuRefused(ctx context.Context, agent *userTeeAgent, state *userTeeGpuState) {
	world := self.world
	t := world.t
	t.Helper()
	machines := world.listGpuMachines(state)
	service := world.seller.service
	reads, answered := len(service.EvidenceReads()), len(world.seller.evidence.NrasCalls())
	passed := 1
	if state.nras != "" || state.policy {
		// the sound machine's GPUs are asked about too, and held to the same policy
		passed = 0
	}
	if err := world.seller.evidence.HoldNras(state.nras); err != nil {
		t.Fatal(err)
	}
	defer world.seller.evidence.HoldNras("")
	refusal := fmt.Sprintf("verified %d of 3 independently listed TEE instances, need 2 (%s)", passed, state.check)
	sent, requests := world.sentCounts()
	said := map[string]string{"the app": agent.refusal(ctx, "File the harbor's lease.")}
	output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, "infer", "--model="+userTeeModel, "File the harbor's lease."))
	if err == nil {
		t.Errorf("%s: ur infer was answered", state.name)
	}
	said["ur infer"] = string(output)
	for surface, text := range said {
		if !strings.Contains(text, string(sidecar.InferErrorTeeUnverified)) || !strings.Contains(text, refusal) {
			t.Errorf("%s: %s says %q, wanted %s naming %q", state.name, surface, text, sidecar.InferErrorTeeUnverified, refusal)
		}
	}
	if nextSent, nextRequests := world.sentCounts(); nextSent != sent || nextRequests != requests {
		t.Errorf("%s: %d sealed requests and %d calls were sent", state.name, nextRequests-requests, nextSent-sent)
	}

	if state.fault != "" && service.GpuFaultCount(state.fault) == 0 || state.wrapper != "" && service.FaultCount(string(state.wrapper)) == 0 {
		t.Errorf("%s: no machine presented it", state.name)
	}
	nonces := []string{}
	for _, read := range service.EvidenceReads()[reads:] {
		for _, machine := range machines {
			nonces = append(nonces, hex.EncodeToString(computetest.FakeChutesGpuNonce(read.Nonce, machine.PublicKey())))
		}
	}
	// of the sound machine's GPUs NVIDIA is asked as well
	calls := slices.DeleteFunc(world.seller.evidence.NrasCalls()[answered:], func(call *computetest.FakeNrasCall) bool {
		return call.Fault == "" && call.Passed && !slices.Contains(nonces, call.Nonce)
	})
	gpus := state.gpus
	if gpus == 0 {
		gpus = userTeeGpuCount
	}
	if state.asked != (0 < len(calls)) {
		t.Errorf("%s: NVIDIA was asked %d times, wanted any %t", state.name, len(calls), state.asked)
	}
	for _, call := range calls {
		if call.Fault != state.nras {
			t.Errorf("%s: NVIDIA's service answered under %q, wanted %q", state.name, call.Fault, state.nras)
		}
		if state.nras == "" && (call.Err != nil || call.GpuCount != gpus || call.Passed != (len(state.claims) == 0) || !slices.Equal(call.Failed, state.claims) || !slices.Contains(nonces, call.Nonce)) {
			t.Errorf("%s: NVIDIA read %d GPUs of nonce %s, its own %t, failing %q, %v; wanted %d failing %q", state.name, call.GpuCount, call.Nonce,
				slices.Contains(nonces, call.Nonce), call.Failed, call.Err, gpus, state.claims)
		}
	}
	world.reached(state.name)
}

// See INTEGRATION.md, TEE-11.
func TestE2eUserTee11(t *testing.T) {
	gpu, measurement := sidecar.AttestCheckGpu, sidecar.AttestTeeCheckMeasurement
	unmatched := []string{"measres", "x-nvidia-gpu-vbios-rim-fetched", "x-nvidia-gpu-vbios-rim-measurements-available"}
	debug := append([]string{"dbgstat"}, unmatched...)
	states := []*userTeeGpuState{
		// Step 1: evidence made for another session, which her device reads itself.
		{name: "session", fault: computetest.FakeGpuFaultNonce, check: gpu},
		// Step 2: one report of two, one GPU's report as both, one GPU more than the model has, and a machine of four, whose
		// shape no profile measures.
		{name: "short", wrapper: computetest.FakeInstanceFaultGpuShort, check: gpu},
		{name: "twice", twice: true, check: gpu},
		{name: "three", gpus: userTeeGpuCount + 1, check: gpu},
		{name: "four", machine: 4, check: measurement},
		// Step 3: the modes, on the last GPU.
		{name: "hold", fault: computetest.FakeGpuFaultRimHold, asked: true, claims: []string{"x-nvidia-gpu-vbios-rim-cert-chain"}, check: gpu},
		{name: "devtools", fault: computetest.FakeGpuFaultDevTools, asked: true, claims: debug, check: gpu},
		{name: "debug", fault: computetest.FakeGpuFaultDebug, asked: true, claims: []string{"dbgstat"}, check: gpu},
		// Also: no mode signed, and an unsigned flag that says "on".
		{name: "flag", fault: computetest.FakeGpuFaultModeFlag, check: gpu},
	}
	runUserTee11(t, func(closing *caseClose) {
		// each refusal names the check it failed
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: filed.", "Filed too.", "Filed on one GPU.", "Filed there again.",
			string(sidecar.InferErrorTeeUnverified), "need 2 ("+gpu+")", "need 2 ("+measurement+")")
		closing.Screens().Says(userTeeLaptop, userTeePicker, userTeeGpuDriverLine, userTeeGpuSharedLine)
	}, func(ctx context.Context, world *userTeeWorld) {
		// the policy pins a machine of eight GPUs, whose driver and VBIOS stand at its floor, and two of them for the model
		world.listGpuMachines(&userTeeGpuState{name: "pinned"})
		world.publishGpuPolicy(nil)
		dana := world.addPerson(ctx, "user-tee-11-dana")
		route := &userTeeHeardRoute{userTeeVendorRoute: userTeeVendorRoute{net: world.seller.net}}
		if err := dana.running.InstallAttestCollateralEgressForTest(route, world.seller.net.RootCAs()); err != nil {
			world.t.Fatal(err)
		}
		sound := func(name string) { world.listGpuMachines(&userTeeGpuState{name: name}) }
		sound("plain")
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, "Juniper canary: file the lease.", "Maple canary: filed.", userTeeRegion)
		world.cutAt(ctx, 0, 3, dana)

		// a run of its own asks of these, since the first keeps the machines it began on
		asking := dana.newAgent("asking", userTeeModel, sidecar.HarnessHedgeOff)
		for _, state := range states[:5] {
			dana.requireGpuRefused(ctx, asking, state)
		}
		world.cutAt(ctx, 1, 3, dana)
		for _, state := range states[5:] {
			dana.requireGpuRefused(ctx, asking, state)
		}

		// Holds: every surface says what is true of the machines, before the run and on it.
		dana.requireGpuNotes(ctx, userTeeModel, userTeeGpuDriverLine, userTeeGpuSharedLine)
		onGpu := dana.newAgent("on-a-gpu", userTeeModel, sidecar.HarnessHedgeOff)
		dana.requireGpuServed(ctx, onGpu, "sound-gpu", "File it on a GPU.", "Filed on one GPU.")
		world.requireNvidiaBehindBroker(route)

		// The run goes on with machines that pass. A day on, her device reads the CPU vendor's collateral from her own
		// address, and still nothing of NVIDIA's.
		sound("again")
		agent.requireServed(ctx, "File it now.", "Filed.", userTeeRegion)
		world.seller.clock.Advance(25 * time.Hour)
		dana.fetchPolicy(ctx)
		dana.requireGpuRefused(ctx, asking, &userTeeGpuState{name: "next-day", fault: computetest.FakeGpuFaultDebug, asked: true, claims: []string{"dbgstat"}, check: gpu})
		dana.requireGpuServed(ctx, onGpu, "next-day-sound", "And once more.", "Filed there again.")
		intel, err := url.Parse(world.seller.evidence.AttestSettings().CollateralIntelPcsUrl)
		if err != nil {
			world.t.Fatal(err)
		}
		if !route.heard(intel.Hostname()) {
			world.t.Fatal("with the cache's copy over a day old her device did not ask Intel itself")
		}
		world.requireNvidiaBehindBroker(route)
		world.cutAt(ctx, 2, 3, dana)
		sound("last")
		agent.requireServed(ctx, "And the copy.", "Filed too.", userTeeRegion)

		world.requireScriptSpent(0)
		calls, onGpus := dana.modelCalls(ctx), 0
		for _, call := range calls {
			if call.runId == onGpu.runId {
				onGpus += 1
			}
			requireUserTeeGpusSaid(world.t, "the record", call.body.GetAttestation())
		}
		if len(calls) != 5 || onGpus != 2 {
			world.t.Fatalf("the record holds %d model calls, %d on a GPU, wanted the five answered and two: %s", len(calls), onGpus, dana.recordState())
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-11 prompt": "Juniper canary", "TEE-11 answer": "Maple canary"})
	})
}

// Runs one entry of TEE-11, in a world whose seller has B200s.
func runUserTee11(t *testing.T, declare func(*caseClose), run func(context.Context, *userTeeWorld)) {
	runUserTee11On(t, "b200", userTeeMachines(3), declare, run)
}

// The same in a world whose seller has machines with GPUs of model.
func runUserTee11On(t *testing.T, model string, machines []*computetest.FakeTeeInstanceArgs, declare func(*caseClose), run func(context.Context, *userTeeWorld)) {
	runUserTeeCase(t, 11, &userTeeWorldArgs{
		Instances: machines, FirstTokenP95: 2 * time.Second, SharedClock: true, GpuModel: model, Evidence: userTeeGpuEvidence(t),
		// A laptop that is awake renews its claim on a run every half minute. The runs' clock steps over each short wait and
		// over a day at once, which leaves no time for that. No renewal falls due inside the day's step either: the step also
		// ends the requests the store is answering, and a run whose renewal a hosted store fails is over (QD-2094).
		Harness: func(settings *sidecar.HarnessSettings) {
			settings.SessionClaimDuration, settings.SessionClaimMaxDuration = 48*time.Hour, 48*time.Hour
			settings.SessionClaimRenewAfter = 40 * time.Hour
		},
		Close: func(closing *caseClose) {
			leaveUserTeeChecks(closing, userTeeRecorded)
			declare(closing)
		},
	}, run)
}

// TEE-11's step 3, the VBIOS floor by its own name: a sound machine whose VBIOS the policy knows as HGX release 1.2.0 is
// refused, and the same one is taken as 1.2.1. NVIDIA says nothing against it either time.
func TestE2eUserTee11VbiosFloor(t *testing.T) {
	runUserTee11(t, func(closing *caseClose) {
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: filed.", string(sidecar.InferErrorTeeUnverified), "need 2 ("+sidecar.AttestCheckGpu+")")
	}, func(ctx context.Context, world *userTeeWorld) {
		world.listGpuMachines(&userTeeGpuState{name: "pinned"})
		release := func(name string) {
			world.publishGpuPolicy(func(profile *sidecar.ComputePolicyProfile) { profile.GpuVbiosReleases[0].Release = name })
		}
		release("1.2.0")
		dana := world.addPerson(ctx, "user-tee-11-floor")
		dana.requireGpuRefused(ctx, dana.newAgent("asking", userTeeModel, sidecar.HarnessHedgeOff),
			&userTeeGpuState{name: "release-1-2-0", asked: true, claims: []string{}, policy: true, check: sidecar.AttestCheckGpu})
		world.cutAt(ctx, 0, 1, dana)
		release("1.2.1")
		dana.fetchPolicy(ctx)
		dana.requireGpuServed(ctx, dana.newAgent("filing", userTeeModel, sidecar.HarnessHedgeOff), "release-1-2-1", "Juniper canary: file the lease.", "Maple canary: filed.")

		world.requireScriptSpent(0)
		if calls := dana.modelCalls(ctx); len(calls) != 1 {
			world.t.Fatalf("the record holds %d model calls, wanted the one answered: %s", len(calls), dana.recordState())
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-11 prompt": "Juniper canary", "TEE-11 answer": "Maple canary"})
	})
}

// TEE-11's step 4, one GPU identity behind two hosts: each host's evidence holds and NVIDIA finds nothing against either,
// and her device takes neither, since the GPU is in one of them at most. Hosts with a GPU of their own serve her.
func TestE2eUserTee11GpuBehindTwoHosts(t *testing.T) {
	runUserTee11(t, func(closing *caseClose) {
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: filed.", string(sidecar.InferErrorTeeUnverified), "need 2 ("+sidecar.AttestCheckGpuHost+")")
	}, func(ctx context.Context, world *userTeeWorld) {
		world.listGpuMachines(&userTeeGpuState{name: "pinned"})
		world.publishGpuPolicy(nil)
		dana := world.addPerson(ctx, "user-tee-11-hosts")
		dana.requireGpuRefused(ctx, dana.newAgent("asking", userTeeModel, sidecar.HarnessHedgeOff),
			&userTeeGpuState{name: "behind-two", shared: true, asked: true, claims: []string{}, check: sidecar.AttestCheckGpuHost})
		world.cutAt(ctx, 0, 1, dana)
		dana.requireGpuServed(ctx, dana.newAgent("filing", userTeeModel, sidecar.HarnessHedgeOff), "behind-one-each", "Juniper canary: file the lease.", "Maple canary: filed.")

		world.requireScriptSpent(0)
		if calls := dana.modelCalls(ctx); len(calls) != 1 {
			world.t.Fatalf("the record holds %d model calls, wanted the one answered: %s", len(calls), dana.recordState())
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-11 prompt": "Juniper canary", "TEE-11 answer": "Maple canary"})
	})
}

// TEE-11's step 5, Hopper's multi-GPU mode, allowed on a whole board and disclosed: her device reads from the reports of 8
// GPUs and 4 NVSwitches that they are one board, NVIDIA is asked about both, and the picker, the badge and her record say
// that they talk unencrypted.
func TestE2eUserTee11Ppcie(t *testing.T) {
	machines := userTeeMachines(2)
	for _, machine := range machines {
		for gpu := range userTeeGpuBoardCount {
			machine.Gpus = append(machine.Gpus, fmt.Sprintf("%s-gpu-%d", machine.Id, gpu))
		}
	}
	runUserTee11On(t, "h200", machines, func(closing *caseClose) {
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: filed.")
		closing.Screens().Says(userTeeLaptop, userTeePicker, userTeeGpuDriverLine, userTeeGpuLinksLine)
	}, func(ctx context.Context, world *userTeeWorld) {
		dana := world.addPerson(ctx, "user-tee-11-board")
		dana.requireGpuNotes(ctx, userTeeModel, userTeeGpuDriverLine, userTeeGpuLinksLine)
		agent := dana.newAgent("board", userTeeModel, sidecar.HarnessHedgeOff)
		for _, attestation := range agent.requireServed(ctx, "Juniper canary: file the lease.", "Maple canary: filed.", userTeeRegion).attestations {
			requireUserTeeGpuSaid(world.t, "the badge", attestation, "h200", userTeeGpuBoardCount, "ppcie", userTeeGpuDriverLine, userTeeGpuOpenLinksLine)
		}
		asked := map[string]int{}
		for _, call := range world.seller.evidence.NrasCalls() {
			if call.Err != nil || !call.Passed || call.GpuCount != map[string]int{"HOPPER": userTeeGpuBoardCount, "LS10": userTeeGpuBoardSwitchCount}[call.Architecture] {
				world.t.Fatalf("NVIDIA read %d devices of %s: %q, %v", call.GpuCount, call.Architecture, call.Failed, call.Err)
			}
			asked[call.Architecture] += 1
		}
		// a check asks about the GPUs first, and one that was still going when the call ended has asked about no switches yet
		if asked["LS10"] < len(machines) || asked["HOPPER"] < asked["LS10"] {
			world.t.Fatalf("NVIDIA was asked %v, wanted the switches of each board with its GPUs", asked)
		}
		world.cutAt(ctx, 0, 1, dana)

		world.requireScriptSpent(0)
		calls := dana.modelCalls(ctx)
		if len(calls) != 1 {
			world.t.Fatalf("the record holds %d model calls, wanted the one answered: %s", len(calls), dana.recordState())
		}
		requireUserTeeGpuSaid(world.t, "the record", calls[0].body.GetAttestation(), "h200", userTeeGpuBoardCount, "ppcie", userTeeGpuDriverLine, userTeeGpuOpenLinksLine)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-11 prompt": "Juniper canary", "TEE-11 answer": "Maple canary"})
	})
}
