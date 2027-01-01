//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
)

const (
	teeFixtureHarnessPrompt = "Check the Harness TEE fixture"
	teeFixtureGatewayPrompt = "Check the gateway TEE fixture"
	teeFixtureRefusedPrompt = "Ask the unavailable TEE instance"
	teeFixtureAnswer        = "The synthetic TEE fixture answered."
)

// A router stand-in at the point where inference would supply the outcome of
// attestation. This test supplies the outcome and exercises its consumers.
type computeTeeFixtureRouter struct {
	catalog     *sidecar.InferCatalog
	modelName   string
	attestation *protocol.AttestationResult
	stateLock   sync.Mutex
	calls       []computeTeeFixtureCall
}

// One dispatch observed at the router boundary.
type computeTeeFixtureCall struct {
	model  string
	prompt string
	runId  sidecar.Id
}

// A short skill keeps the consumer fixture's system message inline.
type computeTeeFixtureSkill struct{}

// Supplies a small synthetic instruction for the Harness journal.
func (self computeTeeFixtureSkill) Text(_ sidecar.HarnessProfile) (string, error) {
	return "Answer the fixture prompt.", nil
}

// Keeps the agent's fixture name.
func (self computeTeeFixtureSkill) Register(_ context.Context, registration *sidecar.HarnessAgentRegistration) (string, error) {
	return registration.Name, nil
}

// Opens the fixture catalog through the regular catalog type.
func (self *computeTeeFixtureRouter) Catalog(ctx context.Context) (*sidecar.InferCatalog, error) {
	return self.catalog, ctx.Err()
}

// Checks that the caller selected a model from the fixture catalog.
func (self *computeTeeFixtureRouter) Check(ctx context.Context, request *sidecar.InferRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := self.catalog.Resolve(request.Model, request.Reasoning)
	return err
}

// Emits a scripted attestation followed by text and usage, or refuses the
// scripted unavailable instance before it emits any event.
func (self *computeTeeFixtureRouter) Infer(ctx context.Context, request *sidecar.InferRequest) (<-chan *sidecar.InferEvent, error) {
	if err := self.Check(ctx, request); err != nil {
		return nil, err
	}
	call := computeTeeFixtureCall{model: request.Model}
	if request.RunId != nil {
		call.runId = *request.RunId
	}
	for _, message := range slices.Backward(request.Messages) {
		if message.Role == sidecar.InferRoleUser {
			call.prompt = message.Text()
			break
		}
	}
	self.stateLock.Lock()
	self.calls = append(self.calls, call)
	self.stateLock.Unlock()
	if call.model != self.modelName {
		return nil, fmt.Errorf("unexpected fixture model %q", call.model)
	}
	switch call.prompt {
	case teeFixtureRefusedPrompt:
		return nil, &sidecar.InferError{Code: sidecar.InferErrorTeeUnverified, Model: call.model, Message: "synthetic instance refused"}
	case teeFixtureHarnessPrompt, teeFixtureGatewayPrompt:
		// Send the result before the first token, in the order consumers expect.
	default:
		return nil, fmt.Errorf("unexpected fixture prompt %q", call.prompt)
	}
	answer := []*sidecar.InferEvent{
		{Kind: sidecar.InferEventStart},
		{Kind: sidecar.InferEventAttestation, Attest: proto.Clone(self.attestation).(*protocol.AttestationResult)},
		{Kind: sidecar.InferEventText, Text: teeFixtureAnswer},
		{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 36, OutputTokens: 6, ChargeNanoUsd: 3000}},
		{Kind: sidecar.InferEventEnd},
	}
	events := make(chan *sidecar.InferEvent, len(answer))
	for _, event := range answer {
		events <- event
	}
	close(events)
	return events, nil
}

// The two harness surfaces of one device over a router: the Harness, and Codex's Responses endpoint on the gateway.
// Both journal into the device's session record.
type computeTeeConsumers struct {
	t       testing.TB
	model   string
	harness *sidecar.Harness
	agent   sidecar.HarnessAgent
	answers chan string
	gateway *sidecar.GatewayServer
	fronts  *sidecar.GatewayFronts
	origin  string
	token   string
	client  *http.Client
}

// The gateway and the Harness of one device over one TEE model, with everything they record.
func newComputeTeeConsumers(t testing.TB, ctx context.Context, world *computeLedgerWorld, owner *sidecart3.T3Device, record *sidecar.SidecarRecord, router sidecar.InferRouter, model string) *computeTeeConsumers {
	t.Helper()
	running := owner.Sidecar()
	journal, err := running.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	self := &computeTeeConsumers{t: t, model: model, answers: make(chan string, 1), client: &http.Client{Transport: &http.Transport{}}}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Writer: record.Writer(), Runs: runs, Version: sidecar.Version, Clock: world.clock, Catalog: router.Catalog,
	})
	if self.harness, err = sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: router, Journal: sources.Journal, Runs: runs, Clock: world.clock, WorkspaceParent: t.TempDir(),
		Skill: computeTeeFixtureSkill{}, Tools: map[string]*sidecar.HarnessToolSpec{},
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			if event.Type == sidecar.HarnessEventMessageEnd {
				if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
					select {
					case self.answers <- message.Text():
					default:
					}
				}
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	sources.Bind(self.harness)
	if self.agent, err = self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "tee-fixture", Model: model}); err != nil {
		t.Fatal(err)
	}
	hosts := &gatewaySessionNetwork{Sidecar: running, router: router}
	processes := sidecartest.NewFakeProcessTable(world.clock)
	mcpSettings := mcp.NewMcpServerSettings(owner.Settings, sidecar.Version)
	mcpSettings.Processes = processes
	binder := mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder()
	gatewaySettings := sidecar.DefaultGatewaySettings()
	gatewaySettings.PortFirst, gatewaySettings.PortLast = 51000, 59000
	self.gateway = sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{
		StateDirectory: t.TempDir(), Settings: gatewaySettings, Clock: world.clock, Processes: processes,
	})
	self.gateway.SetHosts(hosts)
	self.gateway.SetRunBinder(binder)
	self.fronts = self.gateway.MountFronts(&sidecar.GatewayFrontsArgs{
		Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts, Clock: world.clock}),
	})
	_, token := mintGatewaySession(t, ctx, self.gateway, processes, "tee-codex")
	self.token = token.Token
	self.origin = "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(self.gateway.Status().Port))
	return self
}

// Ends the clients before the servers they talk to.
func (self *computeTeeConsumers) close() {
	self.client.CloseIdleConnections()
	self.fronts.Close()
	self.gateway.Close()
	self.harness.Close()
}

// The Harness agent's answer to one prompt.
func (self *computeTeeConsumers) prompt(ctx context.Context, text string) string {
	self.t.Helper()
	if err := self.agent.Prompt(ctx, text, nil); err != nil {
		self.t.Fatal(err)
	}
	if err := self.agent.WaitForIdle(ctx); err != nil {
		self.t.Fatal(err)
	}
	select {
	case answer := <-self.answers:
		return answer
	default:
		self.t.Fatal("the Harness produced no assistant response")
		return ""
	}
}

// The gateway's reply to one Responses request, as Codex sends it.
func (self *computeTeeConsumers) respond(ctx context.Context, prompt string, sessionId string) gatewaySessionReply {
	request := &gatewaySessionRequest{
		url: self.origin + "/v1/responses", token: self.token, session: sessionId, key: sessionId,
		body: fmt.Sprintf(`{"model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}],"store":false}`, self.model, prompt),
	}
	return request.send(ctx, self.client, nil)
}

// The Harness and Codex's Responses endpoint carry the fixture's attestation
// into EVS. A refused instance yields the typed error and no model_call.
func TestComputeTeeFixtureResultRecordedByHarnessAndGateway(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		network := world.addNetwork(ctx, "tee-consumers", 2, nil)
		vaultId, record, reader := gatewaySessionRecords(t, ctx, world.World, network)
		owner := network.Owner()
		entry := &sidecar.InferCatalogEntry{
			Provider: "fixture", Model: "compute-tee", Kind: sidecar.InferCatalogKindTee, Label: sidecar.ComputeLabelA1,
			Efforts: []sidecar.InferEffort{sidecar.InferEffortOff}, DefaultEffort: sidecar.InferEffortOff,
			ContextWindow: 16384, MaxOutput: 128, Modalities: []sidecar.InferModality{sidecar.InferModalityText},
			Remote: &sidecar.InferRemoteModel{ProviderModelId: "fixture-tee-model"},
		}
		fallback := *entry
		fallback.Kind, fallback.Label, fallback.Model = sidecar.InferCatalogKindDirect, sidecar.ComputeLabelNone, "direct-model"
		fallback.Remote = &sidecar.InferRemoteModel{ProviderModelId: "fixture-direct-model"}
		catalog, err := sidecar.NewInferCatalog([]*sidecar.InferCatalogEntry{entry, &fallback}, sidecar.DefaultInferSettings())
		if err != nil {
			t.Fatal(err)
		}
		evidence := sha256.Sum256([]byte("synthetic tee evidence"))
		key := sha256.Sum256([]byte("synthetic tee key"))
		attestation := &protocol.AttestationResult{
			Provider: entry.Provider, Label: string(entry.Label), Scheme: "fixture-tee-v1", Cpu: "tdx",
			ProfileId: "fixture-tdx", ProfileReview: "listed", PolicyVersion: 1, EvidenceSha256: evidence[:], KeySha256: key[:],
			InstanceId: "fixture-instance", VerifiedMillis: world.clock.Now().UnixMilli(), Verifier: "fixture", ProviderModelId: entry.Remote.ProviderModelId,
		}
		router := &computeTeeFixtureRouter{catalog: catalog, modelName: entry.Name(sidecar.InferEffortOff), attestation: attestation}
		consumers := newComputeTeeConsumers(t, ctx, world, owner, record, router, router.modelName)
		defer consumers.close()
		if answer := consumers.prompt(ctx, teeFixtureHarnessPrompt); answer != teeFixtureAnswer {
			t.Fatalf("Harness response: %q", answer)
		}
		checkGatewayRefusal(t, consumers.respond(ctx, teeFixtureRefusedPrompt, "tee-refused"), http.StatusServiceUnavailable, string(sidecar.InferErrorTeeUnverified))
		reply := consumers.respond(ctx, teeFixtureGatewayPrompt, "tee-accepted")
		var response struct {
			Id string `json:"id"`
		}
		if reply.err != nil || reply.status != http.StatusOK || !bytes.Contains(reply.body, []byte(teeFixtureAnswer)) ||
			json.Unmarshal(reply.body, &response) != nil || response.Id == "" {
			t.Fatalf("gateway response: HTTP %d %s, %v", reply.status, reply.body, reply.err)
		}
		calls := func() []computeTeeFixtureCall {
			router.stateLock.Lock()
			defer router.stateLock.Unlock()
			return slices.Clone(router.calls)
		}()
		if len(calls) != 3 || calls[0].prompt != teeFixtureHarnessPrompt || calls[1].prompt != teeFixtureRefusedPrompt || calls[2].prompt != teeFixtureGatewayPrompt ||
			calls[0].runId != consumers.agent.Run().Id() || calls[1].runId == calls[2].runId {
			t.Fatalf("fixture dispatches: %+v", calls)
		}
		for _, call := range calls {
			if call.model != router.modelName || call.runId == (sidecar.Id{}) {
				t.Fatalf("model dispatch: %+v", call)
			}
		}
		if err := flushCaseRecord(ctx, record); err != nil {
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
			t.Fatalf("peer's model_call count: %d, want the two accepted calls", len(entries))
		}
		requestIds := map[sidecar.Id]string{calls[0].runId: "", calls[2].runId: response.Id}
		for _, entry := range entries {
			body := &protocol.ModelCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			runId := sidecar.Id(entry.Header.Header.GetRunId())
			requestId, want := requestIds[runId]
			if !want || body.GetRequestId() != requestId || body.GetModel() != router.modelName ||
				body.GetRoute() != sidecar.RecordModelCallRouteTee || !proto.Equal(body.GetAttestation(), attestation) ||
				body.GetPlatform().GetValue() != attestation.ProfileId || body.GetPlatform().GetEvidence() != sidecar.RecordModelEvidenceAttested ||
				body.GetInputTokens() != 36 || body.GetOutputTokens() != 6 || body.GetReportedMicroUsd() != 3 {
				t.Fatalf("peer's model_call for %s: %v", runId, body)
			}
			delete(requestIds, runId)
		}
	})
}
