//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-11: the GPU states a device refuses before it seals anything, each by what NVIDIA's own answer found or before NVIDIA is
// asked.
package sidecare2e

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How many GPUs the seller's largest machines have.
const userTeeGpuCount = 8

// A state of the seller's machines with GPUs.
type userTeeGpuState struct {
	name string
	gpus int
	// The last GPU's, or the machine's own; neither for a sound machine.
	fault   computetest.FakeGpuFault
	wrapper computetest.FakeInstanceFault
	// Whether the device asks NVIDIA about it, and the claims NVIDIA then does not hold true.
	asked  bool
	claims []string
	// The check the device's refusal names.
	check string
}

// The seller's machines in state: one with no GPU, which is sound, and two with GPUs, each on a chip and with GPUs nobody
// has read before, so neither the device nor the broker's cache holds anything of theirs. What a run fetched of the last
// ones for its next call lapses with its nonces.
func (self *userTeeWorld) listGpuMachines(state *userTeeGpuState) []*computetest.FakeTeeInstance {
	self.t.Helper()
	service := self.seller.service
	listed := service.Instances(userTeeModelId)
	machines := []*computetest.FakeTeeInstance{}
	for index := range 3 {
		args := &computetest.FakeTeeInstanceArgs{Id: fmt.Sprintf("%s-%d", state.name, index), Region: userTeeRegion}
		if 0 < index {
			for gpu := range state.gpus {
				args.Gpus = append(args.Gpus, fmt.Sprintf("%s-gpu-%d", args.Id, gpu))
			}
		}
		instance, err := service.AddInstance(userTeeModelId, args)
		if err != nil {
			self.t.Fatal(err)
		}
		if 0 < len(args.Gpus) {
			faults := &computetest.FakeTeeInstanceFaults{}
			if state.fault != "" {
				faults.Gpu = map[string][]computetest.FakeGpuFault{args.Gpus[state.gpus-1]: {state.fault}}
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
	refusal := fmt.Sprintf("verified 1 of 3 independently listed TEE instances, need 2 (%s)", state.check)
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
	calls := world.seller.evidence.NrasCalls()[answered:]
	if state.asked != (0 < len(calls)) {
		t.Errorf("%s: NVIDIA was asked %d times, wanted any %t", state.name, len(calls), state.asked)
	}
	for _, call := range calls {
		if call.Err != nil || call.GpuCount != state.gpus || call.Passed != (len(state.claims) == 0) || !slices.Equal(call.Failed, state.claims) || !slices.Contains(nonces, call.Nonce) {
			t.Errorf("%s: NVIDIA read %d GPUs of nonce %s, its own %t, failing %q, %v; wanted %d failing %q", state.name, call.GpuCount, call.Nonce,
				slices.Contains(nonces, call.Nonce), call.Failed, call.Err, state.gpus, state.claims)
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
		// Step 1: evidence made for another session.
		{name: "session", gpus: 1, fault: computetest.FakeGpuFaultNonce, asked: true, claims: []string{"x-nvidia-gpu-attestation-report-nonce-match"}, check: gpu},
		// Step 2: seven reports of eight, and a machine of four GPUs, whose shape no profile measures.
		{name: "seven", gpus: userTeeGpuCount, wrapper: computetest.FakeInstanceFaultGpuShort, check: gpu},
		{name: "four", gpus: 4, check: measurement},
		// Step 3: the modes, on the last GPU of one and of eight.
		{name: "hold", gpus: 1, fault: computetest.FakeGpuFaultRimHold, asked: true, claims: []string{"x-nvidia-gpu-vbios-rim-cert-chain"}, check: gpu},
		{name: "devtools", gpus: userTeeGpuCount, fault: computetest.FakeGpuFaultDevTools, asked: true, claims: debug, check: gpu},
		{name: "debug", gpus: 1, fault: computetest.FakeGpuFaultDebug, asked: true, claims: []string{"dbgstat"}, check: gpu},
		// Also: the legacy evidence's unsigned flag says "on".
		{name: "flag", gpus: 1, fault: computetest.FakeGpuFaultModeFlag, asked: true, claims: unmatched, check: gpu},
	}
	nras, err := url.Parse(sidecar.DefaultAttestSettings().NrasUrl)
	if err != nil {
		t.Fatal(err)
	}
	evidence := computetest.DefaultFakeTeeEvidenceSettings()
	// the broker's tunnel opens NVIDIA's service at its one fixed name, which this world's own network answers
	evidence.NrasHost = nras.Hostname()
	runUserTeeCase(t, 11, &userTeeWorldArgs{
		Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, SharedClock: true, GpuModel: "h100", Evidence: evidence,
		// A laptop that is awake renews its claim on a run every half minute. The runs' clock steps over each short wait and
		// over a day at once, which leaves no time for that. No renewal falls due inside the day's step either: the step also
		// ends the requests the store is answering, and a run whose renewal a hosted store fails is over (QD-2094).
		Harness: func(settings *sidecar.HarnessSettings) {
			settings.SessionClaimDuration, settings.SessionClaimMaxDuration = 48*time.Hour, 48*time.Hour
			settings.SessionClaimRenewAfter = 40 * time.Hour
		},
		Close: func(closing *caseClose) {
			leaveUserTeeChecks(closing, userTeeRecorded)
			// each refusal names the check it failed
			closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: filed.", "Filed too.", string(sidecar.InferErrorTeeUnverified), "need 2 ("+gpu+")", "need 2 ("+measurement+")")
		},
	}, func(ctx context.Context, world *userTeeWorld) {
		// the policy pins a machine of one GPU and one of eight, whose driver and VBIOS stand at its floor
		for _, gpus := range []int{1, userTeeGpuCount} {
			world.listGpuMachines(&userTeeGpuState{name: fmt.Sprintf("pinned-%d", gpus), gpus: gpus})
		}
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			world.seller.evidence.ApplyGpuPolicy(policy)
			for _, profile := range policy.Provider(world.seller.service.Slug()).Profiles {
				switch profile.GpuCount {
				case 0:
					continue
				case 1:
					profile.GpuTopology = "single"
				default:
					profile.GpuTopology = "ppcie"
				}
				profile.GpuDriverMin = "570.86.15"
				profile.GpuVbiosReleases = []*sidecar.ComputePolicyGpuVbiosRelease{{Version: "97.00.88.00.0f", Release: "1.8.0"}}
			}
		})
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
		for _, state := range states[:3] {
			dana.requireGpuRefused(ctx, asking, state)
		}
		world.cutAt(ctx, 1, 3, dana)
		for _, state := range states[3:] {
			dana.requireGpuRefused(ctx, asking, state)
		}

		// Holds: NVIDIA finds nothing wrong with these machines, and their CPUs' report data covers none of their GPUs'
		// reports, so nothing says the GPUs are the machines' own.
		for _, gpus := range []int{1, userTeeGpuCount} {
			dana.requireGpuRefused(ctx, asking, &userTeeGpuState{name: fmt.Sprintf("uncovered-%d", gpus), gpus: gpus, asked: true, claims: []string{}, check: gpu})
		}
		world.requireNvidiaBehindBroker(route)

		// The run goes on with machines that pass. A day on, her device reads the CPU vendor's collateral from her own
		// address, and still nothing of NVIDIA's.
		sound("again")
		agent.requireServed(ctx, "File it now.", "Filed.", userTeeRegion)
		world.seller.clock.Advance(25 * time.Hour)
		dana.fetchPolicy(ctx)
		dana.requireGpuRefused(ctx, asking, &userTeeGpuState{name: "next-day", gpus: 1, asked: true, claims: []string{}, check: gpu})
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
		if calls := dana.modelCalls(ctx); len(calls) != 3 {
			world.t.Fatalf("the record holds %d model calls, wanted the three answered: %s", len(calls), dana.recordState())
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-11 prompt": "Juniper canary", "TEE-11 answer": "Maple canary"})
	})
}

// TEE-11's step 3, the VBIOS floor by its own name.
func TestE2eUserTee11VbiosFloor(t *testing.T) {
	t.Skip("not run: no machine's evidence reaches the VBIOS floor. Chutes' TDX report data covers its certificate, nonce and E2E key and " +
		"no GPU report's hash, and no scheme sets attestBinding.gpuReports, so verifyGpuPlacement refuses every machine with GPUs " +
		"before it compares versions, at HGX release 1.7.1 and at 1.8.0 alike (QD-2142; TestE2eUserTee11's uncovered machines). " +
		"The comparison itself is held by sidecar's attest_gpu_placement_test.go")
}

// TEE-11's step 4, one GPU identity behind two hosts.
func TestE2eUserTee11GpuBehindTwoHosts(t *testing.T) {
	t.Skip("not run: AttestPassCache notes a GPU seen on another chip (GpuSeenOnOtherChip) only between passes that hold GPUs, and " +
		"no machine with GPUs passes in any build (QD-2142). Nothing outside unit tests reads the note either: no staging client " +
		"compares hosts, and neither the app, ur nor the support log shows it")
}

// TEE-11's step 5, Hopper's multi-GPU mode, allowed and disclosed.
func TestE2eUserTee11Ppcie(t *testing.T) {
	t.Skip("not run: no machine with GPUs passes in any build (QD-2142), and nothing measures a machine's topology: " +
		"AttestGpuClaims.topology is set by no verifier, since no NRAS claim says it and M15's local verifier (ATTEST-M15-02) is not " +
		"built. AttestPass.GpuWarning, the disclosure's line, has no caller outside its unit test")
}
