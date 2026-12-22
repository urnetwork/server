//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTierNeededBudget    = "an agent at its daily budget"
	userTierNeededHeld      = "a call behind open holds"
	userTierNeededLocal     = "a local model with no balance"
	userTierNeededDismissed = "a day of refusals after Not now"

	userTierProLine      = "Compute Pro adds 15 compute credits each month"
	userTierRemotePrompt = "Review the synthetic catalog."
)

// TIER-4. The plan sheet is for what the balance can't cover and nothing else: an agent's own budget, a wait for open
// holds and a local model never open it, and once Dana has said Not now it stays away until the next day. The balance
// falls to its last dollar and then to nothing as the case goes on, so its steps run in that order.
func runUserTierNeeded(t *testing.T) {
	top := t
	runUserTierSheets(t, "TIER-4", []string{
		userTierNeededBudget, userTierNeededHeld, userTierNeededLocal, userTierNeededDismissed,
	}, func(ctx context.Context, world *userTierSheets) {
		t := world.t
		executable := buildUserGatewayUr(top)
		localName := computetest.ScriptedModelDefaultName
		local := newUserBotFileModel(t, []*computetest.ScriptedTurn{
			userBot4Turn(localName, "Outline the synthetic rehearsal.", "Two acts and an interval."),
			userBot4Turn(localName, "And the interval?", "Fifteen minutes."),
			userBot4Turn(localName, userTierRemotePrompt, "The device answered."),
		})
		sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
		world.publishCatalog(ctx)
		dana := world.open(ctx, "dana-tier4", "Dana's Mac", "Dana's iPhone")
		mac, iphone := dana.devices[0], dana.devices[1]
		world.endFixturePro(ctx, dana.networkId())
		world.paidLot(ctx, dana.networkId(), 2*computeLedgerCredit)
		if err := mac.core.SetInferLocalEngine(local); err != nil {
			t.Fatal(err)
		}
		approvals, err := iphone.core.ApprovalApprover()
		if err != nil {
			t.Fatal(err)
		}
		gate, err := world.InstallApprovalGate(ctx, mac.device)
		if err != nil {
			t.Fatal(err)
		}

		// Dana starts a chat with the local model while she has $2
		chat := mac.openBot(ctx, t, "dana-local", localName, nil)
		chat.answered(ctx, t, "Outline the synthetic rehearsal.")

		// her agent has spent all but ten cents of the $5 it may spend today
		agent := mac.openBot(ctx, t, "dana-researcher", directFixtureModel, &sidecar.HarnessBudget{Id: sidecar.NewId(), DayNanoUsd: 5_000_000_000})
		mac.spendAgentDay(ctx, t, "dana-researcher", 4_900_000_000)
		agent.prompt(ctx, t, "Research the synthetic catalog.")
		choice := agent.refusal(ctx, t)
		if !slices.Contains(choice.Options, sidecar.HarnessFailureRaiseBudget) || slices.Contains(choice.Options, sidecar.HarnessFailureAddCredit) ||
			strings.Contains(choice.Message, "compute credits") {
			t.Fatalf("at its daily budget the run offered %v: %q", choice.Options, choice.Message)
		}
		agent.answer(ctx, t, choice, sidecar.HarnessFailureRaiseBudget)
		// the raise waits for Dana on her phone, as kind 21; she declines it and the run stops where it was
		agent.next(ctx, t, sidecar.HarnessEventApprovalPending)
		mac.flushRecord(ctx, t)
		var raise *sidecar.SidecarRequestItem
		userRecoveryWait(ctx, t, "the budget raise on Dana's phone", func() (bool, error) {
			items, err := approvals.Pending(ctx)
			if err != nil || len(items) != 1 || items[0].Render == nil {
				return false, err
			}
			raise = items[0]
			return true, nil
		})
		text := raise.Render.Text()
		if raise.Render.Kind != sidecar.SidecarActionComputeBudgetRaise || !slices.Contains(raise.Decisions, sidecar.SidecarDecisionApprove) ||
			strings.Contains(text, "Compute Pro") {
			t.Fatalf("Dana's phone shows kind %d with %v: %s", raise.Render.Kind, raise.Decisions, text)
		}
		if err := approvals.Decide(ctx, raise.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionDeny}, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("Dana declines the raise: %v", err)
		}
		iphone.flushRecord(ctx, t)
		if err := gate.Inbox().Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if reason, message := agent.settled(ctx, t); reason != sidecar.HarnessStopError || !strings.Contains(message, "budget") {
			t.Fatalf("after Dana declined the raise the run ended %q: %s", reason, message)
		}
		mac.requireNotNeeded(ctx, t, sidecar.ComputeActionSearch)
		if calls := len(world.broker.provider.Calls()); calls != 0 {
			t.Fatalf("an agent past its budget made %d provider calls", calls)
		}
		// her own command shows what ran out: the agent's day, not her credit, by the name she gave it
		terminal := newUserPay2Cli(t, ctx, executable, mac.core)
		listed, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "compute", "budget"))
		if err != nil {
			t.Fatalf("ur compute budget: %v\n%s", err, listed)
		}
		if row := "  $5.00 a day, $0.10 left  dana-researcher"; !strings.Contains(string(listed), row) {
			t.Fatalf("ur compute budget printed\n%s\nwant %q", listed, row)
		}
		world.checkpoint(ctx, userTierNeededBudget, dana)

		// a dollar is left, and two of her own calls hold all of it
		world.spendTo(ctx, mac, computeLedgerCredit)
		gateway := world.openGateway(ctx, executable, mac)
		answers := []<-chan directFixtureResult{}
		stalls := []*computetest.ScriptedStall{}
		for range 2 {
			stall := computetest.NewScriptedStall(1)
			defer stall.Release()
			turn := directFixtureTurn()
			turn.Stall = stall
			world.broker.provider.Script(turn)
			answers, stalls = append(answers, startDirectCall(t, ctx, mac.caller, directFixtureRequest(), stall)), append(stalls, stall)
		}
		if balance := readUserTierBalance(t, mac.app); balance.BalanceNanoUsd != computeLedgerCredit || balance.HeldNanoUsd != 2*userTierCallHold {
			t.Fatalf("two open calls hold %+v", balance)
		}
		asked := time.Now()
		held := requireDirectInferError(t, callDirect(ctx, mac.caller, directFixtureRequest()).err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonHeld)
		if held.RetryAtMs <= asked.UnixMilli() || held.RetryAtMs > asked.Add(time.Hour).UnixMilli() {
			t.Fatalf("the held call's retry time is %d, asked at %d", held.RetryAtMs, asked.UnixMilli())
		}
		// the gateway's caller waits too, and is offered nothing
		status, body := gateway.ask(ctx, t, directFixtureModel, "Summarize the synthetic notes.")
		if status == 200 || strings.Contains(body, "Compute Pro") || strings.Contains(body, "$") {
			t.Fatalf("the gateway answered a held call %d %s", status, body)
		}
		mac.requireNotNeeded(ctx, t, sidecar.ComputeActionSearch)
		for index, stall := range stalls {
			stall.Release()
			if answer := finishDirectCall(t, ctx, answers[index]); answer.err != nil || answer.text != directFixtureAnswer {
				t.Fatalf("open call %d ended with %+v", index, answer)
			}
		}
		world.settleCalls(ctx, mac, 2)
		world.checkpoint(ctx, userTierNeededHeld, dana)

		// the rest goes while she chats, and the local model answers as before
		world.spendTo(ctx, mac, 0)
		chat.answered(ctx, t, "And the interval?")
		mac.requireNotNeeded(ctx, t, sidecar.ComputeActionSearch)
		if balance := readUserTierBalance(t, mac.app); balance.BalanceNanoUsd != 0 || balance.HeldNanoUsd != 0 {
			t.Fatalf("a local answer moved the balance to %+v", balance)
		}
		if calls := len(world.broker.provider.Calls()); calls != 2 {
			t.Fatalf("a local chat made %d provider calls", calls-2)
		}
		world.checkpoint(ctx, userTierNeededLocal, dana)

		// a remote call the balance can't cover: her app hears of it once and opens the sheet, and she says Not now
		remote := mac.openBot(ctx, t, "dana-remote", directFixtureModel, nil)
		refuse := func() *sidecar.HarnessUiRequest {
			t.Helper()
			remote.prompt(ctx, t, userTierRemotePrompt)
			choice := remote.refusal(ctx, t)
			if !strings.Contains(choice.Message, userTierProLine) || slices.Contains(choice.Options, sidecar.HarnessFailureRaiseBudget) {
				t.Fatalf("the refusal in Bot offers %v: %q", choice.Options, choice.Message)
			}
			return choice
		}
		dismiss := func(choice *sidecar.HarnessUiRequest) {
			t.Helper()
			remote.answer(ctx, t, choice, "")
			if reason, message := remote.settled(ctx, t); reason != sidecar.HarnessStopError || strings.Contains(message, "Compute Pro") {
				t.Fatalf("the refused run ended %q: %s", reason, message)
			}
		}
		choice = refuse()
		mac.requireNeeded(ctx, t, sidecar.ComputeActionModel)
		if sheet := openUserTierSheet(t, mac.app, sidecar.ComputeActionModel, true, true); sheet.Sheet != "tiers" || sheet.Plan != "pro" {
			t.Fatalf("Dana's sheet is %+v, want the plans with Compute Pro chosen", sheet)
		}
		if err := mac.app.Compute().NotNow(sidecar.ComputeActionModel); err != nil {
			t.Fatalf("Not now: %v", err)
		}
		dismiss(choice)
		for range 2 {
			dismiss(refuse())
		}
		// the third that day is the gateway's
		if status, body := gateway.ask(ctx, t, directFixtureModel, "Summarize the synthetic notes."); status == 200 || strings.Contains(body, "$") {
			t.Fatalf("the gateway answered with no balance %d %s", status, body)
		}
		mac.requireNotNeeded(ctx, t, sidecar.ComputeActionSearch)

		// what an agent reads: whether the network can pay, never what a plan costs or that there is one
		mac.requireNoPlanForAgents(ctx, t)
		choice = refuse()
		remote.answer(ctx, t, choice, sidecar.HarnessFailureLocal)
		if reason, message := remote.settled(ctx, t); reason != sidecar.HarnessStopEnded {
			t.Fatalf("Bot went on with the local model and ended %q: %s", reason, message)
		}
		calls := local.Calls()
		seen, err := json.Marshal(calls[len(calls)-1].Request)
		if err != nil {
			t.Fatal(err)
		}
		requireNoPlanText(t, "the model Bot went on with", string(seen))
		mac.requireNotNeeded(ctx, t, sidecar.ComputeActionSearch)

		// the next day's first refusal is raised again
		mac.clock.advanceTo(time.Now().Add(24*time.Hour + time.Minute))
		world.broker.clock.Advance(24*time.Hour + time.Minute)
		if err := remote.agent.SetModel(directFixtureModel); err != nil {
			t.Fatal(err)
		}
		choice = refuse()
		mac.requireNeeded(ctx, t, sidecar.ComputeActionModel)
		dismiss(choice)
		if calls := len(world.broker.provider.Calls()); calls != 2 {
			t.Fatalf("%d refused calls reached the provider", calls-2)
		}
		world.checkpoint(ctx, userTierNeededDismissed, dana)
	})
}

// One turn the model answers in full.
func (self *userTierBot) answered(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	self.prompt(ctx, t, text)
	if reason, message := self.settled(ctx, t); reason != sidecar.HarnessStopEnded {
		t.Fatalf("Bot's turn %q ended %q: %s", text, reason, message)
	}
}

// Brings the agent's own tally for today to spent, as its earlier calls would, in the device's budget ledger.
func (self *userTierDevice) spendAgentDay(ctx context.Context, t testing.TB, name string, spent uint64) {
	t.Helper()
	agents, err := self.core.AgentsClient()
	if err != nil {
		t.Fatal(err)
	}
	card, err := agents.Card(ctx, sidecar.AgentName(name))
	if err != nil || card == nil || card.Card == nil || card.Card.AgentId == (sidecar.Id{}) {
		t.Fatalf("read %s's card: %+v, %v", name, card, err)
	}
	ledger, err := self.core.BudgetLedger()
	if err != nil {
		t.Fatal(err)
	}
	day := &sidecar.ComputeBudget{
		Name: sidecar.ComputeBudgetNameAgent, SubjectId: card.Card.AgentId, Period: sidecar.ComputeBudgetPeriodDay,
		DeviceCounts: true, CapNanoUsd: 5_000_000_000,
	}
	if err := spendReviewFixture(ledger, day, spent); err != nil {
		t.Fatal(err)
	}
}

// Publishes what this device recorded, so the person's other devices read it now.
func (self *userTierDevice) flushRecord(ctx context.Context, t testing.TB) {
	t.Helper()
	record, err := self.core.Record()
	if err == nil {
		err = record.Flush(ctx)
	}
	if err != nil {
		t.Fatalf("publish %s's record: %v", self.name, err)
	}
}

// Settles the calls the device finished, each receipt delivered twice, and books them once each.
func (self *userTierSheets) settleCalls(ctx context.Context, device *userTierDevice, count int) {
	t := self.t
	t.Helper()
	calls, _ := device.caller.keeps.snapshot()
	if len(calls) != count {
		t.Fatalf("%s kept %d finished calls, want %d", device.name, len(calls), count)
	}
	before := readUserTierBalance(t, device.app)
	for _, call := range calls {
		self.broker.settleReceipt(ctx, call)
		self.broker.settleReceipt(ctx, call)
	}
	self.book(ctx, device.core.Identity().NetworkId, count)
	after := readUserTierBalance(t, device.app)
	if after.HeldNanoUsd != 0 || after.BalanceNanoUsd != before.BalanceNanoUsd-int64(count)*directFixtureCharge {
		t.Fatalf("%d calls moved %s's balance from %+v to %+v", count, device.name, before, after)
	}
}

// An agent asks MCP whether the network can pay. The answer holds its own budget and no balance, price or plan.
func (self *userTierDevice) requireNoPlanForAgents(ctx context.Context, t testing.TB) {
	t.Helper()
	session, closeSession, err := openAgentsMcp(ctx, self.device, "dana-mcp")
	if err != nil {
		t.Fatal(err)
	}
	defer closeSession()
	result, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "compute_balance", Arguments: map[string]any{}})
	if err != nil || result.IsError {
		t.Fatalf("compute_balance answered %+v, %v", result, err)
	}
	text, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	requireNoPlanText(t, "compute_balance", string(text))
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if strings.HasPrefix(tool.Name, "compute_") && (strings.Contains(tool.Name, "plan") || strings.Contains(tool.Name, "tier") || strings.Contains(tool.Name, "buy")) {
			t.Fatalf("an agent is given the tool %s", tool.Name)
		}
	}
}

// No plan's name, price or grant in what an agent or its model reads.
func requireNoPlanText(t testing.TB, reader, text string) {
	t.Helper()
	for _, word := range []string{"Compute Mini", "Compute Pro", "Compute Ultra", "compute credits each month", "14.99", "29.99", "99.99", "ur compute plan"} {
		if strings.Contains(text, word) {
			t.Fatalf("%s reads %q: %s", reader, word, text)
		}
	}
}

// A harness that reaches the model through ur's gateway.
type userTierGateway struct {
	cli    *userGatewayCli
	script string
	count  int
}

// Sends one Responses request as Codex does, with the key and address its environment holds, and prints the answer.
const userTierGatewayScript = `import json, os, sys, urllib.error, urllib.request
model, prompt = sys.argv[1], sys.argv[2]
body = {"model": model, "store": False, "stream": True, "input": [
    {"type": "message", "role": "user", "content": [{"type": "input_text", "text": prompt}]}]}
call = urllib.request.Request(os.environ["UR_GATEWAY_BASE_URL"].removesuffix("/v1") + "/v1/responses",
    data=json.dumps(body).encode(), method="POST", headers={
        "Authorization": "Bearer " + os.environ["UR_GATEWAY_KEY"], "Content-Type": "application/json",
        "Accept": "text/event-stream", "Session-Id": sys.argv[3]})
try:
    answer = urllib.request.urlopen(call, timeout=60)
    status, text = answer.status, answer.read()
except urllib.error.HTTPError as refused:
    status, text = refused.code, refused.read()
json.dump({"status": status, "body": text.decode()}, sys.stdout)
`

func (self *userTierSheets) openGateway(ctx context.Context, executable string, device *userTierDevice) *userTierGateway {
	t := self.t
	t.Helper()
	cli := newUserGatewayCli(t, ctx, executable, device.core, device.caller.Router)
	script := filepath.Join(cli.home, "harness.py")
	if err := os.WriteFile(script, []byte(userTierGatewayScript), 0o600); err != nil {
		t.Fatal(err)
	}
	return &userTierGateway{cli: cli, script: script}
}

// One prompt under ur gateway run: the status and the whole body the harness was given.
func (self *userTierGateway) ask(ctx context.Context, t testing.TB, model, prompt string) (int, string) {
	t.Helper()
	self.count += 1
	cmd := self.cli.command(ctx, self.cli.executable, "gateway", "run", "codex", "--", "/usr/bin/env", "python3", self.script,
		model, prompt, fmt.Sprintf("dana-gateway-%d", self.count))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	var answer struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	if err != nil || json.Unmarshal(output, &answer) != nil {
		t.Fatalf("ur gateway run codex: %v\n%s\n%s", err, output, stderr.String())
	}
	return answer.Status, answer.Body
}
