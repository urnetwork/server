//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's paid work of DAY-1. Codex runs on the laptop through the gateway that ur installs, on a direct model her credit
// pays for, and looks one thing up with the paid web search. The ledger, the signed record and the phone then tell the
// same day. The provider, the search's gateway and Codex's own client are the outside parties, so they are fakes.
package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// What Codex calls the MCP server's search, and what it looks up with it.
	userDaySearchTool      = "mcp__ur__web_search"
	userDaySearchObjective = "How often a client may ask a waterclock service for its state"
	userDaySearchQuery     = "waterclock client refresh interval"
	userDaySearchCallId    = "call_day_search"
	// What every page the fake search finds says of itself.
	userDaySearchExcerpt = "Synthetic excerpt"
	// Codex's question for the search and its answer from it.
	userDayTurnCount = 2
	userDaySpent     = userDayTurnCount*userGateTurnCharge + userGateSearchPrice
	// Those turns and the one search.
	userDayChargeCount = userDayTurnCount + 1
	// The credit Dana's account already has: with the pack she buys on the train it stays within what a new account may
	// buy in a day, $100 (DESIGN-COMPUTE §9.11).
	userDayFunding = 50 * computeLedgerCredit
)

// The broker, the ledger and the outside sellers of one day, and the laptop's desk once Dana has her vault.
type userDay1Compute struct {
	direct *directComputeWorld
	search *userGateSearch
	desk   *userGateDesk
	// the laptop's way onto the network, which its loss takes away
	laptopLink *sidecart3.T3DeviceLink
	// Codex's agent, which every charge of the day names
	agentId sidecar.Id
}

// Starts the broker with its catalog, one paid search price and the store Dana buys credit at, before any device enrolls.
func startUserDay1Compute(ctx context.Context, t testing.TB, world *World, purchase *computeLedgerStripeFixture) *userDay1Compute {
	t.Helper()
	ledger := attachComputeLedgerWorld(t, world)
	ledger.installLedgerKeys()
	if purchase != nil {
		purchase.computeLedgerWorld = ledger
		purchase.installStripe(purchase.stripe)
	}
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("start the compute broker: %v", err)
	}
	direct := newDirectComputeWorld(t, ctx, ledger)
	search := startUserGateSearch(t, ctx, direct)
	publishUserGateCatalog(t, ctx, direct, search.list)
	return &userDay1Compute{direct: direct, search: search}
}

// Points Dana's computers at her member vault, puts the credit she already has on the account and starts the laptop's
// daemon. Her desktop reads the laptop's record from the same vault.
func (self *userDay1Compute) openDesk(ctx context.Context, t testing.TB, executable string, network *WorldNetwork) sidecar.Id {
	t.Helper()
	for _, device := range network.Clients {
		if _, err := device.EvsClient(); err != nil {
			t.Fatalf("open the store on %s: %v", device.Name, err)
		}
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatalf("create Dana's vault: %v", err)
	}
	awaitWorldRepoKeys(t, ctx, self.direct.World, network, vaultId)
	networkId := network.Owner().Sidecar().Identity().NetworkId
	self.direct.ledger.allowNetwork(networkId)
	self.direct.paidLot(ctx, networkId, userDayFunding)
	callers := make([]*directComputeCaller, 0, len(network.Clients))
	for _, device := range network.Clients {
		caller := self.direct.attachDirectCaller(ctx, device)
		caller.vaultId = vaultId
		callers = append(callers, caller)
	}
	self.desk = openUserGateDesk(t, ctx, self.direct, executable, callers[0], callers[1], nil)
	self.desk.fundedNanoUsd = userDayFunding
	self.search.install(self.desk)
	return vaultId
}

// Copies the ur the day runs into a folder of its own, where the installs may put Codex beside it.
func installUserDayCli(t testing.TB, executable string) string {
	t.Helper()
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatalf("read the ur executable: %v", err)
	}
	path := filepath.Join(t.TempDir(), "ur")
	if err := os.WriteFile(path, data, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// Dana puts Codex on the gateway, reading the provider's disclosure and the search's terms, and has it fix the refresh
// client: its model asks for one web search, Codex runs it, and the model answers with the patch.
func (self *userDay1Compute) runCodex(ctx context.Context, t testing.TB, prompt string, patch userDayPatch) userDayModelReply {
	t.Helper()
	desk, provider := self.desk, self.direct.provider
	desk.setModels("codex", directFixtureModel, "model")
	desk.cli.confirm(t, ctx, "write these changes", "install", "codex")
	transcript := desk.installGateway("codex")
	if view := desk.disclosure(directFixtureDisclosure); !strings.Contains(transcript, strings.TrimSpace(view.TerminalText())) {
		t.Fatalf("the install did not show Dana the provider's whole disclosure: %s", transcript)
	}
	if shown := desk.converse([]userGateAnswer{{prompt: "[y/N]", answer: "y"}}, "compute", "terms", "accept"); !strings.Contains(shown, strings.Split(userGateSearchTerms, "\n")[0]) {
		t.Fatalf("Dana accepted the search's terms without seeing them: %s", shown)
	}
	codex := startUserGateHarness(t, ctx, desk.cli, "codex", "codex", "--profile", "ur")
	defer codex.close()

	arguments, err := json.Marshal(map[string]any{"objective": userDaySearchObjective, "queries": []string{userDaySearchQuery}})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := json.Marshal(patch)
	if err != nil {
		t.Fatal(err)
	}
	asking := userGateDirectTurn(userDayGuideTerm, "I will look up how often a client may ask.")
	asking.ToolCalls = []*computetest.ScriptedToolCall{{Id: userDaySearchCallId, Name: userDaySearchTool, Arguments: string(arguments)}}
	provider.Script(asking, userGateDirectTurn(userDaySearchCallId, string(answer)))
	request := &userGateResponse{model: directFixtureModel, prompt: prompt, tools: []string{userDaySearchTool}}
	asked := codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}).response(t)
	if len(asked.calls) != 1 || asked.calls[0].Name != userDaySearchTool || asked.calls[0].Arguments != string(arguments) {
		t.Fatalf("the model's search reached Codex as %+v", asked.calls)
	}
	found := codex.mcp(readUserGateCodexMcp(t, desk.cli), "web_search", asked.calls[0].Arguments)
	var envelope struct {
		Trust mcp.McpTrust `json:"trust"`
		Data  struct {
			Results      int   `json:"results"`
			PriceNanoUsd int64 `json:"price_nano_usd"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(found.Body), &envelope); err != nil || envelope.Trust != mcp.McpTrustUntrusted ||
		envelope.Data.Results == 0 || envelope.Data.PriceNanoUsd != userGateSearchPrice {
		t.Fatalf("Codex's paid search answered HTTP %d %s: %v", found.Status, found.Body, err)
	}
	request.items = userGateToolItems(asked.calls[0], found.Body)
	done := codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}).response(t)
	reply := userDayModelReply{searchResponseId: asked.id, responseId: done.id, text: done.text, runId: desk.recordedRun(done.id)}
	if err := json.Unmarshal([]byte(done.text), &reply.patch); err != nil {
		t.Fatalf("decode the patch delivered through the gateway: %v", err)
	}
	calls := desk.awaitProviderCalls(userDayTurnCount)
	if body := string(calls[1].Body); !strings.Contains(body, userDaySearchCallId) || !strings.Contains(body, mcp.McpUntrustedBegin) {
		t.Fatal("the model did not read the search's results as untrusted text")
	}
	return reply
}

// Holds Codex's calls against every account of them: the ledger's charges, the calls the desktop reads from the signed
// record and what the phone says was spent.
func (self *userDay1Compute) reconcile(ctx context.Context, t testing.TB, phone *sdk.Sidecar, reply userDayModelReply, prompt string) {
	t.Helper()
	desk := self.desk
	self.search.settle(ctx, 1)
	self.agentId = desk.grant("codex").Grant.AgentId
	searches := 0
	for _, charge := range desk.checkLedger(userDayChargeCount, userDaySpent) {
		want := int64(userGateTurnCharge)
		if charge.Kind == sidecar.ComputeChargeKindWebSearch {
			searches++
			want = userGateSearchPrice
		}
		if charge.AgentId == nil || *charge.AgentId != self.agentId || charge.AmountNanoUsd != want || charge.OverrunNanoUsd != 0 {
			t.Fatalf("a charge of the day is not Codex's own: %+v", charge)
		}
	}
	if searches != 1 {
		t.Fatalf("the ledger holds %d searches, want 1", searches)
	}
	if recorded := desk.recordedCalls(); len(recorded) != userDayTurnCount {
		t.Fatalf("the desktop reads %d model calls, want %d", len(recorded), userDayTurnCount)
	}
	for _, responseId := range []string{reply.searchResponseId, reply.responseId} {
		call := desk.recordedCall(responseId)
		if call.body.GetRoute() != "direct" || call.body.GetModel() != directFixtureModel || int64(call.body.GetReportedMicroUsd())*1000 != userGateTurnCharge ||
			desk.recordedRun(responseId) != reply.runId {
			t.Fatalf("Codex's call %s is recorded as %v", responseId, call.body)
		}
		text := desk.recordedContext(call)
		if !strings.Contains(text, userDayJsonText(t, prompt)) {
			t.Fatalf("the record of call %s lacks what Dana asked", responseId)
		}
		// a search's results are never kept (DESIGN-COMPUTE 21.7, 24.9): a stub stands where Codex quoted them
		searched := responseId == reply.responseId
		if stubbed := strings.Contains(text, strings.TrimSuffix(sidecar.SessionSearchStubText(nil), "]")); stubbed != searched || strings.Contains(text, userDaySearchExcerpt) {
			t.Fatalf("the record of call %s holds a search's stub: %t, or the search's results", responseId, stubbed)
		}
	}
	if answer := strings.Join(desk.recordedAnswer(desk.recordedCall(reply.responseId)), "\n"); !strings.Contains(answer, userDayJsonText(t, reply.text)) {
		t.Fatal("the record of the last call lacks the patch it answered")
	}
	self.checkPhoneSpend(ctx, t, phone, userDayFunding-userDaySpent)
}

// The phone's own compute screen: what is left to spend, nothing held, and the day's charges by service, all of them
// Codex's two turns and its one search.
func (self *userDay1Compute) checkPhoneSpend(ctx context.Context, t testing.TB, phone *sdk.Sidecar, available int64) {
	t.Helper()
	userRecoveryWait(ctx, t, "the phone's balance after the day's charges", func() (bool, error) {
		balance := userBot4Decode[sidecar.ComputeBalance](t, phone.Compute().Balance)
		return balance.AvailableNanoUsd == available && balance.HeldNanoUsd == 0, nil
	})
	spend := userBot4Decode[sidecar.ComputeSpendView](t, func() (string, error) { return phone.Compute().Spend(`{"by":"agent"}`) })
	if spend.AllTotal == nil || spend.AllTotal.AmountNanoUsd != userDaySpent || spend.AllTotal.Count != userDayChargeCount || spend.HeldNanoUsd != 0 {
		t.Fatalf("the phone shows the day's spend as %+v with %d held", spend.AllTotal, spend.HeldNanoUsd)
	}
	services := map[sidecar.ComputeChargeKind]int64{}
	for _, line := range spend.Lines {
		if line.Total != nil && line.Total.AmountNanoUsd != 0 {
			services[line.Kind] = line.Total.AmountNanoUsd
		}
		for _, row := range line.Rows {
			if row.Row.AgentId == nil || *row.Row.AgentId != self.agentId {
				t.Fatalf("the phone shows a charge of another agent: %+v", row.Row)
			}
		}
	}
	if len(services) != 2 || services[sidecar.ComputeChargeKindInference] != userDayTurnCount*userGateTurnCharge || services[sidecar.ComputeChargeKindWebSearch] != userGateSearchPrice {
		t.Fatalf("the phone divides the day's spend by service as %v", services)
	}
}

// What of the day no service's log or answer may hold.
func (self *userDay1Compute) checkServiceLog(t testing.TB, prompt string) {
	t.Helper()
	self.direct.serviceLog.Forbid("what Dana asked Codex", []byte(prompt))
	self.direct.serviceLog.Forbid("what Codex searched for", []byte(userDaySearchObjective))
	self.direct.serviceLog.Forbid("the words Codex searched", []byte(userDaySearchQuery))
	if findings := self.direct.serviceLog.Scan(); len(findings) != 0 {
		t.Fatalf("the broker saw Dana's work: %v", findings)
	}
}

// A text as it stands inside a JSON string.
func userDayJsonText(t testing.TB, text string) string {
	t.Helper()
	data, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return string(data[1 : len(data)-1])
}

// How Dana's own devices enroll, at the same time: named in her network's zone, and asking the broker as an enrolled
// device does. The network's device 0 is her laptop, which stands on a link of its own.
func (self *userDay1Compute) deviceSettings(name string, settings *sidecar.SidecarSettings) {
	settings.UserRoot = userStoreLabelRoot
	self.direct.configureDirectDevice(name, settings)
	if !strings.HasSuffix(name, "-0") {
		return
	}
	link, err := sidecart3.NewT3DeviceLink(nil, "laptop", nil)
	if err != nil {
		self.direct.t.Fatal(err)
	}
	self.laptopLink = link
	link.Attach(settings)
}

// The laptop dies at lunch and never comes back. Its connections end where they stand and it can open no other, so
// nothing it does as its daemon, its gateway and its own sidecar stop reaches a service.
func (self *userDay1Compute) loseLaptop(t testing.TB, network *WorldNetwork, laptop *sidecart3.T3Device) {
	t.Helper()
	ended, err := self.laptopLink.Down()
	if err != nil || ended == 0 {
		t.Fatalf("the laptop's loss ended %d connections: %v", ended, err)
	}
	self.desk.stopDaemon()
	network.Retire(laptop)
	laptop.Close()
}
