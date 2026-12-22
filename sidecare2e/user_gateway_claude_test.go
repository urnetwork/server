//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// GATE-2. Dana runs Claude Code on the gateway's models through ur claude. The
// outside harness of user_gateway_harness_test.go sends Claude Code's Messages,
// runs its installed hook and its installed MCP server, and the search it makes
// there is paid by the signer of user_gateway_search_test.go.
package sidecare2e

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userGateClaudeSession   = "5d0f6a52-6a35-4a07-9a3a-2f4f0c1b7e11"
	userGateClaudePrompt    = "Compare the poster with the running order, then have it checked."
	userGateClaudeOverture  = "Check the overture's line in the running order."
	userGateClaudeQuartet   = "Check the quartet's line in the running order."
	userGateSearchObjective = "Find when string quartets play their encores."
	userGateSearchQuery     = "string quartet encore customs"
	// Silence after which the gateway tells Claude Code its stream still lives.
	userGateKeepalive = 50 * time.Millisecond
)

// The gateway's settings stand in a file of their own: Claude Code's search denied there and nowhere else, Dana's own
// files as they were.
func checkUserGateClaudeSettings(t testing.TB, desk *userGateDesk, personal map[string]string) {
	t.Helper()
	path := mcp.ClaudeGatewaySettingsPath(desk.cli.home)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var overlay struct {
		Env         map[string]string   `json:"env"`
		Permissions map[string][]string `json:"permissions"`
	}
	if err := json.Unmarshal(data, &overlay); err != nil {
		t.Fatal(err)
	}
	if want := "http://" + desk.gatewayAddress(); overlay.Env["ANTHROPIC_BASE_URL"] != want || overlay.Env["ANTHROPIC_DEFAULT_SONNET_MODEL"] != directFixtureModel ||
		overlay.Env["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != userGateLocalModel || !slices.Equal(overlay.Permissions["deny"], []string{"WebSearch"}) {
		t.Fatalf("Claude Code's gateway settings are %s, want %s", data, want)
	}
	after := readUserGateFiles(t, desk.cli.home)
	delete(after, path)
	if !maps.Equal(after, personal) {
		t.Fatalf("the gateway's install changed Dana's own files %v", slices.Sorted(maps.Keys(after)))
	}
}

// One day's Claude Code work: each answered paid call and what its record must hold.
type userGateClaudeDay struct {
	desk   *userGateDesk
	claude *userGateHarness
	search *userGateSearch

	answered []*userGateAnswered
	// Requests that listed the hosted search beside other tools.
	hostedCount int
}

// A request of the one session on the paid model.
func (self *userGateClaudeDay) message(prompt string) *userGateMessage {
	return &userGateMessage{model: directFixtureModel, prompt: prompt, session: userGateClaudeSession}
}

// Reads a paid call's answer and keeps what its record must hold.
func (self *userGateClaudeDay) answer(t testing.TB, reply *userGateHarnessReply, contains ...string) *userGateMessageAnswer {
	t.Helper()
	answer := reply.message(t)
	if answer.outputTokens != userGateTurnOutput || !strings.HasPrefix(answer.id, "msg_") {
		t.Fatalf("Claude Code read the message %+v", answer)
	}
	self.answered = append(self.answered, &userGateAnswered{id: answer.id, contains: contains})
	self.desk.awaitProviderCalls(len(self.answered))
	return answer
}

// Claude Code reports its session's start through the hook ur installed, so its run begins untainted.
func (self *userGateClaudeDay) startSession(t testing.TB) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(self.desk.cli.home, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings userRecordHarnessHookConfig
	if err := json.Unmarshal(data, &settings); err != nil || len(settings.Hooks["SessionStart"]) != 1 || len(settings.Hooks["SessionStart"][0].Hooks) != 1 {
		t.Fatalf("ur install claude wrote no session start hook: %v: %s", err, data)
	}
	event, err := json.Marshal(map[string]any{"session_id": userGateClaudeSession, "hook_event_name": "SessionStart", "source": "startup",
		"cwd": self.desk.cli.home, "transcript_path": filepath.Join(self.desk.cli.home, ".claude", "projects", "desk", userGateClaudeSession+".jsonl")})
	if err != nil {
		t.Fatal(err)
	}
	if reply := self.claude.call(&userGateHarnessOrder{Op: "run", Argv: []string{"/bin/sh", "-c", settings.Hooks["SessionStart"][0].Hooks[0].Command},
		Body: string(event)}); reply.Status != 0 {
		t.Fatalf("the session start hook ended with %d: %s", reply.Status, reply.Body)
	}
}

// Claude Code sends an image, runs a tool, then two subagents at once in the same session, one of them silent for
// several keepalives, and finishes from what they found.
func (self *userGateClaudeDay) work(ctx context.Context, t testing.TB) {
	t.Helper()
	provider := self.desk.world.provider
	first := userGateDirectTurn(userGateClaudePrompt, "I will read the file.")
	first.ToolCalls = []*computetest.ScriptedToolCall{{Id: "toolu_read_1", Name: "Bash", Arguments: `{"command":"cat running-order.txt"}`}}
	second := userGateDirectTurn(userGateToolOutput, "Two agents will check it.")
	second.ToolCalls = []*computetest.ScriptedToolCall{
		{Id: "toolu_agent_1", Name: "Agent", Arguments: `{"prompt":"` + userGateClaudeOverture + `"}`},
		{Id: "toolu_agent_2", Name: "Agent", Arguments: `{"prompt":"` + userGateClaudeQuartet + `"}`},
	}
	provider.Script(first, second)
	request := self.message(userGateClaudePrompt)
	request.image, request.tools, request.hosted = userGateImage(t), []string{"Bash", "Agent"}, true
	counting := *request
	counting.count = true
	var count struct {
		InputTokens int64 `json:"input_tokens"`
		Estimate    bool  `json:"ur_estimate"`
	}
	if reply := self.claude.call(counting.order(t)); reply.Status != http.StatusOK || json.Unmarshal([]byte(reply.Body), &count) != nil ||
		count.InputTokens <= 0 || !count.Estimate {
		t.Fatalf("Claude Code's token count: HTTP %d %s", reply.Status, reply.Body)
	}
	asked := self.answer(t, self.claude.call(request.order(t)), userGateClaudePrompt)
	if asked.stopReason != "tool_use" || len(asked.calls) != 1 || asked.calls[0].name != "Bash" || asked.calls[0].input != `{"command":"cat running-order.txt"}` {
		t.Fatalf("the model's tool call reached Claude Code as %+v", asked)
	}
	request.turns = append(request.turns, asked.turns(userGateToolOutput)...)
	spread := self.answer(t, self.claude.call(request.order(t)), userGateClaudePrompt, userGateToolOutput)
	if len(spread.calls) != 2 || spread.calls[0].name != "Agent" || spread.calls[1].name != "Agent" {
		t.Fatalf("the model's two subagents reached Claude Code as %+v", spread)
	}

	prompts := []string{userGateClaudeOverture, userGateClaudeQuartet}
	stalls, waits := []*computetest.ScriptedStall{}, []*userGateHarnessWait{}
	for _, prompt := range prompts {
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		turn := userGateDirectTurn(prompt, "It is ", "in its place.")
		turn.Stall = stall
		provider.Script(turn)
		agent := self.message(prompt)
		agent.tools = []string{"Bash"}
		stalls, waits = append(stalls, stall), append(waits, self.claude.start(agent.order(t)))
	}
	for index, stall := range stalls {
		awaitUserGateStall(t, ctx, stall, waits[index])
	}
	waits[0].awaitPings(3)
	results := []string{}
	for index, prompt := range prompts {
		stalls[index].Release()
		found := waits[index].reply().message(t)
		if found.text != "It is in its place." || found.stopReason != "end_turn" || index == 0 && found.pingCount < 3 {
			t.Fatalf("subagent %d answered %+v", index+1, found)
		}
		self.answered = append(self.answered, &userGateAnswered{id: found.id, contains: []string{prompt}})
		results = append(results, found.text+" Agent "+found.id)
	}
	provider.Script(userGateDirectTurn(results[1], "The order stands."))
	request.turns = append(request.turns, spread.turns(results...)...)
	if done := self.answer(t, self.claude.call(request.order(t)), userGateClaudePrompt, results[0], results[1]); done.text != "The order stands." || done.stopReason != "end_turn" {
		t.Fatalf("Claude Code finished with %+v", done)
	}
	self.hostedCount += 3

	calls := self.desk.awaitProviderCalls(len(self.answered))
	if body := string(calls[1].Body); !strings.Contains(body, "data:image/png;base64,") {
		t.Fatal("the image did not reach the provider")
	}
}

// Claude Code's own name for a model the gateway lacks is refused in words it reads, and reaches no one.
func (self *userGateClaudeDay) unknownNames(t testing.TB) {
	t.Helper()
	request := self.message("On your own model, please.")
	request.model = "claude-opus-5-5"
	self.claude.call(request.order(t)).refused(t, http.StatusForbidden, "permission_error")
	self.desk.awaitProviderCalls(len(self.answered))
}

// Claude Code's own search is answered as unavailable without a call. Its MCP server searches once Dana accepted the
// clause, the results taint the run, and the model reads them.
func (self *userGateClaudeDay) searchWeb(ctx context.Context, t testing.TB) {
	t.Helper()
	side := self.message(userGateSearchObjective)
	side.hosted = true
	reply := self.claude.call(side.order(t))
	reply.message(t)
	for _, want := range []string{`"web_search_tool_result"`, `"web_search_tool_result_error"`, `"unavailable"`} {
		if !strings.Contains(reply.Body, want) {
			t.Fatalf("Claude Code's own search was answered without %s: %s", want, reply.Body)
		}
	}
	self.desk.awaitProviderCalls(len(self.answered))

	server := readUserGateClaudeMcp(t, self.desk.cli)
	if tools := strings.Split(self.claude.mcp(server, "", "").Body, "\n"); !slices.Contains(tools, "web_search") {
		t.Fatalf("Claude Code's MCP server offers %v", tools)
	}
	arguments, err := json.Marshal(map[string]any{"objective": userGateSearchObjective, "queries": []string{userGateSearchQuery}})
	if err != nil {
		t.Fatal(err)
	}
	// the unpaid question for the search's price goes before its admission (DESIGN-COMPUTE 21.3), so the refusal must not
	// say that nothing was sent
	refused := self.claude.mcp(server, "web_search", string(arguments))
	if refused.Status == http.StatusOK || !strings.Contains(refused.Body, "search_off") || !strings.Contains(refused.Body, "ur compute terms accept") ||
		!strings.Contains(refused.Body, "Nothing was paid") || strings.Contains(refused.Body, "Nothing was sent") {
		t.Fatalf("a search before Dana accepted its clause was answered HTTP %d: %s", refused.Status, refused.Body)
	}
	for _, request := range self.search.parallel.Requests() {
		if request.Payment != nil || request.Status != http.StatusPaymentRequired {
			t.Fatalf("a search before Dana accepted its clause was paid or answered: %+v", request)
		}
	}
	if shown := self.desk.converse([]userGateAnswer{{prompt: "[y/N]", answer: "y"}}, "compute", "terms", "accept"); !strings.Contains(shown, strings.Split(userGateSearchTerms, "\n")[0]) {
		t.Fatalf("Dana accepted a clause she was not shown: %s", shown)
	}
	runs, err := self.desk.laptop.device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := self.desk.recordedRun(self.answered[0].id)
	if run, err := runs.Get(runId); err != nil || run.Tainted {
		t.Fatalf("the session's run before its search is %+v: %v", run, err)
	}
	found := self.claude.mcp(server, "web_search", string(arguments))
	var envelope struct {
		Trust mcp.McpTrust `json:"trust"`
		Data  struct {
			Text         string `json:"text"`
			Results      int    `json:"results"`
			PriceNanoUsd int64  `json:"price_nano_usd"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(found.Body), &envelope); err != nil || found.Status != http.StatusOK || envelope.Trust != mcp.McpTrustUntrusted ||
		!strings.HasPrefix(envelope.Data.Text, mcp.McpUntrustedBegin) || envelope.Data.Results == 0 || envelope.Data.PriceNanoUsd != userGateSearchPrice {
		t.Fatalf("the MCP search answered %s: %v", found.Body, err)
	}
	if run, err := runs.Get(runId); err != nil || !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintWebTool) {
		t.Fatalf("the session's run after its search is %+v: %v", run, err)
	}
	for _, request := range self.search.parallel.Requests() {
		if request.Objective != userGateSearchObjective || !slices.Equal(request.SearchQueries, []string{userGateSearchQuery}) || len(request.UnknownFields) != 0 {
			t.Fatalf("Parallel was asked %+v", request)
		}
	}
	self.desk.world.provider.Script(userGateDirectTurn(mcp.McpUntrustedBegin, "They play them last."))
	request := self.message("Use what you found.")
	request.tools = []string{"mcp__ur__web_search"}
	request.turns = (&userGateMessageAnswer{calls: []*userGateMessageCall{{id: "toolu_search_1", name: "mcp__ur__web_search", input: string(arguments)}}}).turns(found.Body)
	self.answer(t, self.claude.call(request.order(t)), "Use what you found.")
	const excerpt = "Synthetic excerpt"
	if !strings.Contains(envelope.Data.Text, excerpt) {
		t.Fatalf("the search found no page's excerpt: %s", envelope.Data.Text)
	}
	self.answered[len(self.answered)-1].searched = excerpt
}

// The MCP server ur put into Claude Code's own settings.
func readUserGateClaudeMcp(t testing.TB, cli *userGatewayCli) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cli.home, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		McpServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &settings); err != nil || settings.McpServers["ur"].Command == "" {
		t.Fatalf("ur install claude wrote no MCP server: %v: %s", err, data)
	}
	return append([]string{settings.McpServers["ur"].Command}, settings.McpServers["ur"].Args...)
}

// The haiku tier's local model refuses a request for a tool it does not take. Claude Code reads why, asks again
// without it and is answered.
func (self *userGateClaudeDay) refuseTool(t testing.TB) {
	t.Helper()
	const prompt, reason = "Tidy the notebook.", "the model takes no tool named NotebookEdit"
	if err := self.desk.local.Script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt}, Fail: &sidecar.InferError{Code: sidecar.InferErrorModelRefused, Message: reason}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt}, Text: []string{"Here is the text to paste."}, Usage: &sidecar.InferUsage{InputTokens: 9, OutputTokens: 6}},
	); err != nil {
		t.Fatal(err)
	}
	request := self.message(prompt)
	request.model, request.tools = userGateLocalModel, []string{"NotebookEdit"}
	if refusal := self.claude.call(request.order(t)).refused(t, 0, "permission_error"); !strings.Contains(refusal.Message, reason) {
		t.Fatalf("Claude Code was told %+v", refusal)
	}
	request.tools = nil
	if answer := self.claude.call(request.order(t)).message(t); answer.text != "Here is the text to paste." {
		t.Fatalf("the model answered %+v without the tool", answer)
	}
	for _, call := range self.desk.local.Calls() {
		data, err := json.Marshal(call.Request)
		if err != nil || strings.Contains(string(data), "cc_version") {
			t.Fatalf("Claude Code's attribution block reached the local model: %v", err)
		}
	}
}

// A session past the model's window is refused in the words Claude Code compacts on, and its compacted form answered.
func (self *userGateClaudeDay) overflow(t testing.TB) {
	t.Helper()
	const prompt = "Compacted: the season's notes name nine encores."
	long := self.message(strings.Repeat("Season note: the quartet played an encore. ", 18_000))
	refusal := self.claude.call(long.order(t)).refused(t, http.StatusBadRequest, "invalid_request_error")
	if !regexp.MustCompile(`^prompt is too long: \d+ tokens > 200000 maximum$`).MatchString(refusal.Message) {
		t.Fatalf("Claude Code was told %q", refusal.Message)
	}
	self.desk.world.provider.Script(userGateDirectTurn(prompt, "Nine, then."))
	self.answer(t, self.claude.call(self.message(prompt).order(t)), prompt)
}

// ur gateway status names the harness that still sent its hosted search, and how often.
func (self *userGateClaudeDay) checkStatus(t testing.TB) {
	t.Helper()
	status, err := self.desk.ur("gateway", "status")
	if err != nil || !strings.Contains(status, "claude sent hosted web search") ||
		!strings.Contains(status, "3 requests had it dropped and 1 were answered unavailable") || self.hostedCount != 3 {
		t.Fatalf("ur gateway status: %v: %s", err, status)
	}
}

// Every paid answer is one charge and one record entry in the session's one run, the search one more charge of the same
// agent, and nothing of Claude Code's own identity reached the provider or the record.
func (self *userGateClaudeDay) checkRecord(ctx context.Context, t testing.TB) {
	t.Helper()
	self.search.settle(ctx, 1)
	count := len(self.answered)
	spent := int64(count)*userGateTurnCharge + userGateSearchPrice
	agentId := self.desk.grant("claude").Grant.AgentId
	searches := 0
	for _, charge := range self.desk.checkLedger(count+1, spent) {
		want := int64(userGateTurnCharge)
		if charge.Kind == sidecar.ComputeChargeKindWebSearch {
			searches++
			want = userGateSearchPrice
		}
		if charge.AgentId == nil || *charge.AgentId != agentId || charge.AmountNanoUsd != want {
			t.Fatalf("a charge is not the session's agent's own: %+v", charge)
		}
	}
	if spend := self.desk.spendByAgent(); searches != 1 || len(spend) != 1 || spend[agentId] == nil || spend[agentId].AmountNanoUsd != spent || spend[agentId].Count != int64(count+1) {
		t.Fatalf("the spend screen shows %+v by agent, with %d searches", spend, searches)
	}
	private := []string{"cc_version", "web_search_2025", "fixture-user"}
	for index, call := range self.desk.awaitProviderCalls(count) {
		for _, text := range private {
			if strings.Contains(string(call.Body), text) {
				t.Fatalf("the provider's request %d holds %q", index+1, text)
			}
		}
	}
	paid := 0
	for _, call := range self.desk.recordedCalls() {
		if call.body.GetRoute() == "direct" {
			paid++
		}
	}
	runId := self.desk.recordedRun(self.answered[0].id)
	for _, answer := range self.answered {
		call := self.desk.recordedCall(answer.id)
		if call.body.GetRoute() != "direct" || call.body.GetModel() != directFixtureModel || int64(call.body.GetReportedMicroUsd())*1000 != userGateTurnCharge ||
			call.body.GetContext().GetExact() != (answer.searched == "") || self.desk.recordedRun(answer.id) != runId {
			t.Errorf("Claude Code's call for %q is recorded as %v", answer.contains[0], call.body)
		}
		text := self.desk.recordedContext(call)
		// a search's results are never kept (DESIGN-COMPUTE 21.7, 24.9): a stub stands where Claude Code quoted them
		if stubbed := strings.Contains(text, strings.TrimSuffix(sidecar.SessionSearchStubText(nil), "]")); stubbed != (answer.searched != "") {
			t.Errorf("the recorded context of %q holds a search's stub: %t", answer.contains[0], stubbed)
		}
		if answer.searched != "" && strings.Contains(text, answer.searched) {
			t.Errorf("the recorded context of %q holds the search's results", answer.contains[0])
		}
		if strings.Contains(text, "cc_version") {
			t.Errorf("the recorded context of %q holds Claude Code's attribution block", answer.contains[0])
		}
		for _, part := range answer.contains {
			if !strings.Contains(text, part) {
				t.Errorf("the recorded context of %q lacks %q", answer.contains[0], part)
			}
		}
	}
	if paid != count {
		t.Fatalf("the phone reads %d paid calls, want %d", paid, count)
	}
}
