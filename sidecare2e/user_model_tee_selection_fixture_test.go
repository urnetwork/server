//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Exercises selection and fail-closed dispatch on the enrolled router with
// a private policy root, catalog deployment and scripted attestation.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

// The native settings gate stays on across a missing adapter, unavailable
// evidence, recovery, and authoritative policy withdrawal. Only the recovered
// scripted selection generates and files a signed call.
func TestE2eModel4ScriptedTeeSelection(t *testing.T) {
	runUserModel4SelectionFixture(t, func(t testing.TB, ctx context.Context, fixture *userModel4SelectionFixture) {
		fixture.requireCliRefusal(t, ctx, userPolicyTee, sidecar.InferErrorModelRefused, "no tee path")
		fixture.requireNoSpend(t, ctx)

		path := fixture.newPath(t, ctx, computeservice.ErrComputeNotOffered, nil)
		router := fixture.install(t, path)
		fixture.requireCliRefusal(t, ctx, directFixtureModel, sidecar.InferErrorModelRefused, userPolicyTeeOnlyText)
		fixture.requireCliRefusal(t, ctx, userPolicyTee, sidecar.InferErrorTeeUnverified, "did not supply its evidence")
		checkUserModel4EvidenceTrace(t, path, 0, computeservice.ErrComputeNotOffered)
		if entries := fixture.readCalls(t, ctx); len(entries) != 0 {
			t.Fatalf("the peer read %d model calls before acceptance", len(entries))
		}
		fixture.requireNoSpend(t, ctx)

		runId := checkUserModelTeeHarness(t, ctx, fixture.owner.Sidecar(), router, fixture.writer.Writer(), fixture.expected)
		checkUserModel4EvidenceTrace(t, path, 1, computeservice.ErrComputeNotOffered, nil)
		entries := fixture.readCalls(t, ctx)
		if len(entries) != 1 {
			t.Fatalf("the peer read %d model calls after one successful fixture selection", len(entries))
		}
		fixture.checkRecord(t, entries[0], &runId)

		withdrawUserModelTeePolicy(t, fixture.world, fixture.policy, fixture.clock, 2, nil)
		fixture.requireCliRefusal(t, ctx, userPolicyTee, sidecar.InferErrorModelRefused, userModel4Unlisted)
		checkUserModel4EvidenceTrace(t, path, 1, computeservice.ErrComputeNotOffered, nil)
		after := fixture.readCalls(t, ctx)
		if len(after) != 1 || after[0].Leaf != entries[0].Leaf || !bytes.Equal(after[0].SignedBytes, entries[0].SignedBytes) ||
			!bytes.Equal(after[0].Body, entries[0].Body) {
			t.Fatal("provider withdrawal changed the successful call or wrote a new one")
		}
		fixture.requireNoSpend(t, ctx)
		t.Log("MODEL-4 fixture witness: missing adapter and missing evidence refused, one signed Harness call recovered, withdrawal refused, zero spend")
	})
}

// A private catalog transport only permits the ordinary authenticated listing.
// An attempted authorization or other broker request fails the witness.
type userModel4CatalogTransport struct {
	next    http.RoundTripper
	catalog atomic.Int32
	refused atomic.Int32
}

// Serves the test-owned catalog without permitting a spending endpoint.
func (self *userModel4CatalogTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method != http.MethodGet || request.URL.Path != "/v1/catalog" {
		self.refused.Add(1)
		return nil, errors.New("the model selection fixture only permits catalog reads")
	}
	self.catalog.Add(1)
	return self.next.RoundTrip(request)
}

// A direct exit is never available in this fixture. An attempt to open
// one fails the no-fallback witness.
type userModel4DeniedEgress struct {
	attempts atomic.Int32
}

// Stops any unexpected direct path before it can dial.
func (self *userModel4DeniedEgress) Session(_ context.Context, _ *sidecar.ServiceEgressDialArgs) (sidecar.ServiceEgressDialSession, error) {
	self.attempts.Add(1)
	return nil, errors.New("the model selection fixture has no direct exit")
}

// The enrolled owner, independent peer reader and existing fixtures.
type userModel4SelectionFixture struct {
	world     *directComputeWorld
	owner     *sidecart3.T3Device
	vaultId   sidecar.Id
	writer    *sidecar.SidecarRecord
	reader    *sidecar.RecordReader
	balance   *sidecar.ComputeBalance
	transport *userModel4CatalogTransport
	egress    *userModel4DeniedEgress
	cli       *userGatewayCli
	clock     *directFixtureClock
	policy    *computetest.FakePolicyDevice
	router    sidecar.EnrolledDirectInferTestArgs
	expected  *protocol.AttestationResult
	// the scripted path in use, which knows the request ids it served
	path *userModelTeePath
}

// Signs a private policy and publishes only its corresponding catalog name.
// No credits are loaded. Real settings, policy, budgets and record checks stay on.
func runUserModel4SelectionFixture(t *testing.T, run func(testing.TB, context.Context, *userModel4SelectionFixture)) {
	t.Helper()
	requireUserSdkFixture(t)
	executable := os.Getenv("UR_START3_CLI")
	if !filepath.IsAbs(executable) {
		t.Fatal("the private MODEL-4 witness requires an absolute UR_START3_CLI")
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
			t.Fatalf("record the private deployment's synthetic catalog gate: %v", err)
		}
		publishUserPolicyTeeListing(t, ctx, world)
		network := world.addNetwork(ctx, "dana-tee-selection", 2, world.configureDirectDevice)
		owner := network.Owner()
		world.awaitCaller(ctx, owner)
		vaultId, writer, reader := gatewaySessionRecords(t, ctx, world.World, network)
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
		brokerHttp := world.apiClient()
		transport := &userModel4CatalogTransport{next: brokerHttp.Transport}
		brokerHttp.Transport = transport
		egress := &userModel4DeniedEgress{}
		running := owner.Sidecar()
		evidenceHash := sha256.Sum256([]byte(userTeeEvidence))
		keyHash := sha256.Sum256([]byte(userTeeKeyLabel))
		fixture := &userModel4SelectionFixture{
			world: world, owner: owner, vaultId: vaultId, writer: writer, reader: reader, clock: clock, policy: policy,
			transport: transport, egress: egress,
			router: sidecar.EnrolledDirectInferTestArgs{
				Device: running, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: brokerHttp,
				ProviderRoots: world.provider.RootCAs(), Marks: directFixtureMarks{device: running}, Egress: egress,
			},
			expected: &protocol.AttestationResult{
				Provider: userTeeProvider, Label: string(sidecar.ComputeLabelAp), Scheme: userTeeScheme,
				Cpu: sidecar.ComputePolicyCpuTdx, ProfileId: "chutes-tdx-computetest-1",
				ProfileReview: sidecar.ComputePolicyReviewReproduced, PolicyVersion: 1, EvidenceSha256: evidenceHash[:],
				KeySha256: keyHash[:], InstanceId: userTeeInstance, Verifier: "fixture",
				ProviderModelId: world.policy.Policy.Provider(userTeeProvider).ProviderModelId("testmodel"),
			},
		}
		fixture.install(t, nil)
		cli := newUserModelPolicyCli(t, ctx, executable, running)
		cli.confirm(t, ctx, "set the models key?", "models", "set", "--tee-only=on")
		assertUserModelSettings(t, ctx, cli, true, nil)
		fixture.cli = cli
		fixture.checkCatalog(t, ctx)

		fixture.balance, err = world.client(owner).Balance(ctx)
		if err != nil || fixture.balance == nil || fixture.balance.BalanceNanoUsd != 0 || fixture.balance.HeldNanoUsd != 0 ||
			fixture.balance.AvailableNanoUsd != 0 || fixture.balance.PromoNanoUsd != 0 {
			t.Fatalf("the private selection must begin without credits or holds: %v", err)
		}
		run(t, ctx, fixture)
	})
}

// Only the test adapter changes. The model source is checked on each call.
func (self *userModel4SelectionFixture) install(t testing.TB, path sidecar.InferRemotePath) sidecar.InferRouter {
	t.Helper()
	args := self.router
	args.TeePath = path
	device, err := sidecar.NewEnrolledDirectInferForTest(&args)
	if err != nil {
		t.Fatal(err)
	}
	if err := device.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	return device.Router
}

// The signed TEE model is the only eligible remote name on Dana's terminal.
func (self *userModel4SelectionFixture) checkCatalog(t testing.TB, ctx context.Context) {
	t.Helper()
	output, err := self.cli.command(ctx, self.cli.executable, "models", "--json").CombinedOutput()
	var listing sidecar.InferModelsListing
	if err != nil || json.Unmarshal(output, &listing) != nil {
		t.Fatalf("read the native fixture model catalog: %q, %v", output, err)
	}
	assertUserPolicyUnavailable(t, &listing, directFixtureModel, userPolicyTeeOnlyText)
	available := 0
	for _, entry := range listing.Entries {
		if entry.Unavailable != "" {
			continue
		}
		available++
		if entry.Name != userPolicyTee || entry.Kind != sidecar.InferCatalogKindTee || entry.Label != sidecar.ComputeLabelAp || !entry.Signed {
			t.Fatalf("the terminal offered a different eligible model: %+v", entry)
		}
	}
	if available != 1 {
		t.Fatalf("the terminal offered %d eligible models, want one", available)
	}
}

// Runs the real terminal through its daemon socket without a prompt dialog.
func (self *userModel4SelectionFixture) infer(ctx context.Context, model string) (string, error) {
	output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, "infer", "--model="+model, userTeePrompt))
	return strings.TrimSpace(string(output)), err
}

// The refusal must arrive through the real terminal and carry no answer.
func (self *userModel4SelectionFixture) requireCliRefusal(t testing.TB, ctx context.Context, model string, code sidecar.InferErrorCode, reason string) {
	t.Helper()
	output, err := self.infer(ctx, model)
	if err == nil || !strings.Contains(output, string(code)+":") || !strings.Contains(output, reason) ||
		strings.Contains(output, userTeeAnswer) {
		t.Fatalf("native refusal for %s: %q, %v", model, output, err)
	}
}

// Offers one opaque, test-only attestation document or a named absence at
// each call. No credentials or network provider are needed for these turns.
func (self *userModel4SelectionFixture) newPath(t testing.TB, ctx context.Context, errs ...error) *userModelTeePath {
	t.Helper()
	match := computetest.FakeEnclaveVmMatch{Incarnation: 1, ShapeId: "fixture", ImageVersion: "fixture-v1"}
	steps := make([]computetest.FakeEnclaveVmStep, 0, len(errs))
	for _, err := range errs {
		step := computetest.FakeEnclaveVmStep{Operation: computetest.FakeEnclaveEvidence, Err: err}
		if err == nil {
			step.Evidence = &computeservice.ComputeEvidence{Scheme: userTeeScheme, Document: []byte(userTeeEvidence)}
		}
		steps = append(steps, step)
	}
	provider := computetest.NewFakeScriptedEnclaveProvider(computetest.FakeScriptedEnclaveProviderArgs{
		Clock: self.clock,
		Scripts: []computetest.FakeEnclaveVmScript{{
			Match: match, Vm: &computeservice.ComputeVm{VmId: userTeeInstance, State: computeservice.ComputeVmRunning}, Steps: steps,
		}},
	})
	if _, err := provider.CreateVm(ctx, &computeservice.ComputeVmSpec{
		Incarnation: match.Incarnation, ShapeId: match.ShapeId, ImageVersion: match.ImageVersion,
	}); err != nil {
		t.Fatal(err)
	}
	self.path = &userModelTeePath{provider: provider, clock: self.clock}
	return self.path
}

// The ordered trace distinguishes a reached evidence refusal from a case
// which simply never made a call.
func checkUserModel4EvidenceTrace(t testing.TB, path *userModelTeePath, invocations int32, evidenceErrors ...error) {
	t.Helper()
	calls := path.provider.Calls()
	if path.invokes.Load() != invocations || len(calls) != 1+len(evidenceErrors) {
		t.Fatalf("scripted TEE trace: %d generation and %d provider calls, want %d and %d",
			path.invokes.Load(), len(calls), invocations, 1+len(evidenceErrors))
	}
	if calls[0].Operation != computetest.FakeEnclaveCreate || calls[0].VmId != userTeeInstance || calls[0].Err != nil {
		t.Fatalf("unexpected synthetic instance create: %+v", calls[0])
	}
	for index, want := range evidenceErrors {
		call := calls[index+1]
		if call.Operation != computetest.FakeEnclaveEvidence || call.VmId != userTeeInstance || !errors.Is(call.Err, want) {
			t.Fatalf("unexpected synthetic evidence turn %d: %+v", index+1, call)
		}
	}
}

// The peer opens only live signed model calls after the writer flushes.
func (self *userModel4SelectionFixture) readCalls(t testing.TB, ctx context.Context) []*sidecar.RecordReadEntry {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	if err := self.reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	if _, err := self.reader.FetchBodies(ctx, self.vaultId, nil); err != nil {
		t.Fatal(err)
	}
	entries, _ := self.reader.EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindModelCall)
	return entries
}

// Asserts the peer-opened record against the chosen path, writer and badge.
func (self *userModel4SelectionFixture) checkRecord(t testing.TB, record *sidecar.RecordReadEntry, runId *sidecar.Id) sidecar.Id {
	t.Helper()
	if record == nil || record.State != sidecar.RecordEntryLive || record.BodyInvalid || len(record.SignedBytes) == 0 ||
		record.Header == nil || record.Header.Header == nil {
		t.Fatal("the peer did not open a live, signed model call")
	}
	header := record.Header.Header
	if !bytes.Equal(header.GetWriterSidecarId(), self.owner.Sidecar().Identity().SidecarId.Bytes()) {
		t.Fatal("the model call was not signed by the terminal's enrolled device")
	}
	actualRunId, err := sidecar.IdFromBytes(header.GetRunId())
	if err != nil || actualRunId == (sidecar.Id{}) || runId != nil && actualRunId != *runId {
		t.Fatal("the signed model call did not name the selected run")
	}
	body := &protocol.ModelCallBody{}
	if err := proto.Unmarshal(record.Body, body); err != nil {
		t.Fatal(err)
	}
	if body.GetModel() != userPolicyTee || body.GetRoute() != sidecar.RecordModelCallRouteTee ||
		body.GetProvider() != userTeeProvider ||
		body.GetPlatform().GetEvidence() != sidecar.RecordModelEvidenceAttested ||
		body.GetPlatform().GetValue() != self.expected.ProfileId ||
		body.GetInputTokens() != 36 || body.GetOutputTokens() != 6 || body.GetReportedMicroUsd() != userTeeCharge/1000 {
		t.Fatalf("the peer's signed model call differs from the selected fixture call: %v", body)
	}
	checkUserModelTeeAttestation(t, "the independently opened selection record", body.GetAttestation(), self.expected)
	if body.GetRequestId() == "" {
		t.Fatal("the signed receipt names no request, so nothing ties it to its charge")
	}
	if served := self.path.served.Load(); served == nil || body.GetRequestId() != served.String() {
		t.Fatalf("the signed receipt names the request %s, the path served %v", body.GetRequestId(), served)
	}
	if runId != nil {
		// The Harness binds its receipt to signed context nodes too.
		callContext := body.GetContext()
		outputNodeIds := callContext.GetOutputNodeIds()
		if !callContext.GetExact() || callContext.GetRenderer() != sidecar.SessionRendererHarness3 ||
			len(callContext.GetRequestSha256()) != sha256.Size || len(outputNodeIds) != 1 {
			t.Fatal("the signed Harness receipt did not retain its exact request context")
		}
		for _, raw := range [][]byte{callContext.GetInputNodeId(), callContext.GetSystemNodeId(), outputNodeIds[0]} {
			nodeId, err := sidecar.IdFromBytes(raw)
			if err != nil || nodeId == (sidecar.Id{}) {
				t.Fatal("the signed Harness call did not link a system, input and output node")
			}
		}
		var params map[string]string
		if err := json.Unmarshal(callContext.GetParams(), &params); err != nil ||
			params["run_id"] != actualRunId.String() || params["model"] != userPolicyTee {
			t.Fatal("the signed Harness context did not name this run and model")
		}
	}
	return actualRunId
}

// Requires an unchanged production balance projection and zero private
// authorization, signer and direct-provider requests.
func (self *userModel4SelectionFixture) requireNoSpend(t testing.TB, ctx context.Context) {
	t.Helper()
	if self.transport.catalog.Load() == 0 || self.transport.refused.Load() != 0 || self.egress.attempts.Load() != 0 || self.world.authorizeCount.Load() != 0 ||
		self.world.signer.sign.Load() != 0 || len(self.world.provider.Calls()) != 0 {
		t.Fatal("selection did not read the catalog exclusively or reached a spending route")
	}
	after, err := self.world.client(self.owner).Balance(ctx)
	if err != nil || after == nil || after.AvailableNanoUsd != 0 || after.HeldNanoUsd != 0 || after.BalanceNanoUsd != 0 ||
		after.PromoNanoUsd != 0 || after.Version != self.balance.Version || after.State != self.balance.State {
		t.Fatalf("the selection changed the zero-credit ledger projection: %v", err)
	}
}
