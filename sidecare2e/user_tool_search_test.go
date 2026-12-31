//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-1: Dana and her agent search the web. Each query goes from her desk
// through a volunteer's exit to the gateway, each search is paid for by one
// authorization, and the network is charged once for each payment that settles.
// What pays, and what lies outside, is in user_tool_search_world_test.go.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTool1Objective = "Find when the harbor lanterns are lit."
	userTool1Query     = "harbor lantern lighting hour"
	// what only the gateway's results say
	userTool1Excerpt = "The keeper lights the harbor lanterns at a quarter past nine."
	userTool1Site    = "lanterns.example"
	userTool1Answer  = "The lanterns are lit at a quarter past nine."
	userTool1Credits = 25
	// what the desk's two agents paid for, six searches, and the harness's one
	userTool1AgentCharges = 7
)

// The results the gateway serves for one search.
func userTool1Results() *computetest.FakeParallelStep {
	return &computetest.FakeParallelStep{Results: []*computetest.FakeParallelResult{
		{Url: "https://" + userTool1Site + "/evening", Title: "Evening on the harbor", PublishDate: "2026-11-03", Excerpts: []string{userTool1Excerpt}},
		{Url: "https://" + userTool1Site + "/keeper", Title: "The lantern keeper", Excerpts: []string{"A page about the keeper."}},
	}}
}

// One search the model asks for on prompt, and what it says once the result
// holds told.
func userTool1Turns(t testing.TB, id string, prompt string, told string, answer string) []*computetest.ScriptedTurn {
	t.Helper()
	return []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{UserText: prompt}, ToolCalls: []*computetest.ScriptedToolCall{
			userToolScriptedCall(t, id, sidecar.WebSearchToolName, map[string]any{
				"objective": userTool1Objective, "queries": []string{userTool1Query, id + " lantern almanac"},
			}),
		}},
		{Match: &computetest.ScriptedMatch{ToolCallId: id, ToolResultText: told}, Text: []string{answer}},
	}
}

// One payment as the search's card names it, before it leaves.
type userTool1Payment struct {
	Kind      string `json:"kind"`
	RequestId string `json:"request_id"`
	Attempt   uint32 `json:"attempt"`
	Nonce     string `json:"nonce"`
	MinuteS   int64  `json:"minute_s"`
}

// The payments each search's card named, by call, in order.
func userTool1Payments(t testing.TB, desk *userToolDesk) map[string][]*userTool1Payment {
	t.Helper()
	payments := map[string][]*userTool1Payment{}
	for next := 0; next < desk.events.count(); {
		event := desk.events.await(t.Context(), t, "the desk's events", &next, nil)
		var id string
		var partial struct {
			Details *userTool1Payment `json:"details"`
		}
		if event.Type != sidecar.HarnessEventToolExecutionUpdate || !event.Decode("toolCallId", &id) || !event.Decode("partialResult", &partial) ||
			partial.Details == nil || partial.Details.Kind != "web_search_payment" {
			continue
		}
		payments[id] = append(payments[id], partial.Details)
	}
	return payments
}

// The network's charges as the desktop app reads them.
func userTool1Charges(t testing.TB, desk *userToolDesk) []*sidecar.ComputeChargeRow {
	t.Helper()
	rows := []*sidecar.ComputeChargeRow{}
	for cursor := ""; ; {
		request, err := json.Marshal(map[string]string{"cursor": cursor})
		if err != nil {
			t.Fatal(err)
		}
		body, err := desk.app.Compute().Charges(string(request))
		if err != nil {
			t.Fatalf("read the charges in the app: %v", err)
		}
		view := &sidecar.ComputeChargesView{}
		if err := json.Unmarshal([]byte(body), view); err != nil {
			t.Fatal(err)
		}
		for _, row := range view.Charges {
			rows = append(rows, row.Charge)
		}
		if cursor = view.NextCursor; cursor == "" {
			return rows
		}
	}
}

// Dana reads and accepts what a search asks of her in the app, where a case
// is about something else.
func (self *userToolSearch) open(ctx context.Context, world *userToolWorld) {
	t := self.t
	t.Helper()
	app := world.desk.app
	self.admit(ctx, world.network.Owner())
	self.fund(ctx, world.network.NetworkId, userTool1Credits)
	if view := safetyRouteView(t, app, userToolSearchDisclosure); view.Covered {
		t.Fatal("the disclosure was acknowledged before Dana read it")
	}
	if err := app.AckDisclosure(userToolSearchDisclosure); err != nil {
		t.Fatalf("acknowledge the search's disclosure: %v", err)
	}
	terms := &sidecar.ComputeTerms{}
	body, err := app.Compute().Terms()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), terms); err != nil || terms.WebSearchClause == nil || terms.WebSearchClause.Text != userToolSearchTerms {
		t.Fatalf("the app shows another clause: %s, %v", body, err)
	}
	if err := app.Compute().AcceptTerms(strconv.FormatInt(terms.WebSearchClause.Version, 10)); err != nil {
		t.Fatalf("accept the web search clause: %v", err)
	}
}

// Runs one terminal search that must be refused with code.
func userTool1RefusedTerminal(ctx context.Context, t testing.TB, desk *userToolDesk, code string) {
	t.Helper()
	output, err := runUserCliWithoutTty(desk.cli.command(ctx, desk.cli.executable, "web-search", userTool1Query))
	if desk.printed != nil {
		desk.printed(string(output))
	}
	if err == nil || !strings.Contains(string(output), code) {
		t.Fatalf("ur web-search should be refused with %s: %v\n%s", code, err, output)
	}
}

// Runs one terminal search that must be answered.
func userTool1Terminal(ctx context.Context, t testing.TB, desk *userToolDesk) *sidecar.WebSearchDetails {
	t.Helper()
	details := &sidecar.WebSearchDetails{}
	output := desk.mustRun(ctx, "web-search", userTool1Query, "--objective="+userTool1Objective, "--json")
	if err := json.Unmarshal([]byte(output), details); err != nil {
		t.Fatalf("ur web-search --json: %v\n%s", err, output)
	}
	return details
}

// Checks one search's card: its results, its price and its disclosure.
func checkUserTool1Card(t testing.TB, details *sidecar.WebSearchDetails) {
	t.Helper()
	if details.Kind != sidecar.WebSearchToolName || details.Keep || details.Mode != sidecar.WebSearchModeFast || details.PriceNanoUsd != userToolSearchPrice ||
		len(details.Results) != 2 || details.Results[0].Site != userTool1Site || details.Results[0].Title != "Evening on the harbor" ||
		details.Results[0].Excerpt != userTool1Excerpt || !strings.HasPrefix(details.Transaction, "0x") ||
		details.Disclosure == nil || details.Disclosure.Id != userToolSearchDisclosure || details.Disclosure.Summary == "" {
		t.Fatalf("the search's card shows something else: %+v", details)
	}
}

// What the search's card shows.
func userTool1Card(t testing.TB, call *userToolCall) *sidecar.WebSearchDetails {
	t.Helper()
	details := &sidecar.WebSearchDetails{}
	if call.failed || json.Unmarshal(call.details, details) != nil {
		t.Fatalf("the search failed: %s", call.text)
	}
	return details
}

// Dana reads the disclosure, accepts the clause, and searches in the app, in
// her terminal, in a harness and from an agent. Searches fail after paying,
// lose an answer and pay again. An agent reaches its budget, the network its
// cap, and the last payee stands on a sanctions list.
func runUserTool1(t *testing.T, qualification *userToolQualification) {
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Close = "dana-lanterns", "TOOL-1"
	disks := &userToolSearchDisks{backends: map[string]sidecar.SidecarStoreBackend{}}
	settings.ConfigureWorld = func(world *WorldSettings) {
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		world.T3.Sidecar.StoreBackendForDevice = disks.open
	}
	runUserToolSearchWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch) {
		desk, parallel := world.desk, search.parallel
		computer := world.network.Owner()
		networkId := world.network.NetworkId
		search.admit(ctx, computer)
		search.fund(ctx, networkId, userTool1Credits)
		session, runs, mcpRunId, closeMcp := userCalendarMcpSession(ctx, t, computer, true)
		defer closeMcp()
		searchMcp := func() (*mcpclient.CallToolResult, error) {
			return session.CallTool(ctx, &mcpclient.CallToolParams{Name: sidecar.WebSearchToolName, Arguments: map[string]any{
				"objective": userTool1Objective, "queries": []string{userTool1Query},
			}})
		}

		// Nobody has read the disclosure. A harness and a script are told whose
		// act is missing, and nothing leaves the desk.
		if reply, err := searchMcp(); err == nil || !strings.Contains(err.Error(), "disclosure_required") ||
			!strings.Contains(err.Error(), "ur disclosures ack "+userToolSearchDisclosure) {
			t.Fatalf("a harness should be sent to Dana for the disclosure: %+v, %v", reply, err)
		}
		userTool1RefusedTerminal(ctx, t, desk, "ur disclosures ack "+userToolSearchDisclosure)
		if len(parallel.Requests()) != 0 || len(search.wire.authorizations()) != 0 {
			t.Fatal("a search left the desk before Dana read the disclosure")
		}

		// The app's first search shows her the disclosure and waits for her. The
		// clause is still not accepted, so her search stays on the desk.
		agent := desk.newAgent(ctx, "lantern-reader", sidecar.WebSearchToolName)
		runId := agent.Run().Id()
		prompt := "When are the harbor lanterns lit?"
		desk.script(append(userTool1Turns(t, "first", prompt, "This hasn't happened yet", "I asked to search."),
			userTool3Told("first", "Search is not on for this network yet."))...)
		from := desk.send(ctx, agent, prompt)
		next := from
		asked := desk.events.await(ctx, t, "the app to show the disclosure", &next, func(event *sidecar.HarnessEvent) bool {
			return event.Type == sidecar.HarnessEventUiRequest
		}).UiRequest()
		view := safetyRouteView(t, desk.app, userToolSearchDisclosure)
		if asked == nil || asked.Method != sidecar.HarnessUiDisclosure || asked.DisclosureId != view.Id || asked.DisclosureVersion != view.Version ||
			view.Covered || !view.Asks || len(view.Exposed) == 0 || len(view.Private) == 0 {
			t.Fatalf("the app asked %+v over the disclosure %+v", asked, view)
		}
		waiting := desk.awaitTurn(ctx, agent, from)
		if len(waiting.parked) != 1 || waiting.answer != "I asked to search." {
			t.Fatalf("the first search did not wait for Dana: %d calls wait, and the agent said %q", len(waiting.parked), waiting.answer)
		}
		if len(parallel.Requests()) != 0 || len(search.wire.authorizations()) != 0 {
			t.Fatal("the query left before Dana answered")
		}
		if err := desk.app.AckDisclosure(userToolSearchDisclosure); err != nil {
			t.Fatalf("acknowledge the disclosure in the app: %v", err)
		}
		turn := desk.awaitTurn(ctx, agent, waiting.next)
		if len(turn.ended) != 1 || turn.ended[0].Id != waiting.parked[0].Id {
			t.Fatalf("the acknowledged search did not end once: %+v", turn.ended)
		}
		// the device reads the network's terms before anything else of the search (DESIGN-COMPUTE 21.5): it names the
		// clause and who accepts it where, and doesn't ask the broker
		if told := desk.lastRead(); !strings.Contains(told, sidecar.WebSearchCodeTermsRequired) || !strings.Contains(told, "ur compute terms accept") ||
			len(parallel.Settlements()) != 0 {
			t.Fatalf("a search before the clause was accepted was not told of the clause: %s", told)
		}
		if exchanges := search.wire.admissions(); len(exchanges) != 0 {
			t.Fatalf("the device asked the broker %d times before the clause was accepted", len(exchanges))
		}
		if len(parallel.Requests()) != 0 || len(search.wire.authorizations()) != 0 {
			t.Fatal("the query left before the clause was accepted")
		}

		// Dana reads the clause in her terminal and accepts it for the network.
		if output, err := answerUserCliPrompt(t, desk.cli.command(ctx, desk.cli.executable, "compute", "terms", "accept"), userToolSearchTerms,
			"Accept this clause for the network, so its searches run under it? [y/N] ", "y", nil); err != nil {
			t.Fatalf("accept the clause: %v\n%s", err, output)
		}

		// The agent, the terminal and the harness each search and read results.
		if agent.Run().Tainted() {
			t.Fatal("the agent's run was tainted before it read a result")
		}
		searchAgent := func(agent sidecar.HarnessAgent, id string, told string, steps ...*computetest.FakeParallelStep) *userToolCall {
			t.Helper()
			parallel.Script(steps...)
			prompt := "Search for the lanterns again: " + id + "."
			desk.script(userTool1Turns(t, id, prompt, told, userTool1Answer+" ("+id+")")...)
			turn := desk.prompt(ctx, agent, prompt)
			if turn.answer != userTool1Answer+" ("+id+")" {
				t.Fatalf("the agent answered %q", turn.answer)
			}
			return turn.call(t, id)
		}
		checkUserTool1Card(t, userTool1Card(t, searchAgent(agent, "agent", userTool1Excerpt, userTool1Results())))
		if !agent.Run().Tainted() {
			t.Fatal("the results left the agent's run untainted")
		}
		parallel.Script(userTool1Results())
		checkUserTool1Card(t, userTool1Terminal(ctx, t, desk))
		if runs.Tainted(mcpRunId) {
			t.Fatal("the harness's run was tainted before it read a result")
		}
		parallel.Script(userTool1Results())
		reply, err := searchMcp()
		if err != nil || reply == nil {
			t.Fatalf("search through MCP: %v", err)
		}
		var answered struct {
			Text         string `json:"text"`
			Results      int    `json:"results"`
			PriceNanoUsd int64  `json:"price_nano_usd"`
		}
		userTool1Structured(t, reply, &answered)
		if reply.IsError || answered.Results != 2 || answered.PriceNanoUsd != userToolSearchPrice || !strings.Contains(answered.Text, userTool1Excerpt) {
			t.Fatalf("the harness read another answer: %+v", answered)
		}
		if run, err := runs.Get(mcpRunId); err != nil || !runs.Tainted(mcpRunId) || !slices.Contains(run.TaintReasons, sidecar.RunTaintWebTool) {
			t.Fatalf("the results left the harness's run untainted: %+v, %v", run, err)
		}
		if settled := len(parallel.Settlements()); settled != 3 {
			t.Fatalf("three searches settled %d payments", settled)
		}

		// One fails upstream once paid. One's answer is lost. One's payee has
		// left the gateway, so it pays again. One loses the broker's answer, and
		// asks for the same authorization.
		failed := searchAgent(agent, "upstream", sidecar.WebSearchCodeProviderError, &computetest.FakeParallelStep{Outcome: computetest.FakeParallelUpstreamFailure})
		if !failed.failed || !strings.Contains(failed.text, "502 after paying") {
			t.Fatalf("the failed search says %q", failed.text)
		}
		if lost := searchAgent(agent, "lost", sidecar.WebSearchCodeProviderError, &computetest.FakeParallelStep{Outcome: computetest.FakeParallelLostAnswer}); !lost.failed ||
			!strings.Contains(lost.text, "lost after paying") {
			t.Fatalf("the lost search says %q", lost.text)
		}
		checkUserTool1Card(t, userTool1Card(t, searchAgent(agent, "retried", userTool1Excerpt,
			&computetest.FakeParallelStep{Outcome: computetest.FakeParallelPayeeAgedOut}, userTool1Results())))
		search.wire.lose(1)
		checkUserTool1Card(t, userTool1Card(t, searchAgent(agent, "reasked", userTool1Excerpt, userTool1Results())))

		// An agent with room for one search in a run pays for one.
		small := desk.startAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: "small-reader", Model: computetest.ScriptedModelDefaultName, Tools: []string{sidecar.WebSearchToolName},
			Budget: &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: uint64(userToolSearchPrice + userToolSearchPrice/2)},
		})
		checkUserTool1Card(t, userTool1Card(t, searchAgent(small, "within", userTool1Excerpt, userTool1Results())))
		reached := len(parallel.Requests())
		if past := searchAgent(small, "past", sidecar.WebSearchCodeInsufficientQuota); !past.failed || len(parallel.Requests()) != reached {
			t.Fatalf("a search past the agent's budget came to %q after %d requests", past.text, len(parallel.Requests())-reached)
		}

		// The Owner caps the network's day one search above what it made.
		counts, err := search.issued(ctx)
		if err != nil {
			t.Fatal(err)
		}
		savePolicy := func(dayMax int64) {
			t.Helper()
			if _, err := world.SaveAclPolicy(ctx, world.network, computer,
				userToolSearchCap(t, dayMax)); err != nil {
				t.Fatalf("cap the network's searches: %v", err)
			}
			search.awaitCaller(ctx, computer)
		}
		savePolicy(counts.issued + 1)
		parallel.Script(userTool1Results())
		checkUserTool1Card(t, userTool1Terminal(ctx, t, desk))
		userTool1RefusedTerminal(ctx, t, desk, sidecar.WebSearchCodeRateLimited)
		if exchanges := search.wire.authorizations(); exchanges[len(exchanges)-1].status != http.StatusTooManyRequests {
			t.Fatalf("the broker answered a search past the cap with %d", exchanges[len(exchanges)-1].status)
		}

		// The next payee stands on the published list: nothing is signed or
		// paid, and the network's search waits for a review.
		savePolicy(100)
		settledBefore := len(parallel.Settlements())
		parallel.OfferPayee(search.listed)
		if refused := searchAgent(agent, "listed", sidecar.WebSearchCodePayeeRefused); !refused.failed {
			t.Fatalf("a listed payee was paid: %s", refused.text)
		}
		flags, err := computemodel.ComputeSearchFlagsOf(world.env, ctx, networkId)
		if err != nil || len(flags) != 1 || !flags[0].Open() || flags[0].Reason != computemodel.ComputeSearchFlagReasonPayeeRefused ||
			!bytes.Equal(flags[0].Payee, search.listed[:]) || flags[0].SidecarId != computer.Sidecar().Identity().SidecarId {
			t.Fatalf("the refused payee left the records %+v, %v", flags, err)
		}
		reached = len(parallel.Requests())
		userTool1RefusedTerminal(ctx, t, desk, sidecar.WebSearchCodeSearchOff)
		if exchanges := search.wire.admissions(); !bytes.Contains(exchanges[len(exchanges)-1].answer, []byte(computeservice.ComputeSearchOffReasonReview)) {
			t.Fatal("the suspended network was not told of its review")
		}
		if len(parallel.Requests()) != reached {
			t.Fatal("a suspended network's query left the desk")
		}
		if len(parallel.Settlements()) != settledBefore {
			t.Fatal("a payment settled for a listed payee or a suspended network")
		}

		userTool1Settled(ctx, t, world, search, agent, small)

		// The session keeps a stub of each search, on Dana's phone too.
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatalf("publish the session: %v", err)
		}
		reader := world.phoneRecord.SessionReader()
		qualification.interruptRead(ctx, t, world.World, reader, world.vaultId, runId)
		checkUserTool1Session(ctx, t, desk, reader, world.vaultId, runId, []string{"agent", "retried", "reasked"})
		// Her desk finds a search in its record behind every charge. The two that
		// failed once paid kept no stub, so it can only leave those undisputed.
		if check, err := desk.core.WebSearchChargeCheck(); err != nil {
			t.Fatal(err)
		} else if result, err := check.Check(ctx); err != nil || result.ChargesRead != userTool1AgentCharges || len(result.Disputed) != 0 ||
			result.Failed != 0 || 2 < result.Unverified || result.Truncated {
			t.Errorf("the desk's own check of its charges: %+v, %v", result, err)
		}
		disks.requireNoResult(t, world, runId, userTool1Excerpt, "Evening on the harbor", userTool1Site)
		search.closes(ctx, world, map[string]string{
			"the objective": userTool1Objective, "the query": userTool1Query, "a result": userTool1Excerpt, "a result's site": userTool1Site,
			"the prompt": "Search for the lanterns again",
		})
		world.closing.registered(userToolLaptop, userToolLaptop)
		world.closing.causesAlarm(searchsigner.SearchSignerAlarmSanctionsRecord, "the last payee stands on the published list")
		// the signer and the broker each say so once
		world.closing.causes(sidecartest.CaseSurpriseError, "the last payee stands on the published list",
			`search_sanctions_record: the screen refused a payee its lists name|a web search sanctions record \(payee_refused\) was kept for review`, 2, 2)
		world.closing.terminalSays(userTool1Excerpt, sidecar.WebSearchCodeRateLimited, sidecar.WebSearchCodeSearchOff)
		qualification.hold()
	})
}

// Base settles what was paid, and the ledger, the app, the terminal and the
// broker's requests agree on it.
func userTool1Settled(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch, agents ...sidecar.HarnessAgent) {
	t.Helper()
	desk := world.desk
	// each authorization by its search and attempt, and the searches paid for
	type attempt struct {
		requestId string
		number    uint32
	}
	asked := map[attempt][][]byte{}
	paid := map[string]bool{}
	for _, exchange := range search.wire.authorizations() {
		if exchange.status != http.StatusOK {
			continue
		}
		request := exchange.authorize(t)
		key := attempt{requestId: hex.EncodeToString(request.RequestId), number: request.Attempt}
		asked[key] = append(asked[key], exchange.request)
		paid[key.requestId] = true
	}
	again := 0
	for key, requests := range asked {
		for _, request := range requests[1:] {
			again += 1
			if !bytes.Equal(request, requests[0]) {
				t.Fatalf("attempt %d of a search asked again with other bytes", key.number)
			}
		}
	}
	settled := search.settledNonces()
	if again != 1 || len(asked) != len(paid)+1 || len(settled) != len(paid) {
		t.Fatalf("%d authorizations of %d searches were asked again %d times and settled %d payments", len(asked), len(paid), again, len(settled))
	}
	for nonce, count := range settled {
		if count != 1 {
			t.Fatalf("the authorization %s settled %d times", nonce, count)
		}
	}

	// one authorization's payee had left the gateway, and it lapses unpaid
	search.finalize(ctx, 1)
	search.endWindows()
	counts := search.finalize(ctx, 0)
	if counts.issued != int64(len(asked)) || counts.settled != int64(len(settled)) || counts.lapsed != 1 || counts.outOfBand != 0 || counts.unattributed != 0 {
		t.Fatalf("the signer counts %+v for %d authorizations and %d payments", counts, len(asked), len(settled))
	}
	search.book(ctx, world.network.NetworkId, len(paid))

	rows := map[string]*sidecar.ComputeChargeRow{}
	for _, row := range userTool1Charges(t, desk) {
		id := hex.EncodeToString(row.SubjectRef[:])
		if row.Kind != sidecar.ComputeChargeKindWebSearch || row.AmountNanoUsd != userToolSearchPrice || rows[id] != nil || !paid[id] {
			t.Fatalf("the app shows a charge no single payment made: %+v", row)
		}
		rows[id] = row
	}
	if len(rows) != len(paid) {
		t.Fatalf("the app shows %d charges for %d paid searches", len(rows), len(paid))
	}
	// each card's search, a failed one's too, has its charge, which names the
	// agent as Dana's network registered it
	registered := []sidecar.Id{}
	for _, agent := range agents {
		card, err := userBotAgentsClient(t, desk.device).Card(ctx, sidecar.AgentName(agent.Name()))
		if err != nil {
			t.Fatalf("read the card of %s: %v", agent.Name(), err)
		}
		registered = append(registered, card.Card.AgentId)
	}
	charged := 0
	for id, payments := range userTool1Payments(t, desk) {
		last := payments[len(payments)-1]
		row := rows[last.RequestId]
		if row == nil || row.AgentId == nil || !slices.Contains(registered, *row.AgentId) ||
			row.StartTime.Unix() != last.MinuteS {
			t.Fatalf("the card of %s names no charge: %+v, %+v", id, last, row)
		}
		if settled[last.Nonce] != 1 || (len(payments) == 1) != (last.Attempt == 1) || (id == "retried") != (len(payments) == 2) {
			t.Fatalf("the card of %s names %d payments, and its last did not settle", id, len(payments))
		}
		charged += 1
	}
	if charged != 6 {
		t.Fatalf("%d cards named a payment, want the six searches agents paid for", charged)
	}
	total := int64(len(paid)) * userToolSearchPrice
	spend := &sidecar.ComputeSpendView{}
	if err := json.Unmarshal([]byte(desk.mustRun(ctx, "compute", "spend", "--json")), spend); err != nil || spend.AllTotal == nil ||
		spend.AllTotal.AmountNanoUsd != total || spend.AllTotal.Count != int64(len(paid)) || spend.HeldNanoUsd != 0 {
		t.Fatalf("the terminal shows another spend: %+v, %v", spend, err)
	}
	balance, err := world.client(world.network.Owner()).Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != userTool1Credits*computeLedgerCredit-total || balance.HeldNanoUsd != 0 {
		t.Fatalf("the balance after the searches: %+v, %v", balance, err)
	}
	// the gateway was sent the search and nothing of who asked
	for _, request := range search.parallel.Requests() {
		if len(request.UnknownFields) != 0 || len(request.SearchQueries) == 0 || request.Mode != sidecar.WebSearchModeFast ||
			!strings.HasPrefix(request.Header.Get("User-Agent"), "ur") || request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" {
			t.Fatalf("the gateway was sent more than the search: %+v", request)
		}
	}
}

// The session as the phone reads it: in a result's place a stub that names the
// payments its card named, and none of the results.
func checkUserTool1Session(ctx context.Context, t testing.TB, desk *userToolDesk, reader *sidecar.SessionReader, vaultId, runId sidecar.Id, callIds []string) {
	t.Helper()
	paid := userTool1Payments(t, desk)
	awaitPassiveVaultT3(t, ctx, "Dana's phone to read the signed searches", func(step context.Context) (bool, error) {
		entries, err := readUserToolSession(step, reader, vaultId, runId)
		if entries == nil {
			return false, err
		}
		stubbed := map[string]bool{}
		for _, entry := range entries {
			if !strings.Contains(entry.message.Text()+string(entry.message.Details()), userTool1Excerpt) {
				if entry.message.Role() != sidecar.HarnessPiRoleToolResult || !slices.Contains(callIds, entry.message.ToolCallId()) {
					continue
				}
				var kept struct {
					Stub struct {
						Search *sidecar.WebSearchStub `json:"search"`
					} `json:"stub"`
				}
				if err := json.Unmarshal(entry.message.Details(), &kept); err != nil || kept.Stub.Search == nil {
					return false, fmt.Errorf("the session's copy of %s holds no stub: %s, %v", entry.message.ToolCallId(), entry.message.Details(), err)
				}
				stub := kept.Stub.Search
				if !entry.node.Flagged || !entry.node.Untrusted || entry.message.Text() != "["+sidecar.WebSearchToolName+" result not kept]" ||
					stub.Call == nil || !slices.Contains(stub.Call.Queries, userTool1Query) || stub.Results != 2 ||
					!slices.EqualFunc(stub.Payments, paid[entry.message.ToolCallId()], func(kept *sidecar.WebSearchStubPayment, shown *userTool1Payment) bool {
						return kept.RequestId == shown.RequestId && kept.Attempt == shown.Attempt && kept.Nonce == shown.Nonce && kept.MinuteS == shown.MinuteS
					}) {
					return false, fmt.Errorf("the session keeps %s as %q and %s", entry.message.ToolCallId(), entry.message.Text(), entry.message.Details())
				}
				stubbed[entry.message.ToolCallId()] = true
				continue
			}
			return false, fmt.Errorf("the session kept a result of %s", entry.message.ToolCallId())
		}
		return len(stubbed) == len(callIds), nil
	})
}

// The structured part of an MCP answer.
func userTool1Structured(t testing.TB, reply *mcpclient.CallToolResult, out any) {
	t.Helper()
	encoded, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(encoded, &envelope); err != nil || json.Unmarshal(envelope.Data, out) != nil {
		t.Fatalf("the harness read no structured answer: %s", encoded)
	}
}
