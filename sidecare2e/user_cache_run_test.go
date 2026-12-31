//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-1: an agent's requests grow only at their end. Dana's agents run in her devices' own Harness on a signed TEE
// model whose seller records every request's bytes (user_cache_run_fixture_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userCache1Agent         = "dana-fix"
	userCache1Instructions  = "Fix the failing test, and touch nothing else."
	userCache1Other         = "dana-notes"
	userCache1OtherTask     = "Write the release notes from the list Dana gives you."
	userCache1BatchReminder = "Make the calls that don't depend on each other in one response."
	userCache1MeterPrefix   = "[sidecar] turn "
	userCache1BudgetPrefix  = "budget left $"
	userCache1Closing       = "The test passes now."
	userCache1Turns         = 14
	// The turn that finishes the fix, after which the Harness has it graded.
	userCache1Checked = 8
)

// The salt's line that heads each remote request, as the request's JSON holds it.
var userCache1SaltLine = regexp.MustCompile(`\[ur:[0-9a-f]{64}\]`)

// An agent works for 40 minutes over 14 turns, with an image, two reminders and an approval it waits 7 minutes for.
// Every request starts with the one before, and a second device's agent sends the same head.
func TestE2eUserCache1(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "CACHE-1", "default")
	closing := newCaseClose(t, "CACHE-1", nil)
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		clock, otherClock := &directFixtureClock{}, &userCache1TokyoClock{}
		// a TEE seller's instance has no timer: it keeps a prefix until load evicts it (DESIGN-COMPUTE §50.9), and the clock
		// moves 40 minutes here
		seller := newUserCacheSeller(t, clock, func(settings *computetest.FakePrefixCacheSettings) { settings.Lifetime = 24 * time.Hour })
		publishUserCacheListing(t, ctx, world, nil)
		dana := newUserCacheNetwork(t, ctx, world, "dana-cache-head", 2, func(index int, settings *sidecar.SidecarSettings) {
			if index == 0 {
				userCacheHarnessSettings(settings, clock)
				// her agent owes a summary after 15 minutes of work by its run's own clock. An approval's wait is no work
				skill := *settings.Skill
				settings.Skill = &skill
				sidecar.UseAgentStatusWriterForTest(t, &skill, clock, nil)
				return
			}
			userCacheHarnessSettings(settings, otherClock)
		})
		laptop, desktop := dana.callers[0], dana.callers[1]
		seller.install(t, ctx, world, laptop, nil)
		desktopPath := seller.install(t, ctx, world, desktop, nil)
		gate, err := world.InstallApprovalGate(ctx, laptop.device)
		if err != nil {
			t.Fatal(err)
		}
		const sharedPath, sharedBefore, sharedAfter = "AGENTS.md", "# Totals\n", "# Totals\nRun check.sh before a commit.\n"
		shared, err := dana.CreateRepo(ctx, laptop.device, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, dana.WorldNetwork, shared.RepoId())
		seed := userProgramWrite(ctx, t, shared, sharedPath, []byte(sharedBefore))

		canary := world.serviceLog.CanaryText("cache prompt")

		core := laptop.device.Sidecar()
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		workspaces := t.TempDir()
		harness.SetHost(userBotFileWorkspace(workspaces))
		workspaces = harness.WorkspaceParentForTest()
		app := net6SdkApp(t, ctx, core, append(userCacheRunHarnessMethods(core), sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx})...))
		view, err := app.NewHarness("{}")
		if err != nil {
			t.Fatal(err)
		}
		agent := newUserCacheAgent(t, view, harness, fmt.Sprintf(`{"name":%q,"model":%q,"instructions":%q,"budget":{"run":5}}`, userCache1Agent, userPolicyTee, userCache1Instructions))
		events := newUserCacheEvents(t, agent)
		userCache1Workspace(t, workspaces)
		seller.busy(run, userCache1Turns)

		// turns 1 and 2: Dana asks, and the agent looks and asks for what it shows
		seller.script(t, userCachePlanned(t, userCacheTool(t, "look", "ls", map[string]any{"path": "."}), "Find why the test fails"),
			userCacheText("Send me what the failing test shows."))
		userCachePrompt(t, ctx, view, agent, events, "The test in total.sh, total_test.sh or expected.txt fails. Fix it. "+canary)

		// turns 3 to 8: her screenshot, three reads that could have been one call, the fix, and a note that needs her
		picture := userCache1Picture(t)
		payload := map[string]any{"repo": shared.RepoId().String(), "path": sharedPath, "content": sharedAfter, "base_version": seed.PathVersion}
		seller.script(t, userCacheTool(t, "read-1", "read", map[string]any{"path": "total.sh"}),
			userCacheTool(t, "read-2", "read", map[string]any{"path": "total_test.sh"}),
			userCacheTool(t, "read-3", "read", map[string]any{"path": "expected.txt"}),
			userCachePlanned(t, userCacheTool(t, "fix", "edit", map[string]any{"path": "total.sh", "edits": []any{map[string]any{"oldText": "a - b", "newText": "a + b"}}}),
				"Fix total.sh and tell the team"),
			userCacheTool(t, "note", "evs_write", payload),
			userCacheText("Fixed. The team's note waits for your approval."))
		// once the note waits, the Harness has the finished fix graded in a conversation of its own
		seller.passCheck(t, "echo $((a + b))")
		// the app has no control that attaches a picture, so this prompt goes to the same Harness directly
		if err := agent.Prompt(ctx, "It prints this. total.sh, total_test.sh and expected.txt are all of it.", [][]byte{picture}); err != nil {
			t.Fatal(err)
		}
		waiting := events.until(t, ctx, sidecar.HarnessEventAgentSettled)
		userCacheRequireSettled(t, "the fix", waiting)

		// turn 9: seven minutes later Dana approves the note from her other device, and the call's result comes back
		clock.Advance(7 * time.Minute)
		seller.script(t, userCacheText("The note is written."))
		userCache1Approve(t, ctx, dana, gate, sharedPath)
		events.until(t, ctx, sidecar.HarnessEventCallResumed)
		userCacheRequireSettled(t, "the approved note", events.until(t, ctx, sidecar.HarnessEventAgentSettled))
		userCacheAwaitIdle(t, ctx, agent)
		if written, _, err := userProgramRead(ctx, shared, sharedPath); err != nil || string(written) != sharedAfter {
			t.Fatalf("the approved note reads %q, %v", written, err)
		}

		// turns 10 to 14 take 33 minutes of work, 20 of them on turn 10, after which the agent owes a summary. It writes that
		// at turn 11, with no plan of a prompt that asks for reads alone, then makes the last checks. Dana asks for them in
		// her terminal, which takes the same run up
		seller.answersTake(clock, 20*time.Minute, 0, 13*time.Minute)
		seller.script(t, userCacheTool(t, "check-1", "grep", map[string]any{"pattern": "a \\+ b", "path": "total.sh"}),
			userCacheTool(t, "summary", "agent_summary", map[string]any{"text": "total.sh adds again, and the team's note says to run check.sh."}),
			userCacheTool(t, "check-2", "read", map[string]any{"path": "total.sh"}),
			userCacheTool(t, "check-3", "ls", map[string]any{"path": "."}),
			userCacheText(userCache1Closing))
		terminal := openDue26Terminal(ctx, t, newUserModelPolicyCli(t, ctx, executable, core, userCacheRunHarnessMethods(core)...), userCache1Agent)
		terminal.enter(t, "Check it once more.")
		userCacheRequireSettled(t, "the check from the terminal", events.until(t, ctx, sidecar.HarnessEventAgentSettled))
		userCacheAwaitIdle(t, ctx, agent)
		terminal.awaitText(ctx, t, userCache1Closing)
		terminal.quit(ctx, t)

		calls, prefixes, checks := []*userCacheCall{}, [][]byte{}, []int{}
		records := seller.cache.Records()
		for i, call := range seller.called(agent.Id()) {
			if call.Check {
				checks = append(checks, i)
				continue
			}
			calls, prefixes = append(calls, call), append(prefixes, records[i].Prefix)
		}
		if !slices.Equal(checks, []int{userCache1Checked}) || seller.checks.Remaining() != 0 {
			seller.trace(t, agent.Id())
			t.Fatalf("the Harness graded the fix after requests %v, want once after request %d", checks, userCache1Checked)
		}
		if len(calls) != userCache1Turns || seller.model.Remaining() != 0 {
			seller.trace(t, agent.Id())
			t.Fatalf("the run sent %d requests with %d turns left, want %d and none", len(calls), seller.model.Remaining(), userCache1Turns)
		}
		seller.requireAskedAgain(t, run)
		requests := make([]*userCacheBlocks, len(calls))
		for i, call := range calls {
			requests[i] = userCacheBlocksOf(t, call.Body)
			if call.SaltLine != calls[0].SaltLine || requests[i].Head != requests[0].Head {
				t.Fatalf("request %d has another salt line or a head of %d blocks, the first %d", i+1, requests[i].Head, requests[0].Head)
			}
			if i == 0 {
				continue
			}
			requests[i].requireStarts(t, fmt.Sprintf("request %d", i+1), requests[i-1])
			userCacheRequireSettings(t, fmt.Sprintf("request %d", i+1), calls[i-1].Body, call.Body)
			if call.Usage.ReadTokenCount == 0 {
				t.Fatalf("the seller's cache served nothing of request %d", i+1)
			}
		}
		for i := 1; i < len(calls); i += 1 {
			if !bytes.HasPrefix(prefixes[i], prefixes[i-1]) {
				t.Fatalf("request %d's bytes do not start with request %d's", i+1, i)
			}
		}
		last := requests[len(requests)-1]
		body := bytes.Join(last.Blocks[last.Head:], nil)
		// one meter line for each batch of tool calls, turns 1, 3 to 7 and 10 to 13, and each reminder, all where they were first
		// written
		if meters := bytes.Count(body, []byte(userCache1MeterPrefix)); meters != 10 {
			t.Errorf("the last request holds %d meter lines, want one for each of 10 batches", meters)
		}
		if budgets := bytes.Count(body, []byte(userCache1BudgetPrefix)); budgets != 10 {
			t.Errorf("%d meter lines say what is left of the run's budget, want all 10", budgets)
		}
		for name, text := range map[string]string{"batching": userCache1BatchReminder, "summary": sidecar.AgentSummaryReminderText} {
			if count := bytes.Count(body, []byte(text)); count != 1 {
				t.Errorf("the last request holds the %s reminder %d times, want once", name, count)
			}
		}
		if bytes.Contains(body, []byte("write what you understood first")) {
			t.Error("a write was refused for want of a plan, the summary the Harness asked for among them")
		}
		// the batching reminder ends turn 6's request, after the third read, and the summary's first goes with turn 11's
		at := len(requests[5].Blocks) - 1
		if !bytes.Contains(requests[5].Blocks[at], []byte(userCache1BatchReminder)) || !bytes.Equal(last.Blocks[at], requests[5].Blocks[at]) {
			t.Errorf("the batching reminder did not follow the third read, or moved after it was sent: %s", userCacheClip(string(requests[5].Blocks[at])))
		}
		if before, at := requests[9].index(sidecar.AgentSummaryReminderText), requests[10].index(sidecar.AgentSummaryReminderText); before != -1 ||
			at < 0 || !bytes.Equal(last.Blocks[at], requests[10].Blocks[at]) {
			t.Errorf("the summary's reminder is block %d of turn 10's request and %d of turn 11's, or moved after it was sent", before, at)
		}
		// the picture sent at turn 3 is the same bytes at turn 14
		encoded := base64.StdEncoding.EncodeToString(picture)
		if at := requests[2].index(encoded); at < 0 || !bytes.Equal(requests[2].Blocks[at], last.Blocks[at]) {
			t.Error("the picture's bytes moved between turns 3 and 14")
		}
		userCache1RequireHead(t, requests[0], core, agent, clock)

		// another agent on the same model and profile, on another device under another clock, zone and language
		userCache1Abroad(t)
		otherHarness, err := desktop.device.Sidecar().Harness()
		if err != nil {
			t.Fatal(err)
		}
		otherHarness.SetHost(userBotFileWorkspace(t.TempDir()))
		otherApp := net6SdkApp(t, ctx, desktop.device.Sidecar(), userCacheRunHarnessMethods(desktop.device.Sidecar()))
		otherView, err := otherApp.NewHarness("{}")
		if err != nil {
			t.Fatal(err)
		}
		other := newUserCacheAgent(t, otherView, otherHarness, fmt.Sprintf(`{"name":%q,"model":%q,"instructions":%q}`, userCache1Other, userPolicyTee, userCache1OtherTask))
		otherEvents := newUserCacheEvents(t, other)
		seller.script(t, userCacheText("Send me the list."))
		userCachePrompt(t, ctx, otherView, other, otherEvents, "Start the notes.")
		otherCalls := seller.called(other.Id())
		if len(otherCalls) != 1 {
			t.Fatalf("the second agent sent %d requests, want one", len(otherCalls))
		}
		theirs := userCacheBlocksOf(t, otherCalls[0].Body)
		userCache1RequireSameHead(t, requests[0], theirs, calls[0].SaltLine, otherCalls[0].SaltLine)
		if opening := theirs.Blocks[theirs.Head]; !bytes.Contains(opening, []byte(userCache1OtherTask)) || bytes.Contains(opening, []byte(userCache1Instructions)) {
			t.Fatalf("the second agent's first message: %s", userCacheClip(string(opening)))
		}
		userCacheRequireSettings(t, "the second agent's request", calls[0].Body, otherCalls[0].Body)

		// the first run's requests rendered again on the second device
		if err := flushCaseRecord(ctx, dana.records[0]); err != nil {
			t.Fatal(err)
		}
		userCache1RenderAgain(t, ctx, dana, desktopPath, agent, seller.called(agent.Id()))
		userCacheRequirePrivate(t, world, map[string]string{"a prompt": canary, "the agent's instructions": userCache1Instructions, "its answer": userCache1Closing})
		for _, open := range []sidecar.HarnessAgent{agent, other} {
			open.Close()
		}
		if left, err := userWorkspacesIn(workspaces); err != nil || len(left) != 0 {
			t.Fatalf("the closed agent left %d workspaces: %v", len(left), err)
		}
		// her seller takes no credits: the calls to it cost her nothing here, whatever its cache served
		closing.plantPayWords(userCache1Instructions, userCache1Closing, userCache1OtherTask)
		note := closing.tierNote(ctx, t, dana.WorldNetwork)
		wallet := paySoloWallet(dana.WorldNetwork, note, directFixtureFunding, 0, nil)
		wallet.files = append(wallet.files, &caseRepoFile{repo: shared, path: sharedPath,
			versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(sharedBefore)}, {deviceName: "laptop", byteCount: len(sharedAfter)}}})
		// the team's file came first, then the agent on her laptop and the one on her other device, each with a repo of its own
		wallet.statements = append([]string{"sidecar_admit", "repo_create", "repo_create(agents)", "repo_create(agent)",
			"repo_create(agent) by " + desktop.device.Name}, wallet.statements...)
		closing.expectWallets(ctx, t, wallet)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A clock more than a year ahead, in Tokyo.
type userCache1TokyoClock struct {
	sidecar.RealClock
}

// See sidecar.Clock.
func (self *userCache1TokyoClock) Now() time.Time {
	return self.RealClock.Now().Add(400 * 24 * time.Hour).In(time.FixedZone("JST", 9*60*60))
}

// The files Dana's test is made of, in the agent's one workspace.
func userCache1Workspace(t testing.TB, workspaces string) {
	t.Helper()
	workspace := userCacheWorkspaceOf(t, workspaces)
	for name, text := range map[string]string{
		"total.sh":      "a=$1 b=$2\necho $((a - b))\n",
		"total_test.sh": "test \"$(sh total.sh 2 3)\" = \"$(cat expected.txt)\"\n",
		"expected.txt":  "5\n",
	} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// A small picture of a failing check.
func userCache1Picture(t testing.TB) []byte {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, 32, 16))
	for x := range 32 {
		for y := range 16 {
			picture.Set(x, y, color.RGBA{R: 200, G: uint8(x * 8), B: uint8(y * 16), A: 255})
		}
	}
	encoded := &bytes.Buffer{}
	if err := png.Encode(encoded, picture); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

// Dana reads the note on her other device and approves it there.
func userCache1Approve(t testing.TB, ctx context.Context, dana *userCacheNetwork, gate *sidecar.ApprovalGate, path string) {
	t.Helper()
	if err := flushCaseRecord(ctx, dana.records[0]); err != nil {
		t.Fatal(err)
	}
	approver, err := dana.callers[1].device.Sidecar().ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	approver = approver.ForHost(sidecar.ApprovalHostAppLocal)
	items, err := approver.Pending(ctx)
	if err != nil || len(items) != 1 || items[0].Render == nil {
		t.Fatalf("Dana's other device shows %d waiting approvals, want the note's: %v", len(items), err)
	}
	if shown := items[0].Render.Text(); !items[0].Render.Whole() || !strings.Contains(shown, path) {
		t.Fatalf("Dana's other device does not show her the whole write of %s:\n%s", path, shown)
	}
	if err := approver.Decide(ctx, items[0].ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: items[0].RequestSha256},
		sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, dana.records[1]); err != nil {
		t.Fatal(err)
	}
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
}

// Requires the head to hold nothing that varies: no time, date, run, request or session id, budget, meter, reminder or
// instructions, and the first message to open with the agent's instructions. A request's own id would differ between the
// run's 14, whose heads the case holds to the same bytes.
//
// The batching reminder repeats a rule of the strong prompt word for word, so that sentence stands in the head from the
// first request on, before any reminder is due.
func userCache1RequireHead(t testing.TB, request *userCacheBlocks, core *sidecar.Sidecar, agent sidecar.HarnessAgent, clock sidecar.Clock) {
	t.Helper()
	head := request.head()
	now, identity := clock.Now(), core.Identity()
	varying := map[string]string{
		"run id": agent.Run().Id().String(), "agent id": agent.Id().String(), "network id": identity.NetworkId.String(),
		"sidecar id": identity.SidecarId.String(), "client id": identity.ClientId.String(), "agent's name": userCache1Agent,
		"meter": userCache1MeterPrefix, "budget": userCache1BudgetPrefix, "summary reminder": sidecar.AgentSummaryReminderText,
		"instructions": userCache1Instructions, "date": now.UTC().Format(time.DateOnly), "local date": now.Local().Format(time.DateOnly),
		"long date": now.UTC().Format("January 2, 2006"),
	}
	for name, text := range varying {
		if bytes.Contains(head, []byte(text)) {
			t.Errorf("the head holds the %s, %q", name, text)
		}
	}
	if opening := request.index(userCache1Instructions); opening != request.Head {
		t.Errorf("the instructions are block %d, the head ends at %d", opening, request.Head)
	}
}

// Requires two agents' heads to be the same bytes past each run's own salt line. An independent run draws its own salt,
// so no other run can time what it read (DESIGN-COMPUTE D-CACHE-9).
func userCache1RequireSameHead(t testing.TB, mine *userCacheBlocks, theirs *userCacheBlocks, mySalt string, theirSalt string) {
	t.Helper()
	if mySalt == theirSalt || !userCache1SaltLine.MatchString(mySalt) || !userCache1SaltLine.MatchString(theirSalt) {
		t.Fatalf("two independent runs carry the salt lines %q and %q", mySalt, theirSalt)
	}
	myHead, theirHead := mine.head(), theirs.head()
	if bytes.Count(myHead, []byte(mySalt)) != 1 || bytes.Count(theirHead, []byte(theirSalt)) != 1 {
		t.Fatal("a head does not hold its run's salt line once")
	}
	myHead, theirHead = bytes.Replace(myHead, []byte(mySalt), nil, 1), bytes.Replace(theirHead, []byte(theirSalt), nil, 1)
	if !bytes.Equal(myHead, theirHead) {
		at := 0
		for at < len(myHead) && at < len(theirHead) && myHead[at] == theirHead[at] {
			at += 1
		}
		t.Errorf("the two agents' heads differ from byte %d:\n first %s\n second %s", at,
			userCacheClip(string(myHead[max(0, at-80):])), userCacheClip(string(theirHead[max(0, at-80):])))
	}
	if mine.Tools == 0 || mine.Tools != theirs.Tools {
		t.Errorf("the two agents offer %d and %d tools", mine.Tools, theirs.Tools)
	}
}

// Puts the process in Tokyo, speaking Japanese, until the case ends.
func userCache1Abroad(t testing.TB) {
	t.Helper()
	for name, value := range map[string]string{"TZ": "Asia/Tokyo", "LANG": "ja_JP.UTF-8", "LC_ALL": "ja_JP.UTF-8"} {
		t.Setenv(name, value)
	}
	// the runtime read TZ when the process started
	local := time.Local
	time.Local = time.FixedZone("JST", 9*60*60)
	t.Cleanup(func() { time.Local = local })
}

// Rebuilds each of the run's requests, the delivery check's among them, on Dana's other device from the signed record,
// and requires the seller's half to write the bytes it wrote the first time.
func userCache1RenderAgain(t testing.TB, ctx context.Context, dana *userCacheNetwork, path *userCachePath, agent sidecar.HarnessAgent, calls []*userCacheCall) {
	t.Helper()
	record, writerId := dana.records[1], dana.callers[0].device.Sidecar().Identity().SidecarId
	if err := record.Reader().Sync(ctx, dana.vaultId); err != nil {
		t.Fatal(err)
	}
	router, err := path.core.InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := router.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	resolution, err := catalog.Resolve(userPolicyTee, "")
	if err != nil {
		t.Fatal(err)
	}
	reader := record.SessionReader()
	run, err := reader.Open(ctx, dana.vaultId, agent.Run().Id())
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Calls) != len(calls) {
		t.Fatalf("the signed run holds %d calls, the seller read %d", len(run.Calls), len(calls))
	}
	for i, call := range run.Calls {
		if call.Body == nil || call.WriterSidecarId != writerId || call.Body.GetRoute() != sidecar.RecordModelCallRouteTee || call.Body.GetModel() != userPolicyTee {
			t.Fatalf("call %d has no TEE receipt from the laptop", i+1)
		}
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: run, Call: call,
			OtherRun: func(ctx context.Context, runId sidecar.Id) (*sidecar.SessionRunView, error) {
				return reader.Open(ctx, dana.vaultId, runId)
			}})
		if err != nil {
			t.Errorf("rebuild call %d: %v", i+1, err)
			continue
		}
		if rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil || !bytes.Equal(rebuilt.RequestSha256[:], rebuilt.CallSha256) {
			t.Errorf("call %d, a check %t, rebuilt as %s, exact %t, fault %q, %s", i+1, calls[i].Check, rebuilt.Check, rebuilt.Exact, rebuilt.Fault, rebuilt.Why)
			continue
		}
		line, body, err := path.body(&sidecar.InferCall{Request: rebuilt.Request, Entry: resolution.Entry, Effort: resolution.Effort,
			Name: resolution.Name, Policy: dana.world.policy.Policy})
		if err != nil {
			t.Fatal(err)
		}
		if line != calls[i].SaltLine || !bytes.Equal(body, calls[i].Body) {
			t.Errorf("request %d rendered on the other device is not the bytes that were sent: sha256 %x and %x", i+1,
				sha256.Sum256(body), sha256.Sum256(calls[i].Body))
		}
	}
}
