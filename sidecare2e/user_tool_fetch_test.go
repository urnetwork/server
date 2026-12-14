//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-2's ordinary-page slice uses the production static extractor and the
// native Harness trust path. A fixture bridges the missing HTTP fetch tool.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tool2Name           = "web_fetch"
	tool2Host           = "site.example"
	tool2Origin         = "https://" + tool2Host
	tool2Guide          = "/tool-two/guide"
	tool2Hours          = "/tool-two/hours"
	tool2Calendar       = "/tool-two/calendar"
	tool2CalendarScript = "/tool-two/calendar-main.js"
	tool2Media          = "/tool-two/images/dome.jpg"
	tool2GuideTitle     = "Visiting the observatory"
	tool2HoursTitle     = "Opening hours"
	tool2CalendarTitle  = "Open day calendar"
	tool2Description    = "A visitor guide for the observatory."
	tool2Start          = "Read Dana's observatory visitor guide and follow its listed hours and calendar."
	tool2Answer         = "The observatory opens at noon, and its calendar needs a search preview."
)

// Dana's local agent reads a named article, follows two visible links, and
// records the extracted cards and trust state in its own signed session.
func TestE2eUserTool2(t *testing.T) {
	requireUserSdkFixture(t)
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		t.Skip("requires the matching stock ur binary in UR_START3_CLI")
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("UR_START3_CLI must be an absolute path")
	}
	const guide = `<!doctype html>
<html lang="en"><head>
<title>Visiting the observatory</title>
<meta name="description" content="A visitor guide for the observatory.">
<link rel="canonical" href="/tool-two/guide">
<script type="application/ld+json">{"@type":"Article","headline":"Visiting the observatory"}</script>
</head><body><main><article>
<h1>Visitor information</h1>
<p>The observatory welcomes visitors during the public open day. The entrance
is next to the information desk and the guided walk begins beside the dome.
Visitors can read the notices before joining the walk and ask the volunteer
at the information desk about the telescope demonstration.</p>
<h2>Planning a visit</h2>
<p><a href="hours">Read the opening hours</a> to plan when to arrive.</p>
<table><caption>Visitor facilities</caption><thead><tr><th>Place</th><th>Activity</th></tr></thead>
<tbody><tr><td>Dome</td><td>Guided walk</td></tr></tbody></table>
<img src="images/dome.jpg" alt="Observatory dome">
</article></main></body></html>`
	const hours = `<!doctype html>
<html lang="en"><head><title>Opening hours</title></head>
<body><main><h1>Opening hours</h1>
<p>The observatory opens at noon. The information desk can list the times of
the public telescope demonstrations and the start of each guided walk.</p>
<p><a href="calendar">Read the open day calendar</a>.</p></main></body></html>`
	const calendar = `<!doctype html>
<html lang="en"><head><title>Open day calendar</title></head><body>
<main><h1>Calendar preview</h1></main>
<script src="calendar-main.js"></script><script src="calendar-view.js"></script>
<script src="calendar-dates.js"></script></body></html>`
	e2eTestEnv().Run(t, func(t testing.TB) {
		const credit = 1_000_000
		startingPrompt := tool2Start + " " + tool2Origin + tool2Guide
		fetchTurn := func(match *computetest.ScriptedMatch, id, pagePath string) *computetest.ScriptedTurn {
			t.Helper()
			args, err := json.Marshal(map[string]string{"url": tool2Origin + pagePath})
			if err != nil {
				t.Fatal(err)
			}
			return &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{
				{Id: id, Name: tool2Name, Arguments: string(args)},
			}}
		}
		engine, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{
			fetchTurn(&computetest.ScriptedMatch{UserText: startingPrompt}, "guide", tool2Guide),
			fetchTurn(&computetest.ScriptedMatch{ToolCallId: "guide", ToolResultText: tool2Origin + tool2Hours}, "hours", tool2Hours),
			fetchTurn(&computetest.ScriptedMatch{ToolCallId: "hours", ToolResultText: tool2Origin + tool2Calendar}, "calendar", tool2Calendar),
			{Match: &computetest.ScriptedMatch{ToolCallId: "calendar", ToolResultText: "Try web_search"}, Text: []string{tool2Answer}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, engine.Manifest())
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network := world.addNetwork(ctx, "dana-observatory", 2, func(name string, settings *sidecar.SidecarSettings) {
			world.configureDevice(name, settings)
			settings.Attest.FetchBaseUrls = nil
		})
		owner, readerDevice := network.Owner(), network.Clients[1]
		core, other := owner.Sidecar(), readerDevice.Sidecar()
		if core.Identity().SidecarId == other.Identity().SidecarId || owner.MemberId != readerDevice.MemberId {
			t.Fatal("the reader must be a separately enrolled device of Dana")
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable Dana's hosted storage: %v", err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatalf("create Dana's record vault: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, network, vaultId)
		writer, err := core.Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.BindMemberReplica(owner.Follower().Client(), core.EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatalf("prepare Dana's signed session writer: %v", err)
		}
		reader, err := other.Record()
		if err != nil {
			t.Fatal(err)
		}
		readerEvs, err := readerDevice.EvsClient()
		if err != nil {
			t.Fatalf("open Dana's second device EVS client: %v", err)
		}
		if err := reader.BindMemberReplica(readerDevice.Follower().Client(), readerEvs); err != nil {
			t.Fatalf("bind Dana's second device record reader: %v", err)
		}
		if err := core.SetInferLocalEngine(engine); err != nil {
			t.Fatalf("install the scripted model behind the real local inference router: %v", err)
		}
		router, err := core.InferRouter()
		if err != nil {
			t.Fatal(err)
		}
		native, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(native.Tools().Names(sidecar.HarnessProfileLocal), "read") {
			t.Fatal("the stock native tool listing did not show its ordinary read tool")
		}

		account := world.client(owner)
		world.paidLot(ctx, network.NetworkId, credit)
		before, err := account.Balance(ctx)
		if err != nil || before == nil || before.BalanceNanoUsd < credit || before.HeldNanoUsd != 0 {
			t.Fatalf("open the seeded private compute balance: %v", err)
		}
		cli := newUserPay2Cli(t, ctx, executable, core)

		web, err := computetest.NewFakeWeb(nil, t.Name())
		if err != nil {
			t.Fatal(err)
		}
		defer web.Close()
		pageBodies := map[string]string{tool2Guide: guide, tool2Hours: hours, tool2Calendar: calendar}
		for path, body := range pageBodies {
			if !web.SetPage(tool2Host, path, &computetest.FakeWebPage{ContentType: "text/html; charset=utf-8", Body: []byte(body)}) {
				t.Fatalf("install the ordinary local page %s", path)
			}
		}
		client := web.HttpClient()
		defer client.CloseIdleConnections()
		fetch := &userTool2PageTool{client: client, sizes: map[string]int{}}
		for path, body := range pageBodies {
			fetch.sizes[tool2Origin+path] = len(body)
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
		toolEvents := make(chan *sidecar.HarnessEvent, 16)
		settledEvents := make(chan *sidecar.HarnessEvent, 1)
		harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
			Router: &userTool2Router{InferRouter: router, runs: runs}, Runs: runs, Journal: sources.Journal,
			Skill: computeTeeFixtureSkill{}, WorkspaceParent: t.TempDir(),
			Tools: map[string]*sidecar.HarnessToolSpec{
				tool2Name: {
					Name: tool2Name, Profiles: []sidecar.HarnessProfile{sidecar.HarnessProfileLocal},
					New: func(*sidecar.Harness) (sidecar.HarnessTool, error) { return fetch, nil },
				},
			},
			Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
				sources.Observer(agentId, event)
				switch event.Type {
				case sidecar.HarnessEventToolExecutionEnd:
					select {
					case toolEvents <- event:
					default:
					}
				case sidecar.HarnessEventAgentSettled:
					select {
					case settledEvents <- event:
					default:
					}
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer harness.Close()
		sources.Bind(harness)
		if !slices.Equal(harness.Tools().Names(sidecar.HarnessProfileLocal), []string{tool2Name}) {
			t.Fatal("the Harness did not list just the fixture read tool")
		}
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
			Name: "observatory-reader", Model: computetest.ScriptedModelDefaultName, Tools: []string{tool2Name},
		})
		if err != nil {
			t.Fatal(err)
		}
		if agent.Run().Tainted() || len(web.Requests()) != 0 {
			t.Fatal("the fresh run should have neither taint nor page requests")
		}
		runId := agent.Run().Id()
		if err := agent.Prompt(ctx, startingPrompt, nil); err != nil {
			t.Fatal(err)
		}
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatalf("wait for the local agent to finish: %v", err)
		}
		select {
		case settled := <-settledEvents:
			var reason, detail string
			if !settled.Decode("stopReason", &reason) || reason != sidecar.HarnessStopEnded {
				settled.Decode("errorMessage", &detail)
				t.Fatalf("the ordinary local run ended with %q (%s)", reason, detail)
			}
		default:
			t.Fatal("the local agent did not emit a settled event")
		}

		callIds := []string{"guide", "hours", "calendar"}
		paths := []string{tool2Guide, tool2Hours, tool2Calendar}
		calls := engine.Calls()
		if engine.Remaining() != 0 || len(calls) != len(callIds)+1 || len(toolEvents) != len(callIds) {
			t.Fatalf("the link-following run took %d model calls and returned %d cards, with %d remaining scripted turns",
				len(calls), len(toolEvents), engine.Remaining())
		}
		if tools := calls[0].Request.Tools; len(tools) != 1 || tools[0].Name != tool2Name {
			t.Fatal("the model's actual tool list did not contain the fixture fetch")
		}
		cards := map[string][]byte{}
		for index, id := range callIds {
			event := <-toolEvents
			var actualId, actualTool string
			var failed bool
			var result struct {
				Details json.RawMessage `json:"details"`
			}
			if !event.Decode("toolCallId", &actualId) || actualId != id || !event.Decode("toolName", &actualTool) || actualTool != tool2Name ||
				!event.Decode("isError", &failed) || failed || !event.Decode("result", &result) {
				t.Fatalf("the Harness delivered no structured card for %s", id)
			}
			checkUserTool2Card(t, paths[index], result.Details)
			cards[id] = result.Details
			messages := calls[index+1].Request.Messages
			if len(messages) == 0 {
				t.Fatalf("the local model received an empty transcript for %s", id)
			}
			last := messages[len(messages)-1]
			if last.Role != sidecar.InferRoleTool || last.ToolCallId != id ||
				!strings.HasPrefix(last.Text(), sidecar.HarnessUntrustedBegin+" (from tool "+tool2Name+")\n") ||
				!strings.HasSuffix(last.Text(), "\n"+sidecar.HarnessUntrustedEnd) {
				t.Fatalf("the local model did not receive the untrusted page result for %s", id)
			}
		}

		requests := web.Requests()
		if len(requests) != len(paths) {
			t.Fatalf("the private outside origin received %d requests, want the three page reads", len(requests))
		}
		for index, path := range paths {
			request := requests[index]
			if request.Host != tool2Host || request.Path != path || request.Header.Get("Cookie") != "" || request.Header.Get("Authorization") != "" {
				t.Fatalf("the fixture origin saw an unexpected request in place of %s", path)
			}
		}
		stored, err := runs.Get(runId)
		if err != nil || stored == nil || !stored.Tainted || !slices.Contains(stored.TaintReasons, sidecar.RunTaintUntrustedData) {
			t.Fatalf("the page result did not leave the agent's durable taint: %v", err)
		}
		if err := writer.Flush(ctx); err != nil {
			t.Fatalf("publish the signed session after the page reads: %v", err)
		}
		sess := reader.SessionReader()
		writerId := core.Identity().SidecarId
		awaitPassiveVaultT3(t, ctx, "Dana's independent device to read the signed page results", func(step context.Context) (bool, error) {
			view, err := sess.Open(step, vaultId, runId)
			if err != nil {
				if errors.Is(err, sidecar.ErrSessionRunUnknown) || errors.Is(err, sidecar.ErrGkmKeyMissing) || churnLoadTransient(err) != "" {
					return false, nil
				}
				return false, err
			}
			observed := map[string]bool{}
			finished := false
			for _, node := range view.Nodes {
				if node.Body == nil {
					continue
				}
				if node.Invalid != nil {
					return false, node.Invalid
				}
				if len(node.Body.GetSameAs()) != 0 {
					continue
				}
				item, err := sidecar.SessionItemRestore(node.Body.GetItem(), node.Body.GetParts(), node.PartBytes)
				if err != nil {
					return false, err
				}
				var entry sidecar.HarnessPiEntry
				if err := json.Unmarshal(item, &entry); err != nil {
					return false, err
				}
				message := entry.Message()
				if message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && message.Text() == tool2Answer {
					if node.WriterSidecarId != writerId || node.State != sidecar.RecordEntryLive || !node.Flagged || !node.Untrusted {
						return false, errors.New("the answer did not retain the signed run's trust state")
					}
					finished = true
				}
				if message == nil || message.Role() != sidecar.HarnessPiRoleToolResult {
					continue
				}
				id := message.ToolCallId()
				details, exists := cards[id]
				if !exists || observed[id] || node.WriterSidecarId != writerId || node.State != sidecar.RecordEntryLive ||
					node.Source != sidecar.RecordSourceObserved || !node.Flagged || !node.Untrusted ||
					message.IsError() || message.ToolName() != tool2Name {
					return false, errors.New("the signed session did not identify the observed untrusted page result")
				}
				var shown, saved sidecar.FetchedPage
				if err := json.Unmarshal(details, &shown); err != nil {
					return false, err
				}
				if err := json.Unmarshal(message.Details(), &saved); err != nil {
					return false, err
				}
				shownBytes, shownErr := json.Marshal(shown)
				savedBytes, savedErr := json.Marshal(saved)
				if shownErr != nil || savedErr != nil || !bytes.Equal(shownBytes, savedBytes) {
					return false, errors.New("the signed page card disagreed with the live Harness output")
				}
				observed[id] = true
			}
			return finished && len(observed) == len(cards), nil
		})

		after, err := account.Balance(ctx)
		if err != nil || after == nil || after.BalanceNanoUsd != before.BalanceNanoUsd || after.HeldNanoUsd != before.HeldNanoUsd {
			t.Fatalf("read the unchanged private compute balance: %v", err)
		}
		output, err := cli.command(ctx, cli.executable, "compute", "spend", "--json").Output()
		var spend sidecar.ComputeSpendView
		if err != nil || json.Unmarshal(output, &spend) != nil || !slices.Contains(spend.WithoutCharge, tool2Name) ||
			spend.AllTotal == nil || spend.AllTotal.AmountNanoUsd != 0 || spend.AllTotal.Count != 0 || spend.HeldNanoUsd != 0 {
			t.Fatalf("read the stock terminal's no-charge web-fetch classification and empty spend: %v", err)
		}
	})
}

// Reads only the three fixture pages Dana's prompt and their visible links
// name. The product extractor owns every field of the resulting card.
type userTool2PageTool struct {
	client *http.Client
	sizes  map[string]int
}

// The fixture uses the name planned for the native tool.
func (self *userTool2PageTool) Name() string { return tool2Name }

// Describes the ordinary page read offered to the local scripted model.
func (self *userTool2PageTool) Description() string { return "Read a listed observatory page." }

// A single listed URL names the read.
func (self *userTool2PageTool) Schema() []byte {
	return []byte(`{"type":"object","required":["url"],"additionalProperties":false,"properties":{"url":{"type":"string"}}}`)
}

// Each tool round follows the previous page result.
func (self *userTool2PageTool) Mode() string { return sidecar.HarnessToolSequential }

// The fixture only reads its three already authorized pages.
func (self *userTool2PageTool) Tier() string { return sidecar.HarnessToolTierRead }

// Carries the finite local response into the shipped static extractor.
func (self *userTool2PageTool) Execute(ctx context.Context, _ string, args []byte, _ func(*sidecar.HarnessToolUpdate)) (*sidecar.HarnessToolResult, error) {
	var input struct {
		Url string `json:"url"`
	}
	if err := json.Unmarshal(args, &input); err != nil {
		return nil, err
	}
	size, listed := self.sizes[input.Url]
	if !listed {
		return nil, errors.New("the fixture URL must be one of Dana's listed pages")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, input.Url, nil)
	if err != nil {
		return nil, err
	}
	response, err := self.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Request == nil || response.Request.Method != http.MethodGet || response.Request.URL.String() != input.Url {
		return nil, fmt.Errorf("unexpected HTTP response for the listed fixture page: %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(size)+1))
	if err != nil || len(body) != size {
		return nil, fmt.Errorf("the listed fixture page did not return its advertised body: %v", err)
	}
	page, err := sidecar.FetchExtract(body, response.Header.Get("Content-Type"), response.Request.URL.String(), nil)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	return &sidecar.HarnessToolResult{Text: string(encoded), Details: encoded, Trust: sidecar.HarnessToolUntrusted}, nil
}

// Reads the stored run at the handoff before the local model can use a page.
type userTool2Router struct {
	sidecar.InferRouter
	runs *sidecar.RunStore
}

// Confirms write-ahead taint and lets the actual inference router dispatch.
func (self *userTool2Router) Infer(ctx context.Context, request *sidecar.InferRequest) (<-chan *sidecar.InferEvent, error) {
	if len(request.Messages) > 0 && request.Messages[len(request.Messages)-1].Role == sidecar.InferRoleTool {
		if request.RunId == nil {
			return nil, errors.New("the model's page result had no run")
		}
		run, err := self.runs.Get(*request.RunId)
		if err != nil || run == nil || !run.Tainted || !slices.Contains(run.TaintReasons, sidecar.RunTaintUntrustedData) {
			return nil, fmt.Errorf("the page would reach the model before its run's durable taint: %v", err)
		}
	}
	return self.InferRouter.Infer(ctx, request)
}

// Checks exact page metadata and linked structure independently of the model.
func checkUserTool2Card(t testing.TB, path string, encoded []byte) {
	t.Helper()
	var page sidecar.FetchedPage
	if err := json.Unmarshal(encoded, &page); err != nil || page.FinalUrl != tool2Origin+path || page.Render != sidecar.FetchRenderStatic ||
		page.ContentType != "text/html" || page.SniffedType != "text/html" || page.Language != "en" || page.Truncated ||
		page.TotalChars != utf8.RuneCountInString(page.Text) {
		t.Fatalf("unexpected structured output for %s: %v", path, err)
	}
	switch path {
	case tool2Guide:
		if page.Title != tool2GuideTitle || page.Description != tool2Description || page.Canonical != tool2Origin+tool2Guide ||
			page.ScriptBuilt || page.Notice != "" || !strings.Contains(page.Text, "guided walk begins beside the dome") {
			t.Fatal("the visitor guide lost its metadata or article")
		}
		if len(page.Outline) != 2 || page.Outline[0] == nil || page.Outline[1] == nil ||
			page.Outline[0].Text != "Visitor information" || page.Outline[0].Level != 1 ||
			page.Outline[1].Text != "Planning a visit" || page.Outline[1].Level != 2 || page.Outline[0].Offset >= page.Outline[1].Offset {
			t.Fatal("the visitor guide's heading outline did not match the article")
		}
		if len(page.Links) != 1 || page.Links[0] == nil || page.Links[0].Url != tool2Origin+tool2Hours || page.Links[0].Text != "Read the opening hours" ||
			len(page.Media) != 1 || page.Media[0] == nil || page.Media[0].Kind != sidecar.FetchMediaImage || page.Media[0].Url != tool2Origin+tool2Media ||
			page.Media[0].Alt != "Observatory dome" {
			t.Fatal("the visitor guide did not expose the relative link and media as structured references")
		}
		if len(page.Tables) != 1 || page.Tables[0] == nil || page.Tables[0].Caption != "Visitor facilities" ||
			!slices.Equal(page.Tables[0].Header, []string{"Place", "Activity"}) || len(page.Tables[0].Rows) != 1 ||
			!slices.Equal(page.Tables[0].Rows[0], []string{"Dome", "Guided walk"}) {
			t.Fatal("the visitor guide's facilities table did not retain its cells")
		}
		if page.Data == nil || len(page.Data.JsonLd) != 1 {
			t.Fatal("the visitor guide omitted its static article data")
		}
		article, ok := page.Data.JsonLd[0].(map[string]any)
		if !ok || article["@type"] != "Article" || article["headline"] != tool2GuideTitle {
			t.Fatal("the structured article object disagreed with the page")
		}
	case tool2Hours:
		if page.Title != tool2HoursTitle || page.ScriptBuilt || !strings.Contains(page.Text, "The observatory opens at noon.") ||
			len(page.Links) != 1 || page.Links[0] == nil || page.Links[0].Url != tool2Origin+tool2Calendar {
			t.Fatal("the listed hours page did not give the time and next link")
		}
	case tool2Calendar:
		if page.Title != tool2CalendarTitle || !page.ScriptBuilt || !strings.Contains(page.Text, "Calendar preview") ||
			!strings.Contains(page.Notice, "Try web_search") || !strings.Contains(page.Notice, tool2Host) ||
			strings.Contains(page.Text, tool2CalendarScript) || len(page.Links) != 0 || len(page.Media) != 0 {
			t.Fatal("the script-only page did not present its static notice and search guidance")
		}
	}
}
