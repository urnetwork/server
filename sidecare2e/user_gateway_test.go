//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// GATE-1 to GATE-4: Codex, Claude Code and other harnesses on the local
// gateway, put there through ur, working through the settings it wrote and its
// credential command, then taken off again. The harnesses are the outside
// processes of user_gateway_harness_test.go at the desk of
// user_gateway_desk_test.go.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

// The daily budget an agent starts with (DESIGN-COMPUTE §16.4), what one long call spends of it and what Dana raises it to.
const (
	userGateDayBudget  = 5 * computeLedgerCredit
	userGateDayRaise   = 20 * computeLedgerCredit
	userGateLongInput  = 990_000
	userGateLongCharge = 2 * userGateLongInput * 1000
)

// Dana installs Codex on the gateway, works a day in it on a local, a direct and a TEE model, loses and resumes a
// stream, runs out of her agent's budget and raises it, and uninstalls.
func TestE2eUserGate1(t *testing.T) {
	stock := readUserGatewayStockRun(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	closing := newCaseClose(t, "GATE-1", nil)
	executable := buildUserGatewayUr(t)
	settings := defaultTeeComputeWorldSettings()
	settings.FundingNanoUsd = userGateFunding
	runTeeComputeCase(t, settings, func(ctx context.Context, tee *teeComputeWorld) {
		t, world := tee.t, tee.directComputeWorld
		publishUserGateCatalog(t, ctx, world)
		desk := newUserGateDesk(t, ctx, world, executable, "dana-gateway", tee)

		desk.setModels("codex", directFixtureModel, "model")
		desk.cli.confirm(t, ctx, "write these changes", "install", "codex")
		personal := readUserGateFiles(t, desk.cli.home)
		transcript := desk.installGateway("codex")
		view := desk.disclosure(directFixtureDisclosure)
		if !strings.Contains(transcript, strings.TrimSpace(view.TerminalText())) || !strings.Contains(transcript, "codex --profile ur") {
			t.Fatalf("the install asked without the provider's whole disclosure or named no way to start: %s", transcript)
		}
		profile := readUserGatewayProfile(t, filepath.Join(desk.cli.home, ".codex", "ur.config.toml"))
		grant := desk.grant("codex")
		if want := "http://" + desk.gatewayAddress() + "/v1"; profile.baseUrl != want || profile.model != directFixtureModel || profile.wireApi != "responses" ||
			profile.webSearch != "disabled" || profile.command != executable || len(grant.Grant.Plans) != 0 {
			t.Fatalf("the installed profile %+v does not match the grant %+v at %s", profile, grant.Grant, want)
		}
		for path, content := range personal {
			if after, err := os.ReadFile(path); err != nil || string(after) != content {
				t.Fatalf("the gateway's install changed Dana's own %s: %v", path, err)
			}
		}

		codex := startUserGateHarness(t, ctx, desk.cli, "codex", "codex", "--profile", "ur")
		day := &userGateDay{desk: desk, codex: codex}
		if models := codex.models(); !slices.Contains(models, directFixtureModel) || !slices.Contains(models, userGateLocalModel) || !slices.Contains(models, teeWorldModel) {
			t.Fatalf("Codex is offered %v", models)
		}
		day.workLocal(ctx, t)
		day.workDirect(ctx, t)
		day.workTee(t)
		day.resumeCut(ctx, t)
		day.reuseKey(t)
		day.refuseStrangers(ctx, t)
		day.spendBudget(ctx, t)
		last := day.checkRecord(t)
		if stock != nil {
			stock.checkRecordedEntry(t, ctx, world.World, desk.phone.device.Sidecar().EvsClient(), desk.laptop.vaultId, last)
		}

		codex.close()
		desk.cli.confirm(t, ctx, "take the gateway's settings out", "uninstall", "codex", "--gateway")
		if after := readUserGateFiles(t, desk.cli.home); !maps.Equal(after, personal) {
			t.Fatalf("uninstalling the gateway left %v, want Dana's own files %v", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(personal)))
		}
		removed := desk.cli.status(t, ctx)
		if removed.Listener.Hold || removed.Listener.Serving || len(removed.Grants.Grants) != 0 || len(removed.Grants.Unread) != 0 {
			t.Fatalf("the CLI still reports a gateway grant after uninstall: %+v", removed)
		}
		if connection, err := net.DialTimeout("tcp", strings.TrimSuffix(strings.TrimPrefix(profile.baseUrl, "http://"), "/v1"), time.Second); err == nil {
			connection.Close()
			t.Fatal("the gateway's port still answers after uninstall")
		}
		desk.checkPrivacy(map[string]string{"Dana's local prompt": userGateLocalPrompt, "Dana's prompt": userGateDirectPrompt, "Dana's file": userGateToolOutput,
			"Dana's private question": userGateTeePrompt, "the TEE model's answer": userGateTeeAnswer})
		desk.finish(closing, nil, userGateLocalPrompt, userGateDirectPrompt, userGateToolOutput, userGateTeePrompt, userGateTeeAnswer)
		if stock != nil {
			stock.completed = true
		}
	})
}

const (
	userGateLocalPrompt  = "Which file holds the rehearsal's running order?"
	userGateDirectPrompt = "Compare the poster in this image with the running order file."
	userGateToolOutput   = "running-order.txt: overture, quartet, second arrangement"
	userGateLongPrompt   = "Read the whole season's notes and count the encores."
	userGateCutPrompt    = "Write the programme note, slowly."
	userGateTeePrompt    = "Read the private seating plan."
	userGateTeeAnswer    = "The front row is held for the donors."
	// Token counts the direct provider bills at $1 a million either way.
	userGateTurnInput  = 1200
	userGateTurnOutput = 300
	userGateTurnCharge = (userGateTurnInput + userGateTurnOutput) * 1000
)

// One day's Codex work: each answered call, what it cost and what its record must hold.
type userGateDay struct {
	desk  *userGateDesk
	codex *userGateHarness

	answered []*userGateAnswered
	// Calls the direct provider and the attested machines took, and what they all cost.
	directCount, teeCount int
	spent                 int64
}

// One answered call, as the record and the ledger must have it.
type userGateAnswered struct {
	id, model, route string
	chargeNanoUsd    int64
	contains         []string
	// what a web search found that this call's context quotes, which the record keeps a stub of; empty for none
	searched string
	// the attested machine that answered; empty for none
	machine string
}

// Notes an answered call for the day's end, when the record and the spend are held to it.
func (self *userGateDay) note(t testing.TB, reply *userGateHarnessReply, answer *userGateAnswered) *userGateResponseAnswer {
	t.Helper()
	response := reply.response(t)
	answer.id = response.id
	self.answered = append(self.answered, answer)
	self.spent += answer.chargeNanoUsd
	return response
}

// A provider's answer with the case's own counts.
func userGateDirectTurn(match string, deltas ...string) *computetest.FakeInferenceTurn {
	return &computetest.FakeInferenceTurn{Match: match, Deltas: deltas,
		Usage: &computetest.FakeInferenceUsage{InputTokens: userGateTurnInput, OutputTokens: userGateTurnOutput}}
}

// The local model asks for a tool, Codex runs it and sends its output, and the model answers from it. Nothing is
// charged and the hosted search Codex lists never reaches the engine.
func (self *userGateDay) workLocal(ctx context.Context, t testing.TB) {
	t.Helper()
	const callId, answer = "call_local_1", "The running order is in running-order.txt."
	usage := &sidecar.InferUsage{InputTokens: 21, OutputTokens: 8}
	if err := self.desk.local.Script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: userGateLocalPrompt}, Usage: usage,
			ToolCalls: []*computetest.ScriptedToolCall{{Id: callId, Name: "shell", Arguments: `{"command":"cat running-order.txt"}`}}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: callId}, Usage: usage, Text: []string{answer}},
	); err != nil {
		t.Fatal(err)
	}
	request := &userGateResponse{model: userGateLocalModel, prompt: userGateLocalPrompt, tools: []string{"shell"}}
	first := self.note(t, self.codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}),
		&userGateAnswered{model: userGateLocalModel, route: "local", contains: []string{userGateLocalPrompt}})
	if len(first.calls) != 1 || first.calls[0].Name != "shell" {
		t.Fatalf("Codex was asked for the tools %+v", first.calls)
	}
	request.items = userGateToolItems(first.calls[0], userGateToolOutput)
	second := self.note(t, self.codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}),
		&userGateAnswered{model: userGateLocalModel, route: "local", contains: []string{userGateLocalPrompt, userGateToolOutput}})
	calls := self.desk.local.Calls()
	if second.text != answer || len(calls) != 2 || self.desk.local.Remaining() != 0 {
		t.Fatalf("the local model took %d calls and answered %q", len(calls), second.text)
	}
	for _, call := range calls {
		if len(call.Request.Tools) != 1 || call.Request.Tools[0].Name != "shell" || call.Request.Binding == nil || call.Request.Binding.Handle == "" {
			t.Fatalf("the local model was given the tools %+v under %+v", call.Request.Tools, call.Request.Binding)
		}
	}
}

// A tool call and its output as Codex sends them back.
func userGateToolItems(call *userGateResponseCall, output string) []any {
	return []any{
		map[string]any{"type": "function_call", "call_id": call.CallId, "name": call.Name, "arguments": call.Arguments},
		map[string]any{"type": "function_call_output", "call_id": call.CallId, "output": output},
	}
}

// The direct model reads an image and a tool's output, then a session of several hundred kilobytes: the provider takes
// each request whole, without the hosted search.
func (self *userGateDay) workDirect(ctx context.Context, t testing.TB) {
	t.Helper()
	const callId, answer = "call_direct_1", "The poster names the quartet second, as the file does."
	first := userGateDirectTurn(userGateDirectPrompt, "I will read the file.")
	first.ToolCalls = []*computetest.ScriptedToolCall{{Id: callId, Name: "shell", Arguments: `{"command":"cat running-order.txt"}`}}
	history := strings.Repeat("Season note: the quartet played an encore. ", 9000)
	self.desk.world.provider.Script(first, userGateDirectTurn(callId, answer), userGateDirectTurn(userGateLongPrompt, "Nine thousand encores."))
	image := userGateImage(t)
	request := &userGateResponse{model: directFixtureModel, prompt: userGateDirectPrompt, image: image, tools: []string{"shell"}}
	asked := self.note(t, self.codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}),
		&userGateAnswered{model: directFixtureModel, route: "direct", chargeNanoUsd: userGateTurnCharge, contains: []string{userGateDirectPrompt}})
	if len(asked.calls) != 1 || asked.calls[0].Arguments != `{"command":"cat running-order.txt"}` {
		t.Fatalf("the direct model's tool call reached Codex as %+v", asked.calls)
	}
	request.items = userGateToolItems(asked.calls[0], userGateToolOutput)
	if done := self.note(t, self.codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}),
		&userGateAnswered{model: directFixtureModel, route: "direct", chargeNanoUsd: userGateTurnCharge, contains: []string{userGateDirectPrompt, userGateToolOutput}}); done.text != answer {
		t.Fatalf("the direct model answered Codex %q", done.text)
	}
	long := &userGateResponse{model: directFixtureModel, prompt: userGateLongPrompt, history: history}
	self.note(t, self.codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: long.body(t)}),
		&userGateAnswered{model: directFixtureModel, route: "direct", chargeNanoUsd: userGateTurnCharge, contains: []string{userGateLongPrompt, history}})
	self.directCount += 3
	calls := self.desk.awaitProviderCalls(self.directCount)
	for index, want := range [][]string{{userGateDirectPrompt, image}, {userGateDirectPrompt, image, callId, userGateToolOutput}, {history, userGateLongPrompt}} {
		body := string(calls[index].Body)
		for _, text := range want {
			if !strings.Contains(body, text) {
				t.Fatalf("the provider's request %d lacks %d bytes of the session", index+1, len(text))
			}
		}
		if strings.Contains(body, "web_search") {
			t.Fatalf("the hosted search reached the provider: %s", body[:min(len(body), 2000)])
		}
	}
}

// A small picture, as Codex attaches one.
func userGateImage(t testing.TB) string {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, 32, 24))
	for x := range 32 {
		picture.Set(x, x%24, color.RGBA{R: uint8(8 * x), G: 90, B: 160, A: 255})
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, picture); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(encoded.Bytes())
}

// A model in a TEE answers through the same gateway once the laptop verified the machine's evidence. The request leaves
// the laptop sealed to that machine, without the hosted search, and costs what the machine counted.
func (self *userGateDay) workTee(t testing.TB) {
	t.Helper()
	const input, output = 1200, 300
	chutes := self.desk.tee.chutes
	if err := chutes.Script(&computetest.FakeTeeTurn{Match: userGateTeePrompt, Text: userGateTeeAnswer,
		Usage: &computetest.FakeInferenceUsage{InputTokens: input, OutputTokens: output}}); err != nil {
		t.Fatal(err)
	}
	prices := self.desk.tee.teeSettings
	charge := (input*prices.InputMicroUsdPerMillion + output*prices.OutputMicroUsdPerMillion) / 1000
	request := &userGateResponse{model: teeWorldModel, prompt: userGateTeePrompt, tools: []string{"shell"}}
	answer := &userGateAnswered{model: teeWorldModel, route: "tee", chargeNanoUsd: charge, contains: []string{userGateTeePrompt}}
	response := self.note(t, self.codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}), answer)
	self.teeCount++
	calls := chutes.Calls()
	if response.text != userGateTeeAnswer || len(calls) != 1 || calls[0].Err != nil || len(chutes.PlainRequests()) != 0 {
		t.Fatalf("the TEE model answered %q after %d sealed calls and %d outside its machines", response.text, len(calls), len(chutes.PlainRequests()))
	}
	call := calls[0]
	if !bytes.Contains(call.Body, []byte(userGateTeePrompt)) || !bytes.Contains(call.Body, []byte(`"shell"`)) || bytes.Contains(call.Body, []byte("web_search")) {
		t.Fatalf("the machine opened %s", call.Body)
	}
	if bytes.Contains(call.Envelope, []byte(userGateTeePrompt)) || bytes.Contains(call.Sent, []byte(userGateTeeAnswer)) {
		t.Fatal("the relay carried the call in the clear")
	}
	answer.machine = call.InstanceId
}

// Codex loses the stream after its first words and sends the same request again: it joins the one call still running,
// takes the whole answer, and pays once.
func (self *userGateDay) resumeCut(ctx context.Context, t testing.TB) {
	t.Helper()
	stall := computetest.NewScriptedStall(1)
	defer stall.Release()
	turn := userGateDirectTurn(userGateCutPrompt, "Tonight the quartet ", "plays the second arrangement.")
	turn.Stall = stall
	self.desk.world.provider.Script(turn)
	order := &userGateHarnessOrder{Path: "/v1/responses", Body: (&userGateResponse{model: directFixtureModel, prompt: userGateCutPrompt}).body(t)}
	cut := self.codex.start(order)
	awaitUserGateStall(t, ctx, stall, cut)
	cut.cancel()
	resumed := self.codex.start(order)
	stall.Release()
	response := self.note(t, resumed.reply(), &userGateAnswered{model: directFixtureModel, route: "direct", chargeNanoUsd: userGateTurnCharge, contains: []string{userGateCutPrompt}})
	if response.text != "Tonight the quartet plays the second arrangement." {
		t.Fatalf("the resumed stream answered %q", response.text)
	}
	self.directCount++
	self.desk.awaitProviderCalls(self.directCount)
}

// A key that already carried one request carries no other.
func (self *userGateDay) reuseKey(t testing.TB) {
	t.Helper()
	const prompt = "Name the soloist."
	self.desk.world.provider.Script(userGateDirectTurn(prompt, "The cellist."))
	keyed := map[string]string{"Idempotency-Key": "dana-key-1"}
	first := &userGateResponse{model: directFixtureModel, prompt: prompt}
	self.note(t, self.codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: first.body(t), Header: keyed}),
		&userGateAnswered{model: directFixtureModel, route: "direct", chargeNanoUsd: userGateTurnCharge, contains: []string{prompt}})
	other := &userGateResponse{model: directFixtureModel, prompt: "Name the conductor."}
	self.codex.call(&userGateHarnessOrder{Path: "/v1/responses", Body: other.body(t), Header: keyed}).
		refused(t, http.StatusUnprocessableEntity, "idempotency_key_reused")
	self.directCount++
	self.desk.awaitProviderCalls(self.directCount)
}

// A page, another host's name, a program with no token and a token that lapsed all get nothing; Codex itself renews its
// token by its credential command and goes on.
func (self *userGateDay) refuseStrangers(ctx context.Context, t testing.TB) {
	t.Helper()
	request := &userGateResponse{model: directFixtureModel, prompt: "From somewhere else."}
	order := func(header map[string]string) *userGateHarnessOrder {
		return &userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t), Header: header}
	}
	for name, stranger := range map[string]struct {
		header map[string]string
		status int
	}{
		"another host's name": {header: map[string]string{"Host": "gateway.example"}, status: http.StatusMisdirectedRequest},
		"a page's origin":     {header: map[string]string{"Origin": "https://page.example"}, status: http.StatusForbidden},
		"a cross-site fetch":  {header: map[string]string{"Sec-Fetch-Site": "cross-site"}, status: http.StatusForbidden},
	} {
		if reply := self.codex.call(order(stranger.header)); reply.Status != stranger.status {
			t.Fatalf("%s got HTTP %d, want %d: %s", name, reply.Status, stranger.status, reply.Body)
		}
	}
	stale := self.codex.token()
	self.desk.tokenClock.Advance(61 * time.Minute)
	for _, token := range []string{"none", sidecar.GatewayTokenPrefix + strings.Repeat("A", 43), stale} {
		if reply := sendUserGatePasted(t, ctx, self.desk, token, order(nil)); reply.Status != http.StatusUnauthorized {
			t.Fatalf("another program's token got HTTP %d: %s", reply.Status, reply.Body)
		}
	}
	reply := self.codex.call(&userGateHarnessOrder{Method: http.MethodGet, Path: "/v1/models"})
	if reply.Status != http.StatusOK || !reply.Refreshed || self.codex.token() == stale {
		t.Fatalf("Codex did not renew its lapsed token: HTTP %d, %t", reply.Status, reply.Refreshed)
	}
	self.desk.awaitProviderCalls(self.directCount)
}

// The agent's daily budget as GET /v1/ur/balance shows it to Codex.
func (self *userGateDay) budget(t testing.TB) *sidecar.GatewayBalanceAnswer {
	t.Helper()
	reply := self.codex.call(&userGateHarnessOrder{Method: http.MethodGet, Path: "/v1/ur/balance"})
	answer := &sidecar.GatewayBalanceAnswer{}
	if err := json.Unmarshal([]byte(reply.Body), answer); err != nil || reply.Status != http.StatusOK {
		t.Fatalf("Codex's balance: HTTP %d %s, %v", reply.Status, reply.Body, err)
	}
	grant := self.desk.grant("codex").Grant
	if answer.GrantId != grant.GrantId || answer.Harness != "codex" || !answer.CanPay || answer.Budget == nil || answer.Budget.Day == nil ||
		answer.Budget.Day.CapNanoUsd == nil || strings.Contains(reply.Body, "balance_nano_usd") {
		t.Fatalf("Codex's balance reads %s", reply.Body)
	}
	return answer
}

// Two long calls spend most of the agent's day, a third does not fit and is refused before any provider sees it, and
// after Dana raises the budget on her phone's approval the same request goes through.
func (self *userGateDay) spendBudget(ctx context.Context, t testing.TB) {
	t.Helper()
	if budget := self.budget(t); *budget.Budget.Day.CapNanoUsd != userGateDayBudget {
		t.Fatalf("Codex sees a daily budget of %d", *budget.Budget.Day.CapNanoUsd)
	}
	long := func(prompt string) *userGateHarnessOrder {
		return &userGateHarnessOrder{Path: "/v1/responses", Body: (&userGateResponse{model: userGateLongModel, prompt: prompt}).body(t)}
	}
	turn := func(prompt string) {
		self.desk.world.provider.Script(&computetest.FakeInferenceTurn{Match: prompt, Deltas: []string{"The season in one line."},
			Usage: &computetest.FakeInferenceUsage{InputTokens: userGateLongInput}})
	}
	answered := func(prompt string) {
		t.Helper()
		self.note(t, self.codex.call(long(prompt)), &userGateAnswered{model: userGateLongModel, route: "direct", chargeNanoUsd: userGateLongCharge, contains: []string{prompt}})
		self.directCount++
		self.desk.awaitProviderCalls(self.directCount)
	}
	for _, prompt := range []string{"Summarize the first season.", "Summarize the second season."} {
		turn(prompt)
		answered(prompt)
	}
	const third = "Summarize the third season."
	refusal := self.codex.call(long(third)).refused(t, 0, string(sidecar.InferErrorInsufficientQuota))
	if refusal.Status < 400 || refusal.Status >= 500 || !strings.Contains(refusal.Message, "budget") {
		t.Fatalf("Codex was told %+v when the budget ran out", refusal)
	}
	self.desk.awaitProviderCalls(self.directCount)
	self.desk.raiseBudget(self.desk.grant("codex").Grant.AgentId, userGateDayBudget, userGateDayRaise)
	turn(third)
	answered(third)
	if budget := self.budget(t); *budget.Budget.Day.CapNanoUsd != userGateDayRaise {
		t.Fatalf("Codex sees a daily budget of %d after Dana raised it", *budget.Budget.Day.CapNanoUsd)
	}
}

// Every answered call is one charge under Codex's agent on the app's screens and one signed record entry whose context
// is the whole request, read on the phone. Answers the last direct call's entries.
func (self *userGateDay) checkRecord(t testing.TB) [3]*sidecar.RecordReadEntry {
	t.Helper()
	paidCount := self.directCount + self.teeCount
	charges := self.desk.checkLedger(paidCount, self.spent)
	agentId := self.desk.grant("codex").Grant.AgentId
	amounts := []int64{}
	for _, charge := range charges {
		if charge.AgentId == nil || *charge.AgentId != agentId || charge.OverrunNanoUsd != 0 {
			t.Fatalf("a charge is not Codex's agent's own: %+v", charge)
		}
		amounts = append(amounts, charge.AmountNanoUsd)
	}
	if spend := self.desk.spendByAgent(); len(spend) != 1 || spend[agentId] == nil || spend[agentId].AmountNanoUsd != self.spent || spend[agentId].Count != int64(paidCount) {
		t.Fatalf("the spend screen shows %+v by agent", spend)
	}
	if recorded := self.desk.recordedCalls(); len(recorded) != len(self.answered) {
		t.Fatalf("the phone reads %d model calls, want %d", len(recorded), len(self.answered))
	}
	runs := map[string]bool{}
	want := []int64{}
	var last *userGateRecordedCall
	for _, answer := range self.answered {
		call := self.desk.recordedCall(answer.id)
		if call.body.GetModel() != answer.model || call.body.GetRoute() != answer.route || !call.body.GetContext().GetExact() {
			t.Fatalf("a %s call is recorded as %v", answer.route, call.body)
		}
		if int64(call.body.GetReportedMicroUsd())*1000 != answer.chargeNanoUsd {
			t.Fatalf("the record says %d micro-USD of a %s call's charge of %d nano-USD", call.body.GetReportedMicroUsd(), answer.route, answer.chargeNanoUsd)
		}
		if answer.route != "local" {
			want = append(want, answer.chargeNanoUsd)
		}
		if answer.route == "direct" {
			last = call
		}
		if answer.route == "tee" {
			if call.body.GetPlatform().GetEvidence() != sidecar.RecordModelEvidenceAttested {
				t.Fatalf("the attested machine's call is recorded as %v", call.body)
			}
			(&userModel4Person{world: self.desk.tee}).checkAttestation("the record", call.body.GetAttestation(), answer.machine)
		}
		text := self.desk.recordedContext(call)
		for _, part := range answer.contains {
			if !strings.Contains(text, part) {
				t.Fatalf("the recorded context of %q lacks %d bytes of it", answer.contains[0], len(part))
			}
		}
		runs[string(call.entry.Header.Header.GetRunId())] = true
	}
	slices.Sort(amounts)
	slices.Sort(want)
	if !slices.Equal(amounts, want) || len(runs) != 1 {
		t.Fatalf("the charges %v are not the recorded calls' %v, in %d runs", amounts, want, len(runs))
	}
	return self.desk.recordedEntries(last)
}

// Codex's whole session of 30 MiB reaches a local model in one request and stands in the record, whole. With chaos
// evs takes a push of it and its answer is lost.
func TestE2eUserGate1LongSession(t *testing.T) {
	run := newUserVariantRun(t, "GATE-1", "recorded")
	closing := newCaseClose(t, "GATE-1", nil)
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		publishUserGateCatalog(t, ctx, world)
		desk := newUserGateDesk(t, ctx, world, executable, "dana-long", nil)
		desk.setModels("codex", userGateLocalModel, "model")
		desk.installGateway("codex")
		codex := startUserGateHarness(t, ctx, desk.cli, "codex", "codex", "--profile", "ur")
		const prompt, line = "Find the last encore.", "Season note 0000000: the quartet played an encore.\n"
		var history strings.Builder
		for index := 0; history.Len() < 30*1024*1024-len(line); index++ {
			fmt.Fprintf(&history, "Season note %07d: the quartet played an encore.\n", index)
		}
		if err := desk.local.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt}, Text: []string{"In the last note."},
			Usage: &sidecar.InferUsage{InputTokens: 30, OutputTokens: 5}}); err != nil {
			t.Fatal(err)
		}
		request := &userGateResponse{model: userGateLocalModel, prompt: prompt, history: history.String()}
		path := filepath.Join(desk.directory, "session.json")
		if err := os.WriteFile(path, []byte(request.body(t)), 0o600); err != nil {
			t.Fatal(err)
		}
		disturbed := run.Disturb(t, world.World, 0, 1, userLostPush(1, desk.laptop.vaultId))
		response := codex.call(&userGateHarnessOrder{Path: "/v1/responses", BodyFile: path}).response(t)
		calls := desk.local.Calls()
		// Codex's instructions, the notes, the answer to them and the question
		if len(calls) != 1 || len(calls[0].Request.Messages) != 4 || calls[0].Request.Messages[1].Text() != history.String() ||
			calls[0].Request.Messages[3].Text() != prompt {
			t.Fatalf("the local model did not see the whole session in its %d calls", len(calls))
		}
		// the record holds JSON items, whose lines end escaped
		recorded := desk.recordedContext(desk.recordedCall(response.id))
		if !strings.Contains(recorded, prompt) || !strings.Contains(recorded, strings.ReplaceAll(history.String(), "\n", `\n`)) {
			t.Fatalf("the long session's record holds %d bytes and not the whole session", len(recorded))
		}
		disturbed()
		past := &userGateResponse{model: userGateLocalModel, prompt: prompt, history: history.String() + strings.Repeat("x", 2*1024*1024)}
		if err := os.WriteFile(path, []byte(past.body(t)), 0o600); err != nil {
			t.Fatal(err)
		}
		if reply := codex.call(&userGateHarnessOrder{Path: "/v1/responses", BodyFile: path}); reply.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("a session past the gateway's 32 MiB got HTTP %d: %s", reply.Status, reply.Body)
		}
		if len(desk.local.Calls()) != 1 {
			t.Fatal("a session past the gateway's bound reached the model")
		}
		desk.finish(closing, nil, prompt, line)
		run.Complete()
	})
}

// Dana's daemon restarts for an update while Codex's call runs: the call ends first and is answered whole, a new one
// waits for the daemon to return, and nothing is asked, charged or recorded twice. With chaos evs takes a push of the
// record and its answer is lost: the first since the call the restart waits for began, or since the daemon stopped.
func TestE2eUserGate1PlannedRestart(t *testing.T) {
	run := newUserVariantRun(t, "GATE-1", "recorded")
	closing := newCaseClose(t, "GATE-1", nil)
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		publishUserGateCatalog(t, ctx, world)
		desk := newUserGateDesk(t, ctx, world, executable, "dana-restart", nil)
		desk.setModels("codex", directFixtureModel, "model")
		desk.installGateway("codex")
		address := desk.gatewayAddress()
		codex := startUserGateHarness(t, ctx, desk.cli, "codex", "codex", "--profile", "ur")
		day := &userGateDay{desk: desk, codex: codex}
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		turn := userGateDirectTurn(userGateCutPrompt, "Tonight the quartet ", "plays the second arrangement.")
		turn.Stall = stall
		world.provider.Script(turn)
		order := func(prompt string) *userGateHarnessOrder {
			return &userGateHarnessOrder{Path: "/v1/responses", Body: (&userGateResponse{model: directFixtureModel, prompt: prompt}).body(t)}
		}
		before := run.Disturb(t, world.World, 0, 2, userLostPush(1, desk.laptop.vaultId))
		running := codex.start(order(userGateCutPrompt))
		awaitUserGateStall(t, ctx, stall, running)
		// new calls are told to come back while the old one still runs
		stopped := desk.drainDaemon(codex)
		const later = "After the restart."
		codex.call(order(later)).refused(t, http.StatusServiceUnavailable, sidecar.GatewayErrorCodeDraining)
		// the daemon the call runs on still answers ur and the app
		if held := desk.balance(); held.HeldNanoUsd == 0 || desk.gatewayAddress() != address {
			t.Fatalf("while its last call ends the daemon shows %+v", held)
		}
		if !running.pending() {
			t.Fatal("the planned restart ended a running call")
		}
		stall.Release()
		if response := day.note(t, running.reply(), &userGateAnswered{model: directFixtureModel, route: "direct", chargeNanoUsd: userGateTurnCharge, contains: []string{userGateCutPrompt}}); response.text != "Tonight the quartet plays the second arrangement." {
			t.Fatalf("the call across the restart answered %q", response.text)
		}
		day.directCount++
		<-stopped
		desk.stopDaemon()
		after := run.Disturb(t, world.World, 1, 2, userLostPush(1, desk.laptop.vaultId))
		desk.startDaemon()
		if again := desk.gatewayAddress(); again != address {
			t.Fatalf("the gateway came back at %s, not %s, so Codex's settings no longer reach it", again, address)
		}
		world.provider.Script(userGateDirectTurn(later, "The second half."))
		day.note(t, codex.call(order(later)), &userGateAnswered{model: directFixtureModel, route: "direct", chargeNanoUsd: userGateTurnCharge, contains: []string{later}})
		day.directCount++
		desk.awaitProviderCalls(day.directCount)
		day.checkRecord(t)
		// what a call left to record is pushed after its answer, and may still wait as its daemon stops
		before()
		after()
		desk.finish(closing, nil, userGateCutPrompt, later, "The second half.")
		run.Complete()
	})
}

// Dana installs Claude Code on the gateway, works a day in it with tools, subagents, an image, a pause and a search,
// and uninstalls. With chaos evs takes an entry of the session's record and its answer is lost, in the tools' part of the
// day, at the search or after the long prompt.
func TestE2eUserGate2(t *testing.T) {
	run := newUserVariantRun(t, "GATE-2", "recorded")
	closing := newCaseClose(t, "GATE-2", nil)
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		search := startUserGateSearch(t, ctx, world)
		if err := closing.Surprises().Expect("the world gives the signer no refill account, so its hourly refill has none to draw on",
			sidecartest.CaseSurpriseError, `\[searchsigner\] compute_search_float's pass failed: failed$`, 1, 1); err != nil {
			t.Fatal(err)
		}
		publishUserGateCatalog(t, ctx, world, search.list)
		desk := newUserGateDesk(t, ctx, world, executable, "dana-claude", nil)
		search.install(desk)

		desk.setModels("claude", directFixtureModel, "opus", "sonnet")
		desk.setModels("claude", userGateLocalModel, "haiku")
		desk.cli.confirm(t, ctx, "write these changes", "install", "claude")
		personal := readUserGateFiles(t, desk.cli.home)
		transcript := desk.installGateway("claude")
		if !strings.Contains(transcript, "inference:engy") || !strings.Contains(transcript, "search:parallel") || !strings.Contains(transcript, "run ur claude") {
			t.Fatalf("the install did not disclose the provider and the web search, or name how to start: %s", transcript)
		}
		checkUserGateClaudeSettings(t, desk, personal)

		// Claude Code starts while the gateway is down, is refused, and goes on once it is back
		desk.gateway.Close()
		claude := startUserGateHarness(t, ctx, desk.cli, "claude", "ur", "claude")
		day := &userGateClaudeDay{desk: desk, claude: claude, search: search}
		early := day.message("Is anyone there?")
		if reply := claude.start(early.order(t)).reply(); !strings.Contains(reply.Error, "no token: ") || !strings.Contains(reply.Error, sidecar.ErrGatewayNotServing.Error()) ||
			len(world.provider.Calls()) != 0 {
			t.Fatalf("while the gateway is down Claude Code was told HTTP %d %q %s", reply.Status, reply.Error, reply.Body)
		}
		desk.settings.Gateway.KeepaliveInterval = userGateKeepalive
		desk.stopDaemon()
		desk.startDaemon()
		world.provider.Script(userGateDirectTurn(early.prompt, "Yes."))
		day.startSession(t)
		day.answer(t, claude.call(early.order(t)), early.prompt)

		losses := []func(){}
		loses := func(point uint64) {
			losses = append(losses, run.Disturb(t, world.World, point, 3, userLostPush(1, desk.laptop.vaultId)))
		}
		loses(0)
		day.work(ctx, t)
		day.unknownNames(t)
		loses(1)
		day.searchWeb(ctx, t)
		day.refuseTool(t)
		loses(2)
		day.overflow(t)
		day.checkStatus(t)
		day.checkRecord(ctx, t)
		for _, over := range losses {
			over()
		}

		claude.close()
		desk.cli.confirm(t, ctx, "take the gateway's settings out", "uninstall", "claude", "--gateway")
		if after := readUserGateFiles(t, desk.cli.home); !maps.Equal(after, personal) {
			t.Fatalf("uninstalling the gateway left %v, want Dana's own files %v", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(personal)))
		}
		if removed := desk.cli.status(t, ctx); removed.Listener.Serving || len(removed.Grants.Grants) != 0 {
			t.Fatalf("the CLI still reports a gateway grant after uninstall: %+v", removed)
		}
		desk.checkPrivacy(map[string]string{"Dana's prompt": userGateClaudePrompt, "Dana's file": userGateToolOutput,
			"a search's objective": userGateSearchObjective, "a search's query": userGateSearchQuery})
		desk.finish(closing, nil, userGateClaudePrompt, userGateToolOutput, userGateSearchObjective, userGateSearchQuery)
		run.Complete()
	})
}

// Many sessions send the same words at once. Each call is its own: its answer, its charge and its record, across a cut
// stream, a restart of the broker and of the daemon, a revoked grant, a lapsed hour and a limited-use mark. With chaos evs
// takes an entry of one of three rounds of calls and its answer is lost.
func TestE2eUserGate3(t *testing.T) {
	run := newUserVariantRun(t, "GATE-3", "default")
	closing := newCaseClose(t, "GATE-3", nil)
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		// what a run marked for limited use may still reach
		signUserGatePolicy(t, world, func(policy *sidecar.ComputePolicy) {
			policy.Direct.LimitedUse = []string{strings.TrimSuffix(userGateLongModel, "-off")}
		})
		publishUserGateCatalog(t, ctx, world, narrowUserGateWindows)
		desk := newUserGateDesk(t, ctx, world, executable, "dana-sessions", nil)
		desk.setModels("codex", directFixtureModel, "model")
		desk.setModels("claude", directFixtureModel, "opus", "sonnet", "haiku")
		// Codex gets ur's hooks and its MCP server too
		desk.cli.confirm(t, ctx, "write these changes", "install", "codex")
		desk.installGateway("codex")
		desk.installGateway("claude")

		harnesses := map[string]*userGateHarness{}
		open := func(name, harness string, command ...string) *userGateHarness {
			t.Helper()
			opened := startUserGateHarness(t, ctx, desk.cli, harness, command...)
			harnesses[name] = opened
			return opened
		}
		sessions := []*userGateSession{}
		codexOrder := func(prompt string) *userGateHarnessOrder {
			return &userGateHarnessOrder{Path: "/v1/responses", Body: (&userGateResponse{model: directFixtureModel, prompt: prompt}).body(t)}
		}
		for _, name := range []string{"codex one", "codex two"} {
			codex := open(name, "codex", "codex", "--profile", "ur")
			sessions = append(sessions, &userGateSession{name: name, harness: "codex",
				start: func(prompt string) *userGateHarnessWait { return codex.start(codexOrder(prompt)) },
				read:  func(reply *userGateHarnessReply) *userGateResponseAnswer { return reply.response(t) }})
		}
		// its person's first words bind Codex two's session, so its MCP server and its model calls act in one run
		desk.reportHook(harnesses["codex two"], "UserPromptSubmit", map[string]any{"session_id": "gate-3-codex-two", "prompt": userGateBurstPrompt,
			"model": directFixtureModel, "permission_mode": "default",
			"transcript_path": filepath.Join(desk.cli.home, ".codex", "sessions", "gate-3-codex-two.jsonl")}, ".codex", "hooks.json")
		for _, name := range []string{"claude one", "claude two"} {
			claude := open(name, "claude", "ur", "claude")
			sessions = append(sessions, &userGateSession{name: name, harness: "claude",
				start: func(prompt string) *userGateHarnessWait {
					return claude.start((&userGateMessage{model: directFixtureModel, prompt: prompt}).order(t))
				},
				read: func(reply *userGateHarnessReply) *userGateResponseAnswer {
					message := reply.message(t)
					return &userGateResponseAnswer{id: message.id, text: message.text}
				}})
		}
		// a person at a terminal gets a token that names no harness's process
		pasted := strings.TrimSpace(desk.converse(nil, "gateway", "token", "--harness=codex"))
		if !strings.HasPrefix(pasted, sidecar.GatewayTokenPrefix) || strings.ContainsAny(pasted, " \n") {
			t.Fatal("ur gateway token printed more than a token at the terminal")
		}
		sessions = append(sessions, &userGateSession{name: "pasted", harness: "codex",
			start: func(prompt string) *userGateHarnessWait {
				return startUserGatePasted(t, ctx, desk, pasted, codexOrder(prompt))
			},
			read: func(reply *userGateHarnessReply) *userGateResponseAnswer { return reply.response(t) }})
		grants, err := desk.ur("gateway", "grants")
		if err != nil || !strings.Contains(grants, "1 token(s) bind no harness process") {
			t.Fatalf("ur gateway grants does not show the pasted token unbound: %v: %s", err, grants)
		}

		// five identical requests at once; meanwhile Dana starts OpenCode, whose grant is made under the open streams
		burst := newUserGateBurst(t, desk, userGateBurstPrompt, 6)
		defer burst.release()
		waits := map[string]*userGateHarnessWait{}
		for _, session := range sessions {
			waits[session.name] = session.start(userGateBurstPrompt)
		}
		burst.awaitTaken(ctx, slices.Collect(maps.Values(waits))...)
		config, err := desk.ur("gateway", "config", "opencode", "--model="+directFixtureModel)
		if err != nil || !strings.Contains(config, "ur gateway run opencode -- opencode") || !strings.Contains(config, directFixtureModel) ||
			!strings.Contains(config, sidecar.GatewayRunBaseUrlVariable) || strings.Contains(config, sidecar.GatewayTokenPrefix) {
			t.Fatalf("ur gateway config opencode: %v: %s", err, config)
		}
		// the runner is given the last of a token's hour, by its own clock too, and OpenCode's stream outlives it
		hour := desk.settings.Gateway.TokenLife
		desk.tokenClock.Advance(userGateRunnerHourLeft - hour)
		opencode := open("opencode", "opencode", "ur", "gateway", "run", "opencode", "--", "opencode")
		chat := &userGateSession{name: "opencode", harness: "opencode",
			start: func(prompt string) *userGateHarnessWait {
				return opencode.start(userGateChatOrder(t, directFixtureModel, prompt))
			},
			read: func(reply *userGateHarnessReply) *userGateResponseAnswer { return reply.chat(t) }}
		sessions = append(sessions, chat)
		waits[chat.name] = chat.start(userGateBurstPrompt)
		burst.awaitTaken(ctx, slices.Collect(maps.Values(waits))...)
		desk.tokenClock.Advance(hour - userGateRunnerHourLeft)
		runnerLapsed := time.After(userGateRunnerHourLeft)

		// Codex one loses its stream and asks again: it joins its own call and no other's
		burstCut := newUserGateBurst(t, desk, userGateNextPrompt, 1)
		defer burstCut.release()
		cut := harnesses["codex one"].start(codexOrder(userGateNextPrompt))
		burstCut.awaitTaken(ctx, cut)
		cut.cancel()
		joined := harnesses["codex one"].start(codexOrder(userGateNextPrompt))

		// the broker restarts and Claude Code's grant is revoked while all seven streams are open
		if err := world.Restart(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		world.awaitBroker(ctx)
		claudeGrant := desk.grant("claude").Grant
		claudeToken := harnesses["claude one"].token()
		if output, err := desk.ur("gateway", "grants", "revoke", claudeGrant.GrantId.String()); err != nil {
			t.Fatalf("revoke Claude Code's grant: %v: %s", err, output)
		}
		for _, name := range []string{"claude one", "claude two"} {
			reply := harnesses[name].start((&userGateMessage{model: directFixtureModel, prompt: "After the revoke."}).order(t)).reply()
			if !strings.Contains(reply.Error, "the credential command") {
				t.Fatalf("%s went on after its grant was revoked: HTTP %d %s %s", name, reply.Status, reply.Error, reply.Body)
			}
		}
		if reply := sendUserGatePasted(t, ctx, desk, claudeToken, (&userGateMessage{model: directFixtureModel, prompt: "From another program."}).order(t)); reply.Status != http.StatusUnauthorized {
			t.Fatalf("a revoked grant's token served another program: HTTP %d %s", reply.Status, reply.Body)
		}

		// a program OpenCode's runner did not start gets nothing from its port, whatever it sends
		runnerKey := opencode.call(&userGateHarnessOrder{Op: "token"}).Token
		outside := userGateOutsideCall(t, ctx, opencode.baseUrl, runnerKey, userGateChatOrder(t, directFixtureModel, "From outside the runner."))
		outside.refused(t, http.StatusForbidden, "not_the_harness")

		losses := []func(){}
		loses := func(point uint64) {
			losses = append(losses, run.Disturb(t, world.World, point, 3, userLostPush(1, desk.laptop.vaultId)))
		}
		loses(0)
		burst.release()
		burstCut.release()
		for _, session := range sessions {
			session.answers, session.restartCount = append(session.answers, session.read(waits[session.name].reply())), 1
		}
		sessions[0].answers, sessions[0].restartCount = append(sessions[0].answers, joined.reply().response(t)), 2
		callCount := 7
		desk.awaitProviderCalls(callCount)

		// the daemon restarts during the next burst; every session goes on with the token it holds
		live := slices.DeleteFunc(slices.Clone(sessions), func(session *userGateSession) bool { return session.harness == "claude" })
		again := newUserGateBurst(t, desk, userGateBurstPrompt, len(live))
		defer again.release()
		running := []*userGateHarnessWait{}
		for _, session := range live {
			waits[session.name] = session.start(userGateBurstPrompt)
			running = append(running, waits[session.name])
		}
		again.awaitTaken(ctx, running...)
		loses(1)
		stopped := desk.drainDaemon(harnesses["codex two"])
		again.release()
		for _, session := range live {
			session.answers = append(session.answers, session.read(waits[session.name].reply()))
		}
		<-stopped
		desk.stopDaemon()
		desk.startDaemon()
		callCount += len(live)
		// every token the runner held when its hour was short is over by now, and it asked for the next one by itself
		select {
		case <-runnerLapsed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		loses(2)
		after := newUserGateBurst(t, desk, userGateNextPrompt, len(live))
		after.release()
		for _, session := range live {
			session.answers = append(session.answers, session.read(session.start(userGateNextPrompt).reply()))
		}
		callCount += len(live)
		desk.awaitProviderCalls(callCount)
		if view := desk.grant("opencode"); view.BoundTokenCount == 0 || view.LiveTokenCount != view.BoundTokenCount {
			t.Fatalf("OpenCode has %d live tokens, %d of them its runner's, after the first lapsed", view.LiveTokenCount, view.BoundTokenCount)
		}

		limited := checkUserGateLimitedUse(t, desk, harnesses, sessions, codexOrder)
		callCount += limited
		opencode.close()

		// the hour ends: a harness renews its token by its own command, the pasted one is over
		desk.tokenClock.Advance(61 * time.Minute)
		if reply := sessions[4].start("After the hour.").reply(); reply.Status != http.StatusUnauthorized {
			t.Fatalf("the pasted token outlived its hour: HTTP %d %s", reply.Status, reply.Body)
		}
		if reply := harnesses["codex two"].call(codexOrder("After the hour.")); !reply.Refreshed {
			t.Fatal("Codex's token outlived its hour")
		} else {
			// the mark is the run's, not the token's
			reply.refused(t, http.StatusForbidden, string(sidecar.InferErrorServiceModel))
		}
		fresh := newUserGateBurst(t, desk, "After the hour.", 1)
		fresh.release()
		sessions[0].answers = append(sessions[0].answers, sessions[0].read(sessions[0].start("After the hour.").reply()))
		callCount++
		desk.awaitProviderCalls(callCount)

		checkUserGateSessions(t, desk, sessions, callCount)
		for _, over := range losses {
			over()
		}
		desk.checkPrivacy(map[string]string{"a session's prompt": userGateBurstPrompt, "a session's next prompt": userGateNextPrompt, "Dana's calendar": userGateCalendarNote})
		// the calendar's words have a repo of their own
		desk.finish(closing, []string{"repo_create"}, userGateBurstPrompt, userGateNextPrompt, userGateCalendarNote)
		run.Complete()
	})
}

// Dana's Codex cannot see or call her ChatGPT plan until she turns it on for Codex on this laptop, and Claude Code and
// her phone never can. With chaos evs takes the entry of one of the plan's calls and its answer is lost.
func TestE2eUserGate4(t *testing.T) {
	run := newUserVariantRun(t, "GATE-4", "default")
	closing := newCaseClose(t, "GATE-4", nil)
	executable := buildUserGatewayUr(t)
	runUserGatePlanCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		companies := newUserReviewCompanies(t, world)
		companies.install(t, world, false)
		publishUserGateCatalog(t, ctx, world)
		desk := newUserGateDesk(t, ctx, world, executable, "dana-plan", nil)
		laptop := desk.laptop.device.Sidecar()
		// the login's file is versionless, which the laptop writes once core answered that its network takes them
		for name, device := range map[string]*sidecar.Sidecar{"the laptop": laptop, "the phone": desk.phone.device.Sidecar()} {
			awaitPassiveVaultT3(t, ctx, name+"'s format-2 admission", func(context.Context) (bool, error) {
				return device.EvsClient().Format2Admitted(), nil
			})
		}
		companies.connect(t, ctx, desk.router, laptop)

		// no install turns the plan on, though the plan stands on this device
		desk.setModels("codex", userGateLocalModel, "model")
		desk.setModels("claude", userGateLocalModel, "opus", "sonnet", "haiku")
		for _, harness := range []string{"codex", "claude"} {
			desk.cli.confirm(t, ctx, "write these changes", "install", harness)
			desk.installGateway(harness)
			if plans := desk.grant(harness).Grant.Plans; len(plans) != 0 {
				t.Fatalf("ur install %s --gateway turned on the plans %v", harness, plans)
			}
		}
		codex := startUserGateHarness(t, ctx, desk.cli, "codex", "codex", "--profile", "ur")
		claude := startUserGateHarness(t, ctx, desk.cli, "claude", "ur", "claude")
		ask := func(prompt string) *userGateHarnessOrder {
			request := &userGateResponse{model: userGatePlanModel, prompt: prompt}
			return &userGateHarnessOrder{Path: "/v1/responses", Body: request.body(t)}
		}
		closed := func(harness *userGateHarness, order *userGateHarnessOrder) {
			t.Helper()
			if models := harness.models(); slices.ContainsFunc(models, func(name string) bool { return strings.HasPrefix(name, "chatgpt-") || strings.HasPrefix(name, "grok-") }) {
				t.Fatalf("%s is offered a plan's models: %v", harness.name, models)
			}
			harness.call(order).refused(t, http.StatusForbidden, string(sidecar.InferErrorModelRefused))
		}
		claudeAsk := &userGateHarnessOrder{Path: "/v1/messages", Header: map[string]string{"Anthropic-Version": "2023-06-01"},
			Body: `{"model":"` + userGatePlanModel + `","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"Read the fixture notes."}]}`}
		sent := func(want int) {
			t.Helper()
			if got := userReviewRequests(t, companies.chat); got != want {
				t.Fatalf("OpenAI took %d of the harnesses' calls, want %d", got, want)
			}
		}
		closed(codex, ask("Before the switch."))
		closed(claude, claudeAsk)
		sent(0)

		// an agent cannot turn it on: its commands have no person's terminal and its tools name no such switch
		if code, output := codex.run(executable, "plan", "gateway", sidecar.PlanIdChatGpt, "--harness=codex", "on"); code == 0 {
			t.Fatalf("Codex's own command turned the plan on: %s", output)
		}
		server := readUserGateCodexMcp(t, desk.cli)
		tools := strings.Split(codex.mcp(server, "", "").Body, "\n")
		if len(tools) < 2 || slices.ContainsFunc(tools, func(name string) bool { return strings.Contains(name, "plan") && strings.Contains(name, "gateway") }) {
			t.Fatalf("the MCP server offers the plan's switch: %v", tools)
		}
		if err := desk.app.Plans().SetGateway(sidecar.PlanIdChatGpt, "codex", true); err == nil {
			t.Fatal("the app turned the plan on without showing its warning")
		}
		closed(codex, ask("After the refused switches."))
		sent(0)

		// Dana reads the warning and turns it on for Codex, in the app and later in her terminal
		if warning := desk.app.Plans().GatewayWarning(sidecar.PlanIdChatGpt, "codex"); warning != userGatePlanWarning {
			t.Fatalf("the app's warning reads %q", warning)
		}
		if err := desk.app.Plans().SetGateway(sidecar.PlanIdChatGpt, "codex", true); err != nil {
			t.Fatalf("turn the plan on for Codex: %v", err)
		}
		if plans := desk.grant("codex").Grant.Plans; !slices.Equal(plans, []string{sidecar.PlanIdChatGpt}) {
			t.Fatalf("Codex's grant holds the plans %v", plans)
		}
		if models := codex.models(); !slices.Contains(models, userGatePlanModel) || slices.ContainsFunc(models, func(name string) bool { return strings.HasPrefix(name, "grok-") }) {
			t.Fatalf("Codex is offered %v after its ChatGPT switch", models)
		}
		answer := func(stall *computetest.ScriptedStall) computetest.FakePlanTurn {
			return computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{userGatePlanAnswer[:12], userGatePlanAnswer[12:]}, Stall: stall,
				Usage: computetest.FakeInferenceUsage{InputTokens: 120, OutputTokens: 30}}
		}
		script := func(turns ...computetest.FakePlanTurn) {
			t.Helper()
			if err := companies.chat.Script(turns...); err != nil {
				t.Fatal(err)
			}
		}
		responses := []string{}
		answered := func(reply *userGateHarnessReply) {
			t.Helper()
			response := reply.response(t)
			if response.text != userGatePlanAnswer {
				t.Fatalf("the plan answered %q", response.text)
			}
			responses = append(responses, response.id)
		}
		losses := []func(){}
		loses := func(point uint64) {
			losses = append(losses, run.Disturb(t, world.World, point, 3, userLostPush(1, desk.laptop.vaultId)))
		}
		loses(0)
		script(answer(nil))
		answered(codex.call(ask("With the switch on.")))
		sent(1)
		closed(claude, claudeAsk)
		checkUserGatePlanPhone(t, desk)

		// at most two at once, whoever asks: a third is refused while both run, and off lets them end
		first, second := computetest.NewScriptedStall(1), computetest.NewScriptedStall(1)
		defer first.Release()
		defer second.Release()
		script(answer(first))
		one := codex.start(ask("The first long call."))
		awaitUserGateStall(t, ctx, first, one)
		script(answer(second))
		two := codex.start(ask("The second long call."))
		awaitUserGateStall(t, ctx, second, two)
		busy := codex.call(ask("A third at once.")).refusal(t)
		if !strings.Contains(busy.Message, "maximum number of plan calls") {
			t.Fatalf("a third call at once was refused as %+v", busy)
		}
		// Codex's token in another program is still Codex's: it takes no third slot
		token := codex.token()
		pasted := sendUserGatePasted(t, ctx, desk, token, ask("The pasted token at once."))
		if refusal := pasted.refusal(t); !strings.Contains(refusal.Message, "maximum number of plan calls") {
			t.Fatalf("the pasted token's third call was refused as %+v", refusal)
		}
		sent(3)
		confirmUserGatePlan(t, desk, sidecar.PlanIdChatGpt, "off", "Turn off codex access to your chatgpt plan on this device?", "")
		if !one.pending() || !two.pending() {
			t.Fatal("turning the plan off ended a call under way")
		}
		closed(codex, ask("After the switch went off."))
		loses(1)
		first.Release()
		second.Release()
		answered(one.reply())
		answered(two.reply())
		sent(3)

		// on again in the terminal, which shows the whole warning before it asks
		confirmUserGatePlan(t, desk, sidecar.PlanIdChatGpt, "on", "Turn on access on this device?", userGatePlanWarning)
		loses(2)
		script(answer(nil))
		answered(sendUserGatePasted(t, ctx, desk, token, ask("The pasted token alone.")))
		sent(4)

		// the plan's limit, which the device then keeps without asking OpenAI again
		reset := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
		script(computetest.FakePlanTurn{Model: "judge", Status: http.StatusTooManyRequests, ResetAt: reset})
		for _, prompt := range []string{"Past the plan's limit.", "Again before its reset."} {
			limit := codex.call(ask(prompt)).refusal(t)
			if limit.Status != http.StatusTooManyRequests || !strings.Contains(limit.Message, "Your chatgpt plan reached its limit. It resets at "+reset.Format(time.RFC3339)) {
				t.Fatalf("Codex was told %+v at the plan's limit", limit)
			}
		}
		sent(5)
		checkUserGatePlanLimit(t, desk, reset)

		// each answered call is one signed record entry under Codex's grant and run, and none is a charge
		runs := map[string]bool{}
		for _, id := range responses {
			call := desk.recordedCall(id)
			if call.body.GetRoute() != "plan" || call.body.GetModel() != userGatePlanModel || call.body.GetReportedMicroUsd() != 0 ||
				call.body.GetInputTokens() != 120 || call.body.GetOutputTokens() != 30 || !call.body.GetContext().GetExact() {
				t.Fatalf("the plan's call is recorded as %v", call.body)
			}
			runs[string(call.entry.Header.Header.GetRunId())] = true
		}
		for _, over := range losses {
			over()
		}
		if len(runs) != 1 || len(responses) != 4 {
			t.Fatalf("Codex's %d plan calls are recorded in %d runs", len(responses), len(runs))
		}
		if len(world.provider.Calls()) != 0 || world.authorizeCount.Load() != 0 {
			t.Fatal("a plan's call reached URnetwork's own provider or broker")
		}
		desk.checkLedger(0, 0)
		desk.checkPrivacy(map[string]string{"a plan's prompt": "With the switch on.", "a plan's answer": userGatePlanAnswer})
		// the logins of her two plans stand each in a secret repo
		desk.finish(closing, []string{"repo_create(secret)", "repo_create(secret)"}, "With the switch on.", userGatePlanAnswer)
		run.Complete()
	})
}

type userGatewayStockRun struct {
	seed      uint64
	chaos     bool
	cuts      int
	completed bool
}

func readUserGatewayStockRun(t testing.TB) *userGatewayStockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "recorded" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("GATE-1 requires the recorded stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	return &userGatewayStockRun{seed: seed, chaos: chaos == "1"}
}

func (self *userGatewayStockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if self.chaos {
		wantCuts = 1
	}
	if !self.completed || self.cuts != wantCuts {
		t.Fatalf("GATE-1 completed=%t and verified %d EVS stops, want %d", self.completed, self.cuts, wantCuts)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"GATE-1","leg":"stack","variant":"recorded","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), self.chaos, self.cuts)
}

// Reads a record the second device verified after the recorded model turn completed.
func (self *userGatewayStockRun) checkRecordedEntry(t testing.TB, ctx context.Context, world *World,
	client *sidecar.EvsClient, vaultId sidecar.Id, recorded [3]*sidecar.RecordReadEntry) {
	t.Helper()
	if client == nil {
		t.Fatal("Dana's second device has no enrolled EVS client")
	}
	index := int(self.seed % uint64(len(recorded)))
	name := [3]string{"model call", "linked input", "linked output"}[index]
	entry := recorded[index]
	if entry == nil || entry.State != sidecar.RecordEntryLive || len(entry.Copies) == 0 {
		t.Fatalf("Dana's second device has no live %s record copy", name)
	}
	entryCopy := entry.Copies[0]
	if entryCopy == nil || entryCopy.Path == "" || entryCopy.StreamSidecarId == (sidecar.Id{}) {
		t.Fatalf("Dana's second device has no stream path for the %s record", name)
	}
	repo := client.Repo(vaultId)
	args := sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(entryCopy.StreamSidecarId), Path: entryCopy.Path, Fresh: true}
	var before bytes.Buffer
	baseline, err := repo.ReadHead(ctx, &args, &before)
	if err != nil || baseline == nil {
		t.Fatalf("read the original signed EVS file for the %s record: %v", name, err)
	}
	if baseline.Path != entryCopy.Path || baseline.Version == 0 || baseline.CommitVersion != entryCopy.Version ||
		baseline.RefId == (sidecar.Id{}) || baseline.PushId == (sidecar.Id{}) || baseline.SignerSidecarId != entryCopy.StreamSidecarId {
		t.Fatalf("the signed EVS file did not match the %s record's stream copy", name)
	}
	var verified bridge.Signed
	if err := proto.Unmarshal(entry.SignedBytes, &verified); err != nil {
		t.Fatalf("decode the verified %s record header: %v", name, err)
	}
	var stored protocol.RecordEntry
	if err := proto.Unmarshal(before.Bytes(), &stored); err != nil {
		t.Fatalf("decode the EVS file for the %s record: %v", name, err)
	}
	if len(verified.GetSignature()) == 0 || !proto.Equal(stored.GetHeader(), &verified) ||
		sidecar.RecordLeafHash(stored.GetHeader().GetBody()) != entry.Leaf {
		t.Fatalf("the original EVS file did not contain the verified %s record signature and leaf", name)
	}
	t.Logf("Dana's second device verified the signed %s record at EVS file version %d in commit %d", name, baseline.Version, baseline.CommitVersion)
	if !self.chaos {
		return
	}

	args.Version = baseline.Version
	readVersion := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadVersion(window, &args, &body)
		return info, body.Bytes(), err
	}
	block := world.Block(WorldBlockEvs)
	if block == nil {
		t.Fatal("the gateway fixture has no hosted EVS block")
	}
	run := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the gateway record's EVS block: %v", err)
	}
	info, body, err := readVersion()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the fresh %s record read did not return a retryable EVS 503 with zero bytes: %v", name, err)
	}
	if _, available := block.Status(); available || block.RunCount() != run {
		t.Fatal("the gateway record's EVS block did not stay stopped through the read")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("start the gateway record's EVS block on its original stores: %v", err)
	}
	if block.RunCount() != run+1 {
		t.Fatal("the gateway record's EVS block did not start exactly once")
	}
	info, body, err = readVersion()
	if err != nil || info == nil || info.Path != baseline.Path || info.RefId != baseline.RefId ||
		info.Version != baseline.Version || info.CommitVersion != baseline.CommitVersion || info.PushId != baseline.PushId ||
		info.SignerSidecarId != baseline.SignerSidecarId || info.GitOid != baseline.GitOid || !bytes.Equal(body, before.Bytes()) {
		t.Fatalf("the fresh read after EVS restarted did not verify the original signed %s record: %v", name, err)
	}
	self.cuts++
	t.Logf("Dana's second device saw EVS 503 with zero bytes and then recovered the same signed %s record", name)
}

// Builds the real CLI with the same local workspace dependencies as the test.
func buildUserGatewayUr(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ur")
	env := append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = env
	moduleDirectory, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the paired Sidecar source: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", path, ".")
	cmd.Dir, cmd.Env = filepath.Join(strings.TrimSpace(string(moduleDirectory)), "cli"), env
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the workspace ur CLI: %v\n%s", err, data)
	}
	return path
}

// One terminal, temporary home and Unix daemon socket for the local recorded case.
type userGatewayCli struct {
	// The daemon behind the socket, for a case to register the methods its own commands call.
	daemon     *sidecar.Daemon
	executable string
	home       string
	instance   string
	env        []string
	// Hears each command planRun or planConverse ran and what it printed. Nil hears nothing.
	printed func(typed, output string)
}

// Tells printed, if there is one, what a command left on the terminal.
func (self *userGatewayCli) shows(args []string, output string) {
	if self.printed != nil {
		self.printed(strings.Join(args, " "), output)
	}
}

// Starts the real control socket, gateway and recorder on Dana's enrolled Sidecar.
// The source build has an empty local manifest, so only models.list takes its
// catalog from the scripted fixture router instead of the release manifest.
func newUserGatewayCli(t testing.TB, ctx context.Context, executable string, running *sidecar.Sidecar, router sidecar.InferRouter) *userGatewayCli {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-user-gateway-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "gateway-case"
	home := filepath.Join(directory, "home")
	stateRoot := filepath.Join(directory, "state")
	stateDirectory := filepath.Join(stateRoot, "ur", instance)
	config := filepath.Join(directory, "config")
	unitDirectory := filepath.Join(config, "systemd", "user")
	for _, path := range []string{filepath.Join(home, ".codex"), unitDirectory, stateDirectory} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("# Dana's preferences\nmodel = \"personal-fixture\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The fixture starts the daemon itself. An instance-local unit file keeps the
	// install using that daemon in the absence of a systemd user manager.
	if err := os.WriteFile(filepath.Join(unitDirectory, "ur@"+instance+".service"), []byte("# Fixture daemon runs in the test process.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := sidecar.DefaultSidecarSettings()
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: stateDirectory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: settings.LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	daemonDone := make(chan error, 1)
	go func() { daemonDone <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-daemonDone; err != nil {
			t.Errorf("close Dana's daemon: %v", err)
		}
	})
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	hosts := &gatewaySessionNetwork{Sidecar: running, router: router}
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{StateDirectory: stateDirectory})
	t.Cleanup(gateway.Close)
	gateway.SetHosts(hosts)
	mcpServer := mcp.NewMcpServer(mcp.DaemonOf(daemon), mcp.NewMcpServerSettings(settings, sidecar.Version))
	gateway.SetRunBinder(mcpServer.Binder().GatewayRunBinder())
	gateway.MountFronts(&sidecar.GatewayFrontsArgs{Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts})})
	// a device that holds router lists its models itself, against its own policy
	installed, err := running.InferRouter()
	lists := err == nil && installed == router
	for _, method := range sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}) {
		if method.Name == sidecar.DaemonMethodModelsList && !lists {
			method.Handler = func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
				var args sidecar.DaemonModelsListParams
				if err := json.Unmarshal(call.Params, &args); err != nil {
					return nil, err
				}
				// a device that runs this router itself lists it under its own policy
				if own, err := running.InferRouter(); err == nil && own == router {
					return running.InferModels(ctx, &args.InferModelsFilter, nil)
				}
				catalog, err := router.Catalog(ctx)
				if err != nil {
					return nil, err
				}
				return sidecar.InferModelsListingOf(catalog, &args.InferModelsFilter, nil, nil), nil
			}
		}
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	for _, method := range slices.Concat(gateway.DaemonMethods(), gateway.RunnerDaemonMethods(), sidecar.DaemonComputeDisclosureMethods(nil), sidecar.DaemonComputeMethods(nil)) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return &userGatewayCli{daemon: daemon, executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + config,
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}
}

// Runs one command in the isolated instance with the environment a profile child sees.
func (self *userGatewayCli) command(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, cmd.Env = self.home, self.env
	return cmd
}

// Sends Dana's response through the CLI's controlling terminal once it displays the expected prompt.
func (self *userGatewayCli) confirm(t testing.TB, ctx context.Context, prompt string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userGateCommandTimeout)
	defer cancel()
	cmd := self.command(ctx, self.executable, args...)
	terminal, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	defer terminal.Close()
	var output bytes.Buffer
	var replied bool
	buffer := make([]byte, 4096)
	for {
		n, readErr := terminal.Read(buffer)
		output.Write(buffer[:n])
		if !replied && bytes.Contains(output.Bytes(), []byte(prompt)) {
			if _, err := terminal.WriteString("y\n"); err != nil {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatalf("answer ur %v: %v", args, err)
			}
			replied = true
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatalf("read ur %v: %v", args, readErr)
			}
			break
		}
	}
	if err := cmd.Wait(); err != nil || !replied {
		t.Fatalf("ur %v did not complete its terminal confirmation: %v\n%s", args, err, output.String())
	}
}

// The listener and grant view read through the CLI's documented JSON output.
type userGatewayStatus struct {
	Listener sidecar.GatewayServerStatus `json:"listener"`
	Grants   sidecar.GatewayGrantsReply  `json:"grants"`
}

func (self *userGatewayCli) status(t testing.TB, ctx context.Context) *userGatewayStatus {
	t.Helper()
	data, err := self.command(ctx, self.executable, "gateway", "status", "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("ur gateway status: %v\n%s", err, data)
	}
	var status userGatewayStatus
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatalf("read ur gateway status: %v\n%s", err, data)
	}
	return &status
}

// The fields the recorded harness consumes from the installed Codex profile.
type userGatewayProfile struct {
	model, baseUrl, wireApi, webSearch, command string
	args                                        []string
}

// Reads the generated profile, or fails.
func readUserGatewayProfile(t testing.TB, path string) *userGatewayProfile {
	t.Helper()
	profile, err := parseUserGatewayProfile(path)
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

// Reads the recorded input and output on Dana's second device, tied to one local model_call.
func checkUserGatewayRecord(t testing.TB, ctx context.Context, vaultId sidecar.Id, writer *sidecar.SidecarRecord, reader *sidecar.RecordReader,
	runId sidecar.Id, responseId, prompt, answer string, inputTokens, outputTokens uint64) [3]*sidecar.RecordReadEntry {
	t.Helper()
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("flush Dana's gateway record: %v", err)
	}
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("sync Dana's gateway record on the second device: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
		t.Fatalf("open the recorded gateway bodies on the second device: %v", err)
	}
	entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindModelCall)
	if len(entries) != 1 {
		t.Fatalf("Dana's second device saw %d model calls, want one", len(entries))
	}
	modelEntry := entries[0]
	var modelCall protocol.ModelCallBody
	if err := proto.Unmarshal(modelEntry.Body, &modelCall); err != nil {
		t.Fatal(err)
	}
	callContext := modelCall.GetContext()
	if !bytes.Equal(modelEntry.Header.Header.GetRunId(), runId.Bytes()) || modelCall.GetRequestId() != responseId ||
		modelCall.GetModel() != computetest.ScriptedModelDefaultName || modelCall.GetRoute() != "local" || modelCall.GetReportedMicroUsd() != 0 ||
		modelCall.GetInputTokens() != inputTokens || modelCall.GetOutputTokens() != outputTokens || !callContext.GetExact() ||
		callContext.GetRenderer() != sidecar.GatewayRendererResponses || len(callContext.GetOutputNodeIds()) != 1 {
		t.Fatalf("Dana's second device received the wrong local model call: %v", &modelCall)
	}
	entries, _ = reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindSessionEntry)
	var inputEntry, outputEntry *sidecar.RecordReadEntry
	var input, output *protocol.SessionEntryBody
	for _, entry := range entries {
		body := &protocol.SessionEntryBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		switch {
		case bytes.Equal(body.GetNodeId(), callContext.GetInputNodeId()):
			inputEntry, input = entry, body
		case bytes.Equal(body.GetNodeId(), callContext.GetOutputNodeIds()[0]):
			outputEntry, output = entry, body
		}
	}
	if input == nil || output == nil || !bytes.Equal(output.GetParentNodeId(), input.GetNodeId()) {
		t.Fatal("the recorded local model call did not link the prompt to its answer")
	}
	checkGatewayHistoryMessage(t, input.GetItem(), "user", prompt)
	checkGatewayHistoryMessage(t, output.GetItem(), "assistant", answer)
	return [3]*sidecar.RecordReadEntry{modelEntry, inputEntry, outputEntry}
}
