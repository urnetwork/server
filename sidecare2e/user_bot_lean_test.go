//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A control of BOT-7: the signed workspace and taint paths alone, on the phone's
// own Harness. TestE2eUserBot7 is the journey.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The call that plans the rename.
const userBot7PlanCall = "rename-plan"

// Dana uses the real SDK and native file tools. A separate enrolled identity
// reads the signed run through EVS, including the fixture changelog's taint.
func TestE2eUserBot7HostedRecordAndTaint(t *testing.T) {
	const afterRename = "after the rename was read elsewhere"
	schedule := readUserBotSchedule(t, "BOT-7", []string{"scripted-model"}, []string{afterRename})
	t.Cleanup(func() { schedule.report(t) })
	closing := newCaseClose(t, "BOT-7", nil)
	closing.leaveOut("the case holds each request to its scripted answer, one for one, and no answer is left over", sidecartest.CaseCheckOnce)
	closing.leaveOut("a second device reads the run's signed session, call by call and result by result (checkUserBot7SignedResults)", sidecartest.CaseCheckRecord)
	withUserBot7Stack(t, closing, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
		core := stack.app.Core()
		writer := prepareUserBotFileRecord(ctx, t, core)
		reader := prepareUserBotFileRecord(ctx, t, stack.owner.Sidecar())
		writerId := core.Identity().SidecarId
		if writerId == stack.owner.Sidecar().Identity().SidecarId {
			t.Fatal("the record observer must hold a separate enrolled identity")
		}
		privacy := stack.world.T3().Net().Capture()
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, stack.world, privacy, authorization)
		promptCanary := privacy.CanaryText("BOT-7 private API rename prompt")
		pageCanary := privacy.CanaryText("BOT-7 private fixture changelog")
		authorization.Forbid("API rename prompt", []byte(promptCanary))
		authorization.Forbid("fixture changelog", []byte(pageCanary))
		prompt := "Rename the old API in Dana's fixture notes. " + promptCanary
		const answer = "I renamed the API in the fixture notes."
		const fileCount, readCount, batchSize = 400, 60, 10
		const oldApi, newApi = "ReadOrbit", "LoadOrbit"
		const editedPath = "note-001.txt"
		workspaceParent := t.TempDir()
		harnessView, err := stack.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":false}`, workspaceParent))
		if err != nil {
			t.Fatal(err)
		}
		workspaceParent = agentFoldersParent(t, stack.app.Core())
		closing.Plant(closing.currentCapture(), "a prompt", promptCanary)
		closing.Plant(closing.currentCapture(), "a page only she can open", pageCanary)
		showUserBotView(t, closing, "laptop", "the app's view of the run", harnessView, promptCanary, answer)
		modelName := computetest.ScriptedModelDefaultName
		agentId, err := harnessView.NewAgent(fmt.Sprintf(`{"name":"dana-api-notes","model":%q,"tools":["read","edit",%q]}`, modelName, sidecar.AgentToolWorkPlan))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := harnessView.Close(agentId); err != nil {
				t.Errorf("close Dana's SDK agent: %v", err)
			}
		}()
		agent := userBotFileAgent(t, core, agentId)
		workspace := checkUserBotFileWorkspace(t, workspaceParent, true)
		expected := map[string]string{}
		for index := 1; index <= fileCount; index++ {
			path := fmt.Sprintf("note-%03d.txt", index)
			text := fmt.Sprintf("API fixture note %03d calls %s.", index, oldApi)
			if err := os.WriteFile(filepath.Join(workspace, path), []byte(text+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if index <= readCount {
				expected[fmt.Sprintf("read-%03d", index)] = text
			}
		}

		// the laptop's own model is a strong one, which says what it understood before its first write. It does so at
		// once: five turns without a plan bring it a reminder. The plan names a note of each turn's reads, as three turns
		// outside a plan's files bring it another.
		plan := userBot1PlanStep(userBot7PlanCall, "Rename the old API in the notes")
		notes := []string{}
		for offset := 0; offset < readCount; offset += batchSize {
			notes = append(notes, fmt.Sprintf("note-%03d.txt", offset+1))
		}
		plan.args["steps"] = []map[string]any{{"id": "change", "title": "Rename the API in the notes", "state": "doing", "estimate": 5, "makes": notes}}
		expected[plan.id] = plan.result
		turns := []*computetest.ScriptedTurn{{Match: &computetest.ScriptedMatch{UserText: prompt},
			ToolCalls: []*computetest.ScriptedToolCall{userBot7Call(t, plan.id, plan.name, plan.args)}}}
		match := &computetest.ScriptedMatch{ToolCallId: plan.id, ToolResultText: plan.result}
		for offset := 0; offset < readCount; offset += batchSize {
			calls := []*computetest.ScriptedToolCall{}
			for index := offset + 1; index <= offset+batchSize; index++ {
				calls = append(calls, &computetest.ScriptedToolCall{
					Id: fmt.Sprintf("read-%03d", index), Name: "read",
					Arguments: fmt.Sprintf(`{"path":"note-%03d.txt"}`, index),
				})
			}
			turns = append(turns, &computetest.ScriptedTurn{Match: match, ToolCalls: calls})
			lastId := calls[len(calls)-1].Id
			match = &computetest.ScriptedMatch{ToolCallId: lastId, ToolResultText: expected[lastId]}
		}
		const editId, editResult = "rename-note", "Successfully replaced 1 block(s) in note-001.txt."
		expected[editId] = editResult
		turns = append(turns, &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{{
			Id: editId, Name: "edit", Arguments: fmt.Sprintf(`{"path":%q,"edits":[{"oldText":%q,"newText":%q}]}`, editedPath, oldApi, newApi),
		}}}, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: editId, ToolResultText: editResult}, Text: []string{answer}})
		for index, turn := range turns {
			turn.Usage = &sidecar.InferUsage{InputTokens: uint64(index + 31), OutputTokens: uint64(index + 11)}
		}
		if err := stack.model.Script(turns...); err != nil {
			t.Fatal(err)
		}
		events, closeEvents := watchUserBotFileEvents(ctx, harnessView)
		defer closeEvents()
		if err := harnessView.Prompt(agentId, prompt); err != nil {
			t.Fatal(err)
		}
		shown := checkUserBot7WorkspaceEvents(ctx, t, events, turns, expected, answer)
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		if changed, err := os.ReadFile(filepath.Join(workspace, editedPath)); err != nil || string(changed) != "API fixture note 001 calls LoadOrbit.\n" {
			t.Fatalf("the native edit did not write the exact planned bytes: %v", err)
		}
		if unchanged, err := os.ReadFile(filepath.Join(workspace, "note-400.txt")); err != nil || string(unchanged) != "API fixture note 400 calls ReadOrbit.\n" {
			t.Fatalf("the targeted edit changed an unrelated note: %v", err)
		}
		if err := writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		runId := agent.Run().Id()
		calls := stack.model.Calls()
		if len(calls) != len(turns) || stack.model.Remaining() != 0 {
			t.Fatalf("the workspace script received %d calls, want %d", len(calls), len(turns))
		}
		firstTools := []string{}
		for _, tool := range calls[0].Request.Tools {
			firstTools = append(firstTools, tool.Name)
		}
		slices.Sort(firstTools)
		if !slices.Equal(firstTools, []string{"edit", "read", sidecar.AgentToolWorkPlan}) {
			t.Fatalf("the actual first request's explicitly selected tools were %v", firstTools)
		}
		view, rebuilt := userBot4Rebuild(ctx, t, reader, stack.vaultId, runId, writerId, modelName, len(turns))
		if len(rebuilt) != len(turns) {
			t.Fatalf("the separate device verified %d signed workspace calls, want %d", len(rebuilt), len(turns))
		}
		for index, call := range calls {
			digest, err := sidecar.SessionRequestSha256Of(call.Request)
			body := view.Calls[index].Body
			if call.Err != nil || err != nil || digest != rebuilt[index].RequestSha256 ||
				body.GetInputTokens() != turns[index].Usage.InputTokens || body.GetOutputTokens() != turns[index].Usage.OutputTokens ||
				body.GetReportedMicroUsd() != 0 {
				t.Fatalf("signed workspace request %d did not match the local call and SDK usage: %v", index+1, err)
			}
		}
		checkUserBot7SignedResults(t, view, writerId, shown, answer, false)
		t.Log("the separate device verified all 60 reads, the exact native edit, model requests, and displayed local usage through the signed hosted vault")

		schedule.at(ctx, t, stack.world, afterRename, func(ctx context.Context) (string, error) {
			entries, err := readUserBot7Session(ctx, reader.SessionReader(), stack.vaultId, runId)
			if err != nil || len(entries) == 0 {
				return "", errors.Join(err, errors.New("the other device has not read the session"))
			}
			return fmt.Sprintf("%d entries to %s", len(entries), entries[len(entries)-1].entry.Id()), nil
		})

		checkUserBot7PageTaint(ctx, t, closing, stack, writer, reader, pageCanary)
		schedule.finish(t)
		stores, err := sidecart3.CaptureStores(stack.world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, capture := range []*sidecartest.PrivacyCapture{privacy, authorization} {
			for _, finding := range capture.Scan() {
				t.Errorf("private fixture text %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
		}
		objects, keys, rows := stores.Counts()
		if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 || authorization.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
			t.Fatalf("check hosted privacy captures: %d objects, %d Redis keys, %d PostgreSQL rows, errors %v", objects, keys, rows, stores.Errors())
		}
		network := stack.world.Networks()[0]
		closing.transferLedger(network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, 1)
		closing.finish(ctx, t)
	})
}

// An enrolled app plus an independent reader on the private, port-backed world.
type userBot7Stack struct {
	world   *World
	owner   *sidecart3.T3Device
	app     *sdk.Sidecar
	model   *computetest.ScriptedModel
	vaultId sidecar.Id
}

// Uses the guarded public SDK fixture and the device's real local inference router.
func withUserBot7Stack(t *testing.T, closing *caseClose, run func(testing.TB, context.Context, *userBot7Stack)) {
	t.Helper()
	withUserBotLocalModels(t, nil, run, closing.join)
}

// Keep the same enrollment and vault proof when a fixture needs several
// distinct model families in the approved local release manifest.
func withUserBotLocalModels(t *testing.T, models []*sidecar.InferManifestModel, run func(testing.TB, context.Context, *userBot7Stack), configure ...func(*WorldSettings)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, configure...)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-api-workspace", 1, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Attest.FetchBaseUrls = nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable the private hosted record vault: %v", err)
		}
		owner := network.Owner()
		app := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer app.close(t)
		userFindAdmitPhone(ctx, t, owner, app.app)
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		core := app.app.Core()
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, owner.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("follow the signed member-vault registration on the app: %v", err)
		}
		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		run(t, ctx, &userBot7Stack{world: world, owner: owner, app: app.app, model: model, vaultId: vaultId})
	})
}

// Matches app delivery by the tool call's ID, independent of read completion order.
func checkUserBot7WorkspaceEvents(ctx context.Context, t testing.TB, events <-chan string,
	turns []*computetest.ScriptedTurn, expected map[string]string, answer string) map[string]string {
	t.Helper()
	shown := map[string]string{}
	usageCount := 0
	answered := false
	for {
		select {
		case line := <-events:
			var event sidecar.HarnessEvent
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			switch event.Type {
			case sidecar.HarnessEventToolExecutionEnd:
				var id, name string
				var failed bool
				var result struct {
					Content []*sidecar.HarnessPiBlock `json:"content"`
				}
				if !event.Decode("toolCallId", &id) || !event.Decode("toolName", &name) || !event.Decode("isError", &failed) || failed ||
					!event.Decode("result", &result) || len(result.Content) != 1 || result.Content[0] == nil || result.Content[0].Type() != sidecar.HarnessPiBlockText {
					t.Fatalf("the SDK did not deliver a successful typed workspace result: %s", line)
				}
				wantName := "read"
				switch id {
				case userBot7PlanCall:
					wantName = sidecar.AgentToolWorkPlan
				case "rename-note":
					wantName = "edit"
				}
				text := result.Content[0].Text()
				if snippet, found := expected[id]; !found || shown[id] != "" || name != wantName || !strings.Contains(text, snippet) {
					t.Fatalf("unexpected or repeated workspace result %s from %s", id, name)
				}
				shown[id] = text
			case sidecar.HarnessEventUsage:
				if usageCount == len(turns) {
					t.Fatal("the SDK delivered an extra usage event")
				}
				var input, output, charge, total uint64
				want := turns[usageCount].Usage
				if !event.Decode("inputTokens", &input) || !event.Decode("outputTokens", &output) || !event.Decode("chargeNanoUsd", &charge) ||
					!event.Decode("runNanoUsd", &total) || input != want.InputTokens || output != want.OutputTokens || charge != 0 || total != 0 {
					t.Fatalf("the SDK did not receive scripted local usage for call %d", usageCount+1)
				}
				usageCount++
			case sidecar.HarnessEventAutoRetryStart, sidecar.HarnessEventUiRequest:
				t.Fatalf("the workspace run tried a call again or asked the person after %d usage events: %s", usageCount, line)
			case sidecar.HarnessEventMessageEnd:
				message := event.Message()
				answered = answered || message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() == answer
			case sidecar.HarnessEventAgentSettled:
				var reason string
				if !event.Decode("stopReason", &reason) || reason != sidecar.HarnessStopEnded ||
					!answered || len(shown) != len(expected) || usageCount != len(turns) {
					t.Fatalf("workspace run settled as %q with answer=%t, %d tools and %d usage events", reason, answered, len(shown), usageCount)
				}
				return shown
			}
		case <-ctx.Done():
			t.Fatalf("wait for Dana's SDK event stream: %v", ctx.Err())
		}
	}
}

// Verifies retained signed messages independently of the app's event stream.
func checkUserBot7SignedResults(t testing.TB, view *sidecar.SessionRunView, writerId sidecar.Id,
	shown map[string]string, answer string, untrusted bool) {
	t.Helper()
	seen := map[string]bool{}
	answered := false
	for _, node := range view.Nodes {
		if node.Body == nil || node.Body.GetType() != uint32(sidecar.SessionNodeMessage) {
			continue
		}
		message := userBotFileSignedMessage(t, node)
		switch message.Role() {
		case sidecar.HarnessPiRoleAssistant:
			if message.Text() == answer {
				answered = node.WriterSidecarId == writerId
			}
		case sidecar.HarnessPiRoleToolResult:
			id := message.ToolCallId()
			text, found := shown[id]
			if !found || seen[id] || message.IsError() || message.Text() != text || node.WriterSidecarId != writerId ||
				node.Source != sidecar.RecordSourceObserved || node.Untrusted != untrusted || untrusted && !node.Flagged {
				t.Fatalf("the signed native result %s differed from the observed tool result", id)
			}
			seen[id] = true
		}
	}
	if !answered || len(seen) != len(shown) {
		t.Fatalf("the separate device verified answer=%t and %d of %d signed tool results", answered, len(seen), len(shown))
	}
}

// A listed synthetic page goes through the existing finite HTTP fixture and
// shipped extractor, then the production Harness's write-ahead taint path.
func checkUserBot7PageTaint(ctx context.Context, t testing.TB, closing *caseClose, stack *userBot7Stack,
	writer, reader *sidecar.SidecarRecord, pageCanary string) {
	t.Helper()
	const host, path = tool2Host, "/bot-seven/api-changelog"
	const url = "https://" + host + path
	const prompt, answer = "Read the listed fixture API changelog. " + url, "The fixture changelog describes the rename."
	const fetchId = "listed-changelog"
	web, err := computetest.NewFakeWeb(nil, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer web.Close()
	html := "<!doctype html><html lang=\"en\"><head><title>Fixture API changelog</title></head><body><main><article>" +
		"<h1>Fixture API changelog</h1><p>ReadOrbit was renamed to LoadOrbit. This fixture note discusses the new name, " +
		"the client migration and where the synthetic examples are kept. The private reference is " + pageCanary + ".</p></article></main></body></html>"
	if !web.SetPage(host, path, &computetest.FakeWebPage{ContentType: "text/html; charset=utf-8", Body: []byte(html)}) {
		t.Fatal("install the listed changelog on the private fixture")
	}
	client := web.HttpClient()
	defer client.CloseIdleConnections()
	fetch := &userTool2PageTool{client: client, sizes: map[string]int{url: len(html)}}
	firstCall := len(stack.model.Calls())
	if err := stack.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt},
		ToolCalls: []*computetest.ScriptedToolCall{{Id: fetchId, Name: tool2Name, Arguments: fmt.Sprintf(`{"url":%q}`, url)}},
	}, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: fetchId, ToolResultText: pageCanary}, Text: []string{answer}}); err != nil {
		t.Fatal(err)
	}
	core := stack.app.Core()
	router, err := core.InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	journal, err := core.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Writer: writer.Writer(), Runs: runs, Version: sidecar.Version, Catalog: router.Catalog,
	})
	pageEvents := make(chan *sidecar.HarnessEvent, 2)
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: &userTool2Router{InferRouter: router, runs: runs}, Runs: runs, Journal: sources.Journal,
		Skill: computeTeeFixtureSkill{}, WorkspaceParent: t.TempDir(),
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			if event.Type == sidecar.HarnessEventToolExecutionEnd {
				select {
				case pageEvents <- event:
				default:
				}
			}
		},
		Tools: map[string]*sidecar.HarnessToolSpec{
			tool2Name: {Name: tool2Name, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal},
				New: func(*sidecar.Harness) (sidecar.HarnessTool, error) { return fetch, nil }},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()
	sources.Bind(harness)
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: "dana-fixture-changelog", Model: computetest.ScriptedModelDefaultName, Tools: []string{tool2Name},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	showUserBotAgent(t, closing, "laptop", "the view of the page's reader", agent, pageCanary, answer)
	if agent.Run().Tainted() || len(web.Requests()) != 0 {
		t.Fatal("the changelog run began with taint or network activity")
	}
	if err := agent.Prompt(ctx, prompt, nil); err != nil {
		t.Fatal(err)
	}
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pageEvents) != 1 {
		t.Fatalf("the native Harness returned %d fixture page results, want 1", len(pageEvents))
	}
	pageEvent := <-pageEvents
	var eventId, eventTool string
	var failed bool
	var shown struct {
		Content []*sidecar.HarnessPiBlock `json:"content"`
	}
	if !pageEvent.Decode("toolCallId", &eventId) || eventId != fetchId || !pageEvent.Decode("toolName", &eventTool) || eventTool != tool2Name ||
		!pageEvent.Decode("isError", &failed) || failed || !pageEvent.Decode("result", &shown) || len(shown.Content) != 1 ||
		shown.Content[0] == nil || shown.Content[0].Type() != sidecar.HarnessPiBlockText {
		t.Fatal("the native Harness did not report the successful changelog tool result")
	}
	pageText := shown.Content[0].Text()
	var page sidecar.FetchedPage
	if err := json.Unmarshal([]byte(pageText), &page); err != nil || page.FinalUrl != url || page.Render != sidecar.FetchRenderStatic ||
		!strings.Contains(page.Text, pageCanary) {
		t.Fatalf("the emitted page did not contain the exact fixture changelog: %v", err)
	}
	pageCalls := stack.model.Calls()[firstCall:]
	if len(pageCalls) != 2 || pageCalls[0].Err != nil || pageCalls[1].Err != nil || stack.model.Remaining() != 0 {
		t.Fatalf("the scripted model did not consume the untrusted page in two calls: %d calls", len(pageCalls))
	}
	messages := pageCalls[1].Request.Messages
	if len(messages) == 0 {
		t.Fatal("the scripted model's second request was empty")
	}
	result := messages[len(messages)-1]
	if result.Role != sidecar.InferRoleTool || result.ToolCallId != fetchId || len(result.Parts) != 2 ||
		result.Parts[0].Text != sidecar.HarnessUntrustedText("tool "+tool2Name, pageText) {
		t.Fatal("the model did not receive the exact fixture page inside the untrusted fence")
	}
	// the Harness's own line on the turn stands outside the fence, and nothing else does
	if meter := result.Parts[1].Text; !strings.HasPrefix(meter, "\n[sidecar] turn 1 of ") || strings.Count(meter, "\n") != 1 {
		t.Fatalf("the fenced page is followed by %q", meter)
	}
	requests := web.Requests()
	if len(requests) != 1 || requests[0].Host != host || requests[0].Path != path ||
		requests[0].Header.Get("Cookie") != "" || requests[0].Header.Get("Authorization") != "" {
		t.Fatal("the local fixture received an unexpected changelog request")
	}
	runId := agent.Run().Id()
	stored, err := runs.Get(runId)
	if err != nil || stored == nil || !stored.Tainted || !slices.Contains(stored.TaintReasons, sidecar.RunTaintUntrustedData) {
		t.Fatalf("the fixture page did not leave durable run taint: %v", err)
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	writerId := core.Identity().SidecarId
	view, rebuilt := userBot4Rebuild(ctx, t, reader, stack.vaultId, runId, writerId, computetest.ScriptedModelDefaultName, len(pageCalls))
	if len(rebuilt) != len(pageCalls) {
		t.Fatalf("the separate device opened %d signed page calls, want %d", len(rebuilt), len(pageCalls))
	}
	for index, call := range pageCalls {
		digest, err := sidecar.SessionRequestSha256Of(call.Request)
		if err != nil || digest != rebuilt[index].RequestSha256 {
			t.Fatalf("signed changelog request %d differed from what reached the model: %v", index+1, err)
		}
	}
	checkUserBot7SignedResults(t, view, writerId, map[string]string{fetchId: pageText}, answer, true)
	t.Log("the fixture changelog reached the model after durable taint and was reopened as an untrusted signed result through EVS")
}
