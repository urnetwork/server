//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-4 exercises the native policy gate, selected model, and recorded
// badge. The device-to-instance adapter and its evidence remain scripted.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	userTeeScheme   = "fixture-tee-v1"
	userTeeProvider = "chutes"
	// How many GPUs a model of the fake policy's Chutes line uses, which a change that puts a model on another pin names.
	userTeeModelGpuCount = 1
	userTeeAnswer        = "The private TEE fixture answered."
	userTeePrompt        = "Answer the synthetic hardware fixture question."
	userTeeEvidence      = "Private synthetic evidence from one fixture instance."
	userTeeInstance      = "model-4-instance"
	userTeeKeyLabel      = "scripted model-4 instance key"
	userTeeCharge        = 3000
)

// Uses the existing enclave evidence script for this test's instance. It does
// not encode a Chutes quote, hardware proof or provider request protocol.
type userModelTeePath struct {
	provider *computetest.FakeScriptedEnclaveProvider
	clock    sidecar.Clock
	invokes  atomic.Int32
	// what it serves beside userPolicyTee
	names []string
	// the request id of the last call it served
	served atomic.Pointer[sidecar.Id]
}

// Sets up one fixture instance that can serve two requests and then has no evidence.
func newUserModelTeePath(t testing.TB, ctx context.Context, clock sidecar.Clock) *userModelTeePath {
	t.Helper()
	return newUserModelTeePathOf(t, ctx, clock, 2)
}

// The same for requestCount requests.
func newUserModelTeePathOf(t testing.TB, ctx context.Context, clock sidecar.Clock, requestCount int) *userModelTeePath {
	t.Helper()
	match := computetest.FakeEnclaveVmMatch{Incarnation: 1, ShapeId: "fixture", ImageVersion: "fixture-v1"}
	proof := &computeservice.ComputeEvidence{Scheme: userTeeScheme, Document: []byte(userTeeEvidence)}
	steps := slices.Repeat([]computetest.FakeEnclaveVmStep{{Operation: computetest.FakeEnclaveEvidence, Evidence: proof}}, requestCount)
	steps = append(steps, computetest.FakeEnclaveVmStep{Operation: computetest.FakeEnclaveEvidence, Err: computeservice.ErrComputeNotOffered})
	provider := computetest.NewFakeScriptedEnclaveProvider(computetest.FakeScriptedEnclaveProviderArgs{
		Clock: clock, Scripts: []computetest.FakeEnclaveVmScript{{Match: match,
			Vm:    &computeservice.ComputeVm{VmId: userTeeInstance, State: computeservice.ComputeVmRunning},
			Steps: steps,
		}},
	})
	if _, err := provider.CreateVm(ctx, &computeservice.ComputeVmSpec{Incarnation: match.Incarnation, ShapeId: match.ShapeId, ImageVersion: match.ImageVersion}); err != nil {
		t.Fatal(err)
	}
	return &userModelTeePath{provider: provider, clock: clock}
}

// Consumes only known private fixture evidence and emits its scoped synthetic
// result before generation. The enrolled router has already checked policy.
func (self *userModelTeePath) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	refuse := func() error {
		return &sidecar.InferError{Code: sidecar.InferErrorTeeUnverified, Model: call.Name, Message: "the fixture instance did not supply its evidence"}
	}
	provider := call.Policy.Provider(call.Entry.Provider)
	if call.Name != userPolicyTee && !slices.Contains(self.names, call.Name) || provider == nil || len(provider.Profiles) != 1 || call.Policy.ProfileRevoked(provider.Profiles[0].Id) {
		return refuse()
	}
	evidence, err := self.provider.VmEvidence(ctx, userTeeInstance, nil)
	if err != nil || evidence == nil || evidence.Scheme != userTeeScheme || !bytes.Equal(evidence.Document, []byte(userTeeEvidence)) {
		return refuse()
	}
	profile := provider.Profiles[0]
	evidenceHash := sha256.Sum256(evidence.Document)
	keyHash := sha256.Sum256([]byte(userTeeKeyLabel))
	self.invokes.Add(1)
	// as the shipped path does, it draws the call's own request id, which the call's record names (DESIGN-COMPUTE.md 6.8)
	requestId := sidecar.NewId()
	self.served.Store(&requestId)
	emitOf := func(event *sidecar.InferEvent) { emit(sidecar.InferEventOfRequestForTest(event, requestId)) }
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventStart})
	emitOf(&sidecar.InferEvent{Kind: sidecar.InferEventAttestation, Attest: &protocol.AttestationResult{
		Provider: provider.Id, Label: string(provider.Label), Scheme: evidence.Scheme, Cpu: profile.Cpu,
		ProfileId: profile.Id, ProfileReview: profile.Review, PolicyVersion: call.Policy.Version, EvidenceSha256: evidenceHash[:],
		KeySha256: keyHash[:], InstanceId: userTeeInstance, VerifiedMillis: self.clock.Now().UnixMilli(), Verifier: "fixture",
		ProviderModelId: provider.ProviderModelId(call.Entry.Model),
	}})
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: userTeeAnswer})
	emitOf(&sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 36, OutputTokens: 6, ChargeNanoUsd: userTeeCharge}})
	return nil
}

// Displays the scripted attestation and answer through the real Harness
// event renderer. The result must arrive before the first content delta.
func checkUserModelTeeHarness(t testing.TB, ctx context.Context, running *sidecar.Sidecar, router sidecar.InferRouter, writer sidecar.RecordWriter,
	expected *protocol.AttestationResult) sidecar.Id {
	t.Helper()
	journal, err := running.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Writer: writer, Runs: runs, Version: sidecar.Version, Catalog: router.Catalog,
	})
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: router, Journal: sources.Journal, Runs: runs, WorkspaceParent: t.TempDir(),
		Skill: computeTeeFixtureSkill{}, Tools: map[string]*sidecar.HarnessToolSpec{}, Observer: sources.Observer,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()
	sources.Bind(harness)
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-tee", Model: userPolicyTee})
	if err != nil {
		t.Fatal(err)
	}
	step, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	events := make(chan *sidecar.HarnessEvent, 128)
	remove := agent.Subscribe(func(event *sidecar.HarnessEvent) {
		select {
		case events <- event:
		case <-step.Done():
		}
	})
	defer remove()
	registry, err := running.ComputeDisclosureRegistry()
	if err != nil {
		t.Fatal(err)
	}
	var screen bytes.Buffer
	renderer := sidecar.NewHarnessTerminalRenderer(&sidecar.HarnessTerminalRendererArgs{Out: &screen, Disclosures: registry.HarnessTexts("en")})
	if err := agent.Prompt(step, userTeePrompt, nil); err != nil {
		t.Fatal(err)
	}
	seenBadge, seenTextDelta := false, false
	for {
		select {
		case event := <-events:
			switch event.Type {
			case sidecar.HarnessEventAttestation:
				result := &protocol.AttestationResult{}
				if err := protojson.Unmarshal(event.Field("result"), result); err != nil {
					t.Fatalf("decode the Harness's synthetic badge: %v", err)
				}
				checkUserModelTeeAttestation(t, "the Harness badge", result, expected)
				seenBadge = true
			case sidecar.HarnessEventMessageUpdate:
				if update := event.AssistantMessageEvent(); update != nil && update.Delta != "" {
					if !seenBadge {
						t.Fatal("a content delta arrived before its attestation badge")
					}
					seenTextDelta = seenTextDelta || update.Type == sidecar.HarnessAssistantEventTextDelta
				}
			case sidecar.HarnessEventMessageEnd:
				if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && !seenBadge {
					t.Fatal("the answer arrived before its attestation badge")
				}
			case sidecar.HarnessEventAgentSettled:
				if !seenBadge || !seenTextDelta || !strings.Contains(screen.String(), userTeeAnswer) || !strings.Contains(screen.String(), "provider trusted") {
					t.Fatalf("the terminal badge and fixture answer: %s", &screen)
				}
				if err := agent.WaitForIdle(step); err != nil {
					t.Fatal(err)
				}
				return agent.Run().Id()
			}
			renderer.Render(step, event)
		case <-step.Done():
			t.Fatalf("wait for the selected TEE model's Harness answer: %v", step.Err())
		}
	}
}

// Checks each consumer against the fixed fixture evidence and the signed model id.
func checkUserModelTeeAttestation(t testing.TB, surface string, attestation, expected *protocol.AttestationResult) {
	t.Helper()
	if attestation.GetVerifiedMillis() <= 0 {
		t.Fatalf("%s did not keep the fixture verification time", surface)
	}
	observed := proto.Clone(attestation).(*protocol.AttestationResult)
	observed.VerifiedMillis = 0
	if !proto.Equal(observed, expected) {
		t.Fatalf("%s recorded different synthetic evidence: got %v, want %v", surface, observed, expected)
	}
}

// Offers a normally signed replacement policy and its current ticket. The
// provider's removal is visible even if the unsigned catalog still lists it.
func withdrawUserModelTeePolicy(t testing.TB, world *directComputeWorld, device *computetest.FakePolicyDevice, clock sidecar.Clock,
	version uint64, edit func(policy *sidecar.ComputePolicy)) {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(version)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	policy.Providers = slices.DeleteFunc(policy.Providers, func(provider *sidecar.ComputePolicyProvider) bool {
		return provider.Id == userTeeProvider
	})
	if edit != nil {
		edit(policy)
	}
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, SignedAt: clock.Now(), Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := device.Store.Offer(signed.Document, signed.Signature); err != nil {
		t.Fatal(err)
	}
	if _, err := device.Gate.OfferTicket(batch.Tickets[0].File); err != nil {
		t.Fatal(err)
	}
}

// QD-1653 gives each independent run its own salt. The same member's
// devices have separate keepers, even when given the same run id.
func TestE2eUserModel4MemberCacheSalt(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-4", "default")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "MODEL-4", nil)
	closing.leaveOut("the case calls no model: it reads what each device would salt a call's cache with", sidecartest.CaseCheckOnce,
		sidecartest.CaseCheckMoney, sidecartest.CaseCheckRecord, sidecartest.CaseCheckScreen)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything in the case, whose keys are looked for all the same"
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.CaseClose = closing
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.KeyResyncInterval = time.Second
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 3*time.Minute)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "dana-model-cache"
		teamSettings.Tags = nil
		teamSettings.OwnerDeviceCount = 2
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		devices := team.Owner.Devices()
		owner, peer := devices[0], devices[1]
		// a chaos run loses gkm's answer to the key Cleo's device registers, and it still gets a keeper of its own
		registered := stock.Disturb(t, world, 0, 1, userLostReaderKey())
		other := enrollUserModelTeeCacheMember(t, ctx, team, owner)
		for _, device := range []*sidecart3.T3Device{owner, peer, other} {
			if _, err := device.EvsClient(); err != nil {
				t.Fatal(err)
			}
			if err := device.Follower().Client().CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
		}
		registered()
		before := owner.Follower().AclEngine().State().RepoIds()
		run, independent := sidecar.NewId(), sidecar.NewId()
		binding := &sidecar.InferBinding{GrantId: sidecar.NewId()}
		read := func(device *sidecart3.T3Device, runId *sidecar.Id, model string) string {
			t.Helper()
			request := sidecar.InferRequest{Model: model, RunId: runId, Binding: binding}
			const system = "Check model readiness."
			return computeFixtureCacheSalt(t, device, request, system, system)
		}
		first := read(owner, &run, userPolicyTee)
		if read(owner, &run, directFixtureModel) != first {
			t.Fatal("switching the run from the TEE model to the direct model changed its salt")
		}
		seen := map[string]bool{first: true}
		for _, line := range []string{
			read(owner, &independent, userPolicyTee),
			read(peer, &run, userPolicyTee),
			read(other, &run, userPolicyTee),
		} {
			if seen[line] {
				t.Fatal("independent runs or devices shared a cache salt")
			}
			seen[line] = true
		}
		// With no run, even a salt-shaped first line must stay ordinary text.
		system := first + "\nCheck model readiness."
		for range 2 {
			line := computeFixtureCacheSalt(t, owner, sidecar.InferRequest{Model: userPolicyTee}, system, system)
			if seen[line] {
				t.Fatal("a call outside a run reused a cache salt")
			}
			seen[line] = true
		}
		if read(owner, &run, userPolicyTee) != first {
			t.Fatal("the owner's run lost its salt after unrelated calls")
		}

		// No member secret is distributed for cache reuse. Leave any existing
		// secret repos alone and check that these calls created none for the owner.
		if err := owner.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		state := owner.Follower().AclEngine().State()
		for _, id := range state.RepoIds() {
			repo := state.Repo(id)
			if !slices.Contains(before, id) && repo.GetKind() == protocol.RepoKind_REPO_KIND_SECRET &&
				bytes.Equal(repo.GetOwnerMemberId(), team.Owner.MemberId.Bytes()) {
				t.Fatal("cache salting created an owner-bound secret repo")
			}
		}
		closing.finish(ctx, t)
		stock.Complete()
	})
}

// Enrolls another consented member in the same team using its ordinary invitation.
func enrollUserModelTeeCacheMember(t testing.TB, ctx context.Context, team *WorldTeam, owner *sidecart3.T3Device) *sidecart3.T3Device {
	t.Helper()
	person, err := team.world.NewPerson(ctx, "cleo-model-cache")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "cleo-cache-device", Count: 1, Root: member.Root, MemberId: member.MemberId})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatal(err)
	}
	return devices[0]
}
