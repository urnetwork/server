//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-7 probes the enrolled SDK catalog and native profile for the lean route.
// Its hosted control exercises the signed workspace and taint paths available
// before the lean catalog, tools and approval journey ship.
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

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The exact designer selector requires capabilities on the real stack. The
// hosted control has its own selector and cannot qualify this journey.
func TestE2eUserBot7(t *testing.T) {
	withUserBot7Stack(t, func(t testing.TB, _ context.Context, stack *userBot7Stack) {
		catalogJson, err := stack.app.Models().Catalog()
		if err != nil {
			t.Fatalf("open Dana's enrolled SDK model catalog: %v", err)
		}
		type modelEntry struct {
			Name   string `json:"name"`
			Mode   string `json:"mode"`
			Signed bool   `json:"signed"`
			Tools  bool   `json:"tools"`
		}
		var catalog struct {
			Entries []modelEntry `json:"entries"`
		}
		if err := json.Unmarshal([]byte(catalogJson), &catalog); err != nil {
			t.Fatalf("read the model catalog's wire format: %v", err)
		}
		modelIndex := slices.IndexFunc(catalog.Entries, func(entry modelEntry) bool { return entry.Name == computetest.ScriptedModelDefaultName })
		if modelIndex < 0 || !catalog.Entries[modelIndex].Signed || !catalog.Entries[modelIndex].Tools {
			t.Fatal("the SDK did not list the fixture model with its signed-source and tool metadata")
		}
		native, err := stack.app.Core().Harness()
		if err != nil {
			t.Fatal(err)
		}
		tools := native.Tools().Names(sidecar.HarnessProfileLocal)
		if !slices.Contains(tools, "read") || !slices.Contains(tools, "edit") || slices.Contains(tools, "bash") {
			t.Fatal("the enrolled device did not expose the ordinary local file profile")
		}
		mode := catalog.Entries[modelIndex].Mode
		hasLoader := slices.Contains(tools, "tools_load")
		hasContextEditor := slices.Contains(tools, "context_edit")
		if mode == "" && !hasLoader && !hasContextEditor {
			missing := []string{"a signed lean model in the SDK catalog", "tools_load", "context_edit"}
			if !slices.Contains(tools, "web_fetch") {
				missing = append(missing, "native web_fetch and its composed-URL approval")
			}
			t.Skipf("BOT-7 private stack is missing %s", strings.Join(missing, ", "))
		}
		t.Fatalf("BOT-7 mode APIs are visible (mode=%q, tools_load=%t, context_edit=%t). Supply the signed lean test policy and run the full long-run, meter, context editing, and phone approval assertions", mode, hasLoader, hasContextEditor)
	})
}

// Dana uses the real SDK and native file tools. A separate enrolled identity
// reads the signed run through EVS, including the fixture changelog's taint.
func TestE2eUserBot7HostedRecordAndTaint(t *testing.T) {
	withUserBot7Stack(t, func(t testing.TB, ctx context.Context, stack *userBot7Stack) {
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
		modelName := computetest.ScriptedModelDefaultName
		agentId, err := harnessView.NewAgent(fmt.Sprintf(`{"name":"dana-api-notes","model":%q,"tools":["read","edit"]}`, modelName))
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

		turns := []*computetest.ScriptedTurn{}
		match := &computetest.ScriptedMatch{UserText: prompt}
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
		if !slices.Equal(firstTools, []string{"edit", "read"}) {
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

		checkUserBot7PageTaint(ctx, t, stack, writer, reader, pageCanary)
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
func withUserBot7Stack(t *testing.T, run func(testing.TB, context.Context, *userBot7Stack)) {
	t.Helper()
	withUserBotLocalModels(t, nil, run)
}

// Keep the same enrollment and vault proof when a fixture needs several
// distinct model families in the approved local release manifest.
func withUserBotLocalModels(t *testing.T, models []*sidecar.InferManifestModel, run func(testing.TB, context.Context, *userBot7Stack)) {
	t.Helper()
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: models})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t)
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
					t.Fatal("the SDK did not deliver a successful typed workspace result")
				}
				wantName := "read"
				if id == "rename-note" {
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
func checkUserBot7PageTaint(ctx context.Context, t testing.TB, stack *userBot7Stack,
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
	if result.Role != sidecar.InferRoleTool || result.ToolCallId != fetchId ||
		result.Text() != sidecar.HarnessUntrustedText("tool "+tool2Name, pageText) {
		t.Fatal("the model did not receive the exact fixture page inside the untrusted fence")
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
