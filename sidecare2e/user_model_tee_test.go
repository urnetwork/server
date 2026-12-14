//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-4 exercises the native policy gate, selected model, and recorded
// badge. The device-to-instance adapter and its evidence remain scripted.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/mcp"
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
	userTeeAnswer   = "The private TEE fixture answered."
	userTeePrompt   = "Answer the synthetic hardware fixture question."
	userTeeEvidence = "Private synthetic evidence from one fixture instance."
	userTeeInstance = "model-4-instance"
	userTeeKeyLabel = "scripted model-4 instance key"
	userTeeCharge   = 3000
)

// The enrolled device uses its confirmed TEE-only key and verified policy.
// A missing path, missing evidence, a lapsed ticket and withdrawal all refuse.
func TestE2eUserModel4(t *testing.T) {
	requireUserSdkFixture(t)
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		t.Skip("requires a native ur CLI at UR_START3_CLI")
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("UR_START3_CLI must be absolute")
	}
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		providerId := computeservice.ComputeProviderIdChutes
		gate, _ := computeservice.ComputeProviderGateOf(providerId)
		providers := computeservice.NewComputeProviderStore(db, world.settings.Providers)
		if _, err := providers.RecordGate(ctx, providerId, &computeservice.ComputeProviderGateResult{
			Gate: gate, Passed: true, By: "private fixture operator", Evidence: "scripted local provider",
		}, world.clock.Now()); err != nil {
			t.Fatalf("record the private deployment's provider gate: %v", err)
		}
		publishUserPolicyTeeListing(t, ctx, world)
		network := world.addNetwork(ctx, "dana-verified-model", 2, func(name string, settings *sidecar.SidecarSettings) {
			world.configureDevice(name, settings)
			settings.Attest.FetchBaseUrls = nil
		})
		owner := network.Owner()
		running := owner.Sidecar()
		world.awaitCaller(ctx, owner)
		vaultId, writer, reader := gatewaySessionRecords(t, ctx, world.World, network)
		identity := running.Identity()
		world.paidLot(ctx, identity.NetworkId, directFixtureFunding)
		world.ledger.allowNetwork(identity.NetworkId)
		clock := &directFixtureClock{}
		policy, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
			Release: world.policy, Clock: clock, Sources: []sidecar.ComputePolicySource{world.tickets},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		args := &sidecar.EnrolledDirectInferTestArgs{Device: running, Policy: policy.Gate, PolicyStore: policy.Store,
			BrokerHttp: world.apiClient(), ProviderRoots: world.provider.RootCAs(), Marks: directFixtureMarks{device: running},
			Egress: &directFixtureEgress{provider: world.provider, exitId: sidecar.NewId()}}
		install := func() sidecar.InferRouter {
			t.Helper()
			device, err := sidecar.NewEnrolledDirectInferForTest(args)
			if err == nil {
				err = device.InstallOnDevice()
			}
			if err != nil {
				t.Fatal(err)
			}
			return device.Router
		}
		router := install()
		cli := newUserModelPolicyCli(t, ctx, executable, running)
		cli.confirm(t, ctx, "set the models key?", "models", "set", "--tee-only=on")
		assertUserModelSettings(t, ctx, cli, true, nil)
		output, err := cli.command(ctx, executable, "models", "--json").CombinedOutput()
		listed := &sidecar.InferModelsListing{}
		if err != nil || json.Unmarshal(output, listed) != nil {
			t.Fatalf("the native TEE-only model list: %s, %v", output, err)
		}
		assertUserPolicyUnavailable(t, listed, directFixtureModel, userPolicyTeeOnlyText)
		assertUserModelPolicyRefusal(t, ctx, cli, router, directFixtureModel, "", sidecar.ComputeModelRuleTeeOnly, userPolicyTeeOnlyText)
		request := &sidecar.InferRequest{Model: userPolicyTee}
		if err := requireDirectInferError(t, router.Check(ctx, request), sidecar.InferErrorModelRefused, ""); !strings.Contains(err.Message, "no tee path") {
			t.Fatalf("the selected model without a TEE adapter: %v", err)
		}
		available := 0
		for _, entry := range listed.Entries {
			if entry.Unavailable != "" {
				continue
			}
			available += 1
			if entry.Name != userPolicyTee || entry.Kind != sidecar.InferCatalogKindTee || entry.Label != sidecar.ComputeLabelAp || !entry.Signed {
				t.Fatalf("the selected TEE model's signed name and label: %+v", entry)
			}
		}
		if available != 1 {
			t.Fatalf("the TEE-only list offered %d available models, want one", available)
		}

		path := newUserModelTeePath(t, ctx, clock)
		args.TeePath = path
		router = install()
		evidenceHash := sha256.Sum256([]byte(userTeeEvidence))
		keyHash := sha256.Sum256([]byte(userTeeKeyLabel))
		expected := &protocol.AttestationResult{
			Provider: userTeeProvider, Label: string(sidecar.ComputeLabelAp), Scheme: userTeeScheme, Cpu: sidecar.ComputePolicyCpuTdx,
			ProfileId: "chutes-tdx-computetest-1", ProfileReview: sidecar.ComputePolicyReviewReproduced, PolicyVersion: 1,
			EvidenceSha256: evidenceHash[:], KeySha256: keyHash[:], InstanceId: userTeeInstance, Verifier: "fixture",
			ProviderModelId: world.policy.Policy.Provider(userTeeProvider).ProviderModelId("testmodel"),
		}
		call := func(prompt string) (string, error) {
			output, err := runUserCliWithoutTty(cli.command(ctx, executable, "infer", "--model="+userPolicyTee, prompt))
			return strings.TrimSpace(string(output)), err
		}
		runId := checkUserModelTeeHarness(t, ctx, running, router, writer.Writer(), expected)
		gatewayRequest := checkUserModelTeeGateway(t, ctx, world, running, router, owner.Settings)
		if output, err := call("Ask the unavailable fixture instance."); err == nil ||
			!strings.Contains(output, "tee_unverified") || strings.Contains(output, userTeeAnswer) {
			t.Fatalf("the native terminal's missing-evidence refusal: %q, %v", output, err)
		}
		if path.invokes.Load() != 2 || len(path.provider.Calls()) != 4 {
			t.Fatal("the missing-evidence case sent an inference request or retried another path")
		}
		checkUserModelTeeRecords(t, ctx, vaultId, writer, reader, identity.SidecarId, runId, gatewayRequest, expected)
		clock.Advance(15 * 24 * time.Hour)
		if output, err := call("Ask after the current ticket expired."); err == nil || !strings.Contains(output, "freshness ticket lapsed") {
			t.Fatalf("the terminal's expired-ticket refusal: %q, %v", output, err)
		}
		withdrawUserModelTeePolicy(t, world, policy, clock)
		if output, err := call("Ask after the provider was withdrawn."); err == nil || !strings.Contains(output, "lists no TEE provider") {
			t.Fatalf("the terminal's signed provider-withdrawal refusal: %q, %v", output, err)
		}
		if path.invokes.Load() != 2 || len(path.provider.Calls()) != 4 || len(world.provider.Calls()) != 0 ||
			world.authorizeCount.Load() != 0 || world.signer.sign.Load() != 0 {
			t.Fatal("the expired or withdrawn policy reached evidence, inference or a different provider")
		}
		t.Log("two scripted attestation results reached the peer vault; three refused selections reached no inference provider")
	})
}

// Uses the existing enclave evidence script for this test's instance. It does
// not encode a Chutes quote, hardware proof or provider request protocol.
type userModelTeePath struct {
	provider *computetest.FakeScriptedEnclaveProvider
	clock    sidecar.Clock
	invokes  atomic.Int32
}

// Sets up one fixture instance that can serve two requests and then has no evidence.
func newUserModelTeePath(t testing.TB, ctx context.Context, clock sidecar.Clock) *userModelTeePath {
	t.Helper()
	match := computetest.FakeEnclaveVmMatch{Incarnation: 1, ShapeId: "fixture", ImageVersion: "fixture-v1"}
	proof := &computeservice.ComputeEvidence{Scheme: userTeeScheme, Document: []byte(userTeeEvidence)}
	provider := computetest.NewFakeScriptedEnclaveProvider(computetest.FakeScriptedEnclaveProviderArgs{
		Clock: clock, Scripts: []computetest.FakeEnclaveVmScript{{Match: match,
			Vm: &computeservice.ComputeVm{VmId: userTeeInstance, State: computeservice.ComputeVmRunning},
			Steps: []computetest.FakeEnclaveVmStep{
				{Operation: computetest.FakeEnclaveEvidence, Evidence: proof},
				{Operation: computetest.FakeEnclaveEvidence, Evidence: proof},
				{Operation: computetest.FakeEnclaveEvidence, Err: computeservice.ErrComputeNotOffered},
			},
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
	if call.Name != userPolicyTee || provider == nil || len(provider.Profiles) != 1 || call.Policy.ProfileRevoked(provider.Profiles[0].Id) {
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
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventStart})
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventAttestation, Attest: &protocol.AttestationResult{
		Provider: provider.Id, Label: string(provider.Label), Scheme: evidence.Scheme, Cpu: profile.Cpu,
		ProfileId: profile.Id, ProfileReview: profile.Review, PolicyVersion: call.Policy.Version, EvidenceSha256: evidenceHash[:],
		KeySha256: keyHash[:], InstanceId: userTeeInstance, VerifiedMillis: self.clock.Now().UnixMilli(), Verifier: "fixture",
		ProviderModelId: provider.ProviderModelId(call.Entry.Model),
	}})
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: userTeeAnswer})
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 36, OutputTokens: 6, ChargeNanoUsd: userTeeCharge}})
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

// The same enrolled router can serve a hosted harness through the real
// gateway and its recorder, using a private harness process identity.
func checkUserModelTeeGateway(t testing.TB, ctx context.Context, world *directComputeWorld, running *sidecar.Sidecar, router sidecar.InferRouter, settings *sidecar.SidecarSettings) string {
	t.Helper()
	processes := sidecartest.NewFakeProcessTable(world.clock)
	mcpSettings := mcp.NewMcpServerSettings(settings, sidecar.Version)
	mcpSettings.Processes = processes
	ports := sidecar.DefaultGatewaySettings()
	ports.PortFirst, ports.PortLast = 51000, 59000
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{StateDirectory: t.TempDir(), Settings: ports, Processes: processes})
	defer gateway.Close()
	hosts := &gatewaySessionNetwork{Sidecar: running, router: router}
	gateway.SetHosts(hosts)
	gateway.SetRunBinder(mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder())
	fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts})})
	defer fronts.Close()
	_, token := mintGatewaySession(t, ctx, gateway, processes, "dana-tee-gateway")
	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	request := &gatewaySessionRequest{
		url:   "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(gateway.Status().Port)) + "/v1/responses",
		token: token.Token, session: "dana-tee-fixture", key: "dana-tee-call",
		body: fmt.Sprintf(`{"model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}],"store":false}`, userPolicyTee, userTeePrompt),
	}
	reply := request.send(ctx, client, nil)
	var response struct {
		Id string `json:"id"`
	}
	if reply.err != nil || reply.status != http.StatusOK || !bytes.Contains(reply.body, []byte(userTeeAnswer)) ||
		json.Unmarshal(reply.body, &response) != nil || response.Id == "" {
		t.Fatalf("the local fixture gateway response: HTTP %d %s, %v", reply.status, reply.body, reply.err)
	}
	return response.Id
}

// Another device reads the route and the synthetic attestation from the
// actual sealed record rather than the router's emitted events.
func checkUserModelTeeRecords(t testing.TB, ctx context.Context, vaultId sidecar.Id, writer *sidecar.SidecarRecord, reader *sidecar.RecordReader,
	writerId, runId sidecar.Id, gatewayRequest string, expected *protocol.AttestationResult) {
	t.Helper()
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
		t.Fatal(err)
	}
	entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindModelCall)
	if len(entries) != 2 {
		t.Fatalf("the peer read %d model calls, want two accepted calls", len(entries))
	}
	seenHarness, seenGateway := false, false
	for _, entry := range entries {
		body := &protocol.ModelCallBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		header := entry.Header.Header
		if !bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) || body.GetModel() != userPolicyTee || body.GetProvider() != userTeeProvider ||
			body.GetRoute() != sidecar.RecordModelCallRouteTee || body.GetPlatform().GetEvidence() != sidecar.RecordModelEvidenceAttested ||
			body.GetPlatform().GetValue() != expected.ProfileId || body.GetInputTokens() != 36 || body.GetOutputTokens() != 6 ||
			body.GetReportedMicroUsd() != userTeeCharge/1000 {
			t.Fatalf("the peer's recorded model and badge: %v", body)
		}
		entryRunId, err := sidecar.IdFromBytes(header.GetRunId())
		if err != nil || entryRunId == (sidecar.Id{}) {
			t.Fatal("the accepted model call has no signed run id")
		}
		switch {
		case entryRunId == runId && body.GetRequestId() != gatewayRequest && !seenHarness:
			checkUserModelTeeAttestation(t, "the sealed Harness record", body.GetAttestation(), expected)
			seenHarness = true
		case entryRunId != runId && body.GetRequestId() == gatewayRequest && !seenGateway:
			checkUserModelTeeAttestation(t, "the sealed gateway record", body.GetAttestation(), expected)
			seenGateway = true
		default:
			t.Fatal("a peer record did not uniquely identify the Harness or gateway call")
		}
	}
	if !seenHarness || !seenGateway {
		t.Fatal("the peer did not read both the Harness and gateway's accepted model calls")
	}
}

// Offers a normally signed replacement policy and its current ticket. The
// provider's removal is visible even if the unsigned catalog still lists it.
func withdrawUserModelTeePolicy(t testing.TB, world *directComputeWorld, device *computetest.FakePolicyDevice, clock sidecar.Clock) {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(2)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	policy.Providers = slices.DeleteFunc(policy.Providers, func(provider *sidecar.ComputePolicyProvider) bool {
		return provider.Id == userTeeProvider
	})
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

// Two consented devices open the same member cache secret via EVS and its
// GKM device seals. Another person's device in that team derives its own.
func TestE2eUserModel4MemberCacheSalt(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.KeyResyncInterval = time.Second
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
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
		other := enrollUserModelTeeCacheMember(t, ctx, team, owner)
		for _, device := range []*sidecart3.T3Device{owner, peer, other} {
			if _, err := device.EvsClient(); err != nil {
				t.Fatal(err)
			}
			if err := device.Follower().Client().CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
		}
		read := func(device *sidecart3.T3Device) *sidecar.InferCacheKey {
			t.Helper()
			secret, err := device.Sidecar().InferCacheSecret()
			if err != nil {
				t.Fatal(err)
			}
			key, err := secret.Secret(ctx)
			if err != nil || key.Source() != sidecar.InferCacheSecretMember {
				t.Fatalf("%s did not open its member's sealed cache secret: %v (%v)", device.Name, key, err)
			}
			return key
		}
		ownerKey := read(owner)
		ownerConfig := owner.Follower().Client()
		if err := ownerConfig.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		state := owner.Follower().AclEngine().State()
		var cacheRepoId sidecar.Id
		for _, id := range state.RepoIds() {
			if repo := state.Repo(id); repo.GetKind() == protocol.RepoKind_REPO_KIND_SECRET && bytes.Equal(repo.GetOwnerMemberId(), team.Owner.MemberId.Bytes()) {
				cacheRepoId = id
				break
			}
		}
		if cacheRepoId == (sidecar.Id{}) {
			t.Fatal("the first device did not file its member's owner-bound secret repo")
		}
		awaitUserModelRunnerPolicy(t, ctx, peer.Sidecar(), ownerConfig.Pin().GetVersion())
		awaitWorldRepoKeys(t, ctx, world, team.WorldNetwork, cacheRepoId)
		peerKey, otherKey := read(peer), read(other)
		checkUserModelTeeCacheCopies(t, ctx, cacheRepoId, owner, peer)
		derive := func(key *sidecar.InferCacheKey, provider string) string {
			t.Helper()
			line, err := key.TeeSaltLine(provider)
			if err != nil || line == "" {
				t.Fatalf("the member's cache salt for %s did not derive: %v", provider, err)
			}
			return line
		}
		ownerSalt := derive(ownerKey, userTeeProvider)
		if ownerSalt != derive(peerKey, userTeeProvider) || ownerSalt == derive(otherKey, userTeeProvider) || ownerSalt == derive(ownerKey, "hippius") {
			t.Fatal("cache salts did not preserve same-member reuse and isolation by member and provider")
		}
	})
}

// The owner reads its authorized cache document and checks who received a
// sealed copy. The fixture need not attempt to open any other device's copy.
func checkUserModelTeeCacheCopies(t testing.TB, ctx context.Context, cacheRepoId sidecar.Id, owner, peer *sidecart3.T3Device) {
	t.Helper()
	evs, err := owner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	if _, err := evs.Repo(cacheRepoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "cache.json", MaxByteCount: 16 * 1024}, &raw); err != nil {
		t.Fatalf("read the owner's sealed cache document: %v", err)
	}
	var file sidecar.InferCacheFile
	if err := json.Unmarshal(raw.Bytes(), &file); err != nil {
		t.Fatal("the cache document did not decode")
	}
	ownerId, peerId := owner.Sidecar().Identity().SidecarId, peer.Sidecar().Identity().SidecarId
	if file.Format != 1 || file.DrawnBy != ownerId || len(file.Copies) != 2 {
		t.Fatal("the owner did not persist exactly two cache envelopes in its draw")
	}
	remaining := map[sidecar.Id]bool{ownerId: true, peerId: true}
	seenDigests := map[[sha256.Size]byte]bool{}
	for _, copy := range file.Copies {
		if copy == nil || !remaining[copy.SidecarId] || len(copy.Sealed) == 0 {
			t.Fatal("an envelope was empty or targeted a device outside the authorized pair")
		}
		digestBytes, err := hex.DecodeString(copy.ReaderKeySha256)
		if err != nil || len(digestBytes) != sha256.Size {
			t.Fatal("a cache envelope did not name a reader key digest")
		}
		digest := [sha256.Size]byte(digestBytes)
		if seenDigests[digest] {
			t.Fatal("the member's devices shared a reader key digest")
		}
		seenDigests[digest] = true
		delete(remaining, copy.SidecarId)
	}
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
