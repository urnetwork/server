//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// INST-7 and INST-11: the gateway chosen for every harness at once, and all of ur taken out again. The models are the
// fake inference provider's, one of them outside a TEE and one inside, behind the real broker, and the laptop's daemon
// runs in the test's process, since a stock one takes only the published compute policy.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	inst7Answer       = "Recorded answer from the fake provider."
	inst7Grok         = "grok"
	inst7RowsEnd      = "row numbers to select, or 0 for none: "
	inst7WriteTwo     = "Write these changes to 2 harnesses' files and seal them?"
	inst7RemoveAll    = "Apply these changes and remove the selected install metadata for this instance?"
	inst7DisclosureAt = "Engy runs this model outside a TEE."
	// What the shared close counts of each session: the model calls its run holds.
	inst7CallEffect = "recorded model call"
	// The models Dana chose for her harnesses herself, each in a setting that --default takes for the gateway's.
	inst7OwnHaiku = "claude-haiku-5"
	inst7OwnCodex = "gpt-5.6"
	// How long one command of Dana's may take, her answers included.
	inst7CommandTimeout = 90 * time.Second
)

// What Dana's harnesses hold before ur is on her laptop, by path under her home.
var inst7Own = map[string]string{
	".claude/settings.json": "{\n  \"theme\": \"dark\",\n  \"env\": {\"EDITOR\": \"vi\", \"ANTHROPIC_DEFAULT_HAIKU_MODEL\": \"" + inst7OwnHaiku + "\"},\n  \"permissions\": {\"allow\": [\"Read\"], \"deny\": [\"Read(.env)\"]}\n}\n",
	".claude.json":          "{\n  \"numStartups\": 12,\n  \"mcpServers\": {\n    \"tickets\": {\"type\": \"stdio\", \"command\": \"tickets-mcp\", \"args\": []}\n  }\n}\n",
	".codex/config.toml":    "# Dana's own\nmodel = \"" + inst7OwnCodex + "\" # the big one\n\n[tui]\nnotifications = true\n",
	".cursor/hooks.json":    "{\n  \"version\": 1,\n  \"hooks\": {\n    \"stop\": [{\"command\": \"notify-send done\"}]\n  }\n}\n",
}

// Dana's laptop and phone on a network that buys from the fake provider.
type inst7Gateway struct {
	*cacheStackWorld
	closing *caseClose
	laptop  *userFlLaptop
	caller  *directComputeCaller
	phone   *directComputeCaller
	records []*sidecar.SidecarRecord
	vaultId sidecar.Id
	// what Dana asks her models, which no server may hold
	question string
	// Her home and the instance's seals before any ur install.
	home map[string]string
}

// Runs a case on a laptop whose Codex goes through ur's gateway, and closes it.
func runInst7Gateway(t *testing.T, name string, run func(ctx context.Context, t testing.TB, world *inst7Gateway)) {
	t.Helper()
	// before the close, whose findings then withhold the qualification
	stock := newUserVariantRun(t, name, "default")
	closing := newCaseClose(t, name, nil)
	closing.leaveOut("the case holds each call's charge to its provider's prices and to the ledger (checkCache11Charges)", sidecartest.CaseCheckMoney)
	closing.leaveOut("Dana's other device verifies the signed calls and rebuilds each request from its run (requireCalls)", sidecartest.CaseCheckRecord)
	executable := buildUserGatewayUr(t)
	settings := defaultCacheStackSettings()
	settings.Tee = true
	answer := func(*computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		return &computetest.FakeInferenceTurn{Deltas: []string{inst7Answer}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 6}}
	}
	runCacheStackCase(t, settings, answer, func(ctx context.Context, cache *cacheStackWorld) {
		t := cache.t
		callers, records := cache.addDana(ctx, "dana-gateway", 2)
		devices := userFlDevicesOf(t, callers[0].device, callers[1].device)
		me, err := userBotAgentsClient(t, callers[0].device).RegisterMe(ctx, nil)
		if err != nil {
			t.Fatalf("register Dana's own agent: %v", err)
		}
		awaitUserFlKeys(t, ctx, devices, me.AgentsRepoId, me.InboxRepoId)
		world := &inst7Gateway{cacheStackWorld: cache, closing: closing, caller: callers[0], phone: callers[1], records: records,
			laptop:   newUserFlLaptop(t, ctx, executable, devices[0], callers[0].Router),
			question: cache.T3().Net().Capture().CanaryText("what Dana asked her model")}
		if world.vaultId, err = records[0].SessionReader().VaultId(); err != nil {
			t.Fatal(err)
		}
		for path, content := range inst7Own {
			path = filepath.Join(world.laptop.cli.home, path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(world.program(inst7Grok), []byte("#!/bin/sh\necho ran > \""+world.grokRan()+"\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		world.home = userFlTree(t, world.laptop.cli.home)
		// the first call a harness makes through the gateway is refused at the broker once, or its settlement's answer is lost
		disturbed := stock.Disturb(t, cache.World, 0, 1, stock.directCallFault())
		run(ctx, t, world)
		disturbed()
		if _, err := os.Stat(world.grokRan()); !os.IsNotExist(err) {
			t.Fatalf("a ur command ran grok: %v", err)
		}
		world.finish(t, ctx)
		if !t.Failed() {
			stock.Complete()
		}
	})
}

// Where a harness's program is on the laptop's PATH.
func (self *inst7Gateway) program(binary string) string {
	return filepath.Join(filepath.Dir(self.laptop.project), "bin", binary)
}

// The file grok leaves once it has run.
func (self *inst7Gateway) grokRan() string {
	return filepath.Join(filepath.Dir(self.laptop.project), "grok-ran")
}

// The seals of the laptop's instance, by harness. The telemetry pair beside them is every harness's, sealed by the first
// install that exports its model calls and kept for the next (DESIGN 16.7).
func (self *inst7Gateway) seals(t testing.TB) []string {
	t.Helper()
	state := filepath.Join(filepath.Dir(self.laptop.project), "state", "ur", userFlInstance)
	paths, err := filepath.Glob(filepath.Join(state, "harness", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, path := range paths {
		if path == mcp.HarnessTelemetryPath(state) {
			continue
		}
		names = append(names, strings.TrimSuffix(filepath.Base(path), ".json"))
	}
	return names
}

// Fails unless Dana's home is as she had it before ur, but for the paths kept.
func (self *inst7Gateway) requireHome(t testing.TB, what string, kept ...string) {
	t.Helper()
	left := userFlTree(t, self.laptop.cli.home)
	// a vendor's own record of its sessions is the vendor's
	for path := range left {
		for _, own := range []string{".claude/projects", ".codex/sessions"} {
			if path == filepath.Join(self.laptop.cli.home, own) || strings.HasPrefix(path, filepath.Join(self.laptop.cli.home, own)+"/") {
				delete(left, path)
			}
		}
	}
	for _, path := range inst7Changed(self.home, left) {
		content, there := left[path]
		if there && slices.ContainsFunc(kept, func(keep string) bool {
			return keep == path || content == "directory" && strings.HasPrefix(keep, path+"/")
		}) {
			continue
		}
		// ur made these folders for its skills, and leaves them, emptied: a file still in one is named by its own path
		if there && content == "directory" && slices.ContainsFunc([]string{".agents", ".claude/skills"}, func(own string) bool {
			own = filepath.Join(self.laptop.cli.home, own)
			return path == own || strings.HasPrefix(path, own+"/")
		}) {
			continue
		}
		t.Errorf("%s left %s as %q, want %q", what, path, content, self.home[path])
	}
}

// Fails unless the harness's own settings name the model Dana chose there, or once the gateway is its default, don't.
func (self *inst7Gateway) requireOwnModel(t testing.TB, harness string, named bool) {
	t.Helper()
	path, model := ".claude/settings.json", inst7OwnHaiku
	if harness == userFlCodex {
		path, model = ".codex/config.toml", inst7OwnCodex
	}
	content, err := os.ReadFile(filepath.Join(self.laptop.cli.home, path))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), `"`+model+`"`) != named {
		t.Fatalf("%s names Dana's own model %s: %t, want %t:\n%s", path, model, !named, named, content)
	}
}

// A command that must end well, with what Dana answered it.
func (self *inst7Gateway) converse(t testing.TB, ctx context.Context, answers []userFlAnswer, args ...string) string {
	t.Helper()
	// a question nobody expected ends the command here, not the whole case's time
	ctx, cancel := context.WithTimeout(ctx, inst7CommandTimeout)
	defer cancel()
	ended := self.laptop.cli.converse(ctx, answers, args...)
	if ended.err != nil {
		t.Fatalf("ur %v: %v\n%s", args, ended.err, ended.output)
	}
	self.closing.Screens().Showed("laptop", "ur "+strings.Join(args, " "), ended.output)
	return ended.output
}

// The runs of every session, as Dana's second device reads them.
func (self *inst7Gateway) runs(t testing.TB, ctx context.Context) map[string]*sidecar.SessionRunView {
	t.Helper()
	if err := flushCaseRecord(ctx, self.records[0]); err != nil {
		t.Fatalf("upload the laptop's record: %v", err)
	}
	reader := self.records[1].Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read Dana's vault on her phone: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, self.vaultId, nil); err != nil {
		t.Fatalf("open Dana's vault on her phone: %v", err)
	}
	runs := map[string]*sidecar.SessionRunView{}
	for _, entry := range reader.Entries(self.vaultId) {
		if entry.Kind() != sidecar.RecordKindContext || entry.State != sidecar.RecordEntryLive || entry.BodyInvalid {
			continue
		}
		body := &protocol.ContextBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		if err != nil {
			t.Fatal(err)
		}
		for _, sessionId := range body.GetSessionIds() {
			if known := runs[sessionId]; known != nil {
				if known.RunId != runId {
					t.Fatalf("session %s is recorded as two runs", sessionId)
				}
				continue
			}
			view, err := self.records[1].SessionReader().Open(ctx, self.vaultId, runId)
			if errors.Is(err, sidecar.ErrSessionRunUnknown) {
				// a session on Dana's own plan, whose model calls went to its vendor, leaves its hooks' entries alone
				view, err = &sidecar.SessionRunView{RunId: runId}, nil
			}
			if err != nil {
				t.Fatalf("open the run of session %s: %v", sessionId, err)
			}
			runs[sessionId] = view
		}
	}
	return runs
}

// Each call to the provider was charged once and none is still held.
func (self *inst7Gateway) requireCharged(t testing.TB, ctx context.Context) {
	t.Helper()
	self.requireChargedAfter(t, ctx, 0)
}

// As requireCharged, where an earlier check booked the first booked calls.
func (self *inst7Gateway) requireChargedAfter(t testing.TB, ctx context.Context, booked int) {
	t.Helper()
	if refusals := self.provider.Refusals(); len(refusals) != 0 {
		t.Fatalf("the provider refused %d calls: %+v", len(refusals), refusals[0])
	}
	checkCache11Charges(t, ctx, self.cacheStackWorld, self.caller, len(self.provider.Calls()), self.callCount()-booked)
}

// The case's end: the broker's own log, then the checks of the shared close, which reads every other log, store and
// answer for what Dana asked, and counts the calls her other device finds in the runs.
func (self *inst7Gateway) finish(t testing.TB, ctx context.Context) {
	t.Helper()
	self.checkDirectLog(map[string]string{"what Dana asked": self.question, "what her model answered": inst7Answer})
	runs := self.runs(t, ctx)
	self.closing.Effects().Read(inst7CallEffect, func(ctx context.Context) ([]string, error) {
		calls := []string{}
		for sessionId, run := range runs {
			for at := range run.Calls {
				calls = append(calls, inst7CallKey(sessionId, at))
			}
		}
		return calls, nil
	})
	self.closing.finish(ctx, t)
}

// A recorded call in the close's count: its session and its place in the session's run.
func inst7CallKey(sessionId string, at int) string {
	return fmt.Sprintf("%s %d", sessionId, at)
}

// One whole session of a turn or more, whose model answers through the provider.
func (self *inst7Gateway) converseThroughGateway(t testing.TB, ctx context.Context, binary, sessionId, prompt string, command ...string) {
	t.Helper()
	calls, vendor := self.callCount(), self.laptop.vendor.count()
	session := self.laptop.open(t, ctx, binary, sessionId, command...)
	reply := session.prompt(t, prompt+" "+self.question)
	if reply.Answer != inst7Answer {
		t.Fatalf("%s %v answered %q", binary, command, reply.Answer)
	}
	self.closing.Screens().Showed("laptop", "its harness's answer", reply.Answer)
	self.closing.Screens().Says("laptop", "its harness's answer", inst7Answer)
	session.finish(t)
	session.close(t)
	for at := range session.asks {
		self.closing.Effects().Did(inst7CallEffect, inst7CallKey(sessionId, at))
	}
	if got := self.callCount() - calls; got != session.asks || self.laptop.vendor.count() != vendor {
		t.Fatalf("%s %v sent the provider %d calls of its %d, and its vendor %d", binary, command, got, session.asks, self.laptop.vendor.count()-vendor)
	}
}

// Fails unless each session's own run holds exactly its one call, to its model, and Dana's other device reads in it what
// she asked.
func (self *inst7Gateway) requireCalls(t testing.TB, ctx context.Context, models map[string]string) {
	t.Helper()
	runs := self.runs(t, ctx)
	for sessionId, model := range models {
		run := runs[sessionId]
		if run == nil {
			t.Fatalf("Dana's vault holds no run of session %s", sessionId)
		}
		if len(run.Calls) != 1 || run.Calls[0].Body.GetModel() != model || run.Calls[0].Body.GetRoute() != sidecar.RecordModelCallRouteDirect {
			t.Fatalf("the run of session %s holds %d calls, not its one to %s", sessionId, len(run.Calls), model)
		}
		self.showCalls(t, ctx, sessionId, run)
	}
}

// Dana's other device reads each call of the session's run whole, with what she asked in it.
func (self *inst7Gateway) showCalls(t testing.TB, ctx context.Context, sessionId string, run *sidecar.SessionRunView) {
	t.Helper()
	for at, call := range run.Calls {
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: run, Call: call})
		if err != nil || rebuilt.Check != sidecar.SessionCheckVerified || rebuilt.Request == nil {
			t.Fatalf("call %d of session %s does not rebuild: %+v, %v", at, sessionId, rebuilt, err)
		}
		request, err := json.Marshal(rebuilt.Request)
		if err != nil {
			t.Fatal(err)
		}
		screen := "call " + inst7CallKey(sessionId, at)
		self.closing.Screens().Showed("phone", screen, string(request))
		self.closing.Screens().Says("phone", screen, self.question)
	}
}

// The question which model takes a harness's tier, and its answer.
func inst7Tier(harness, tier, model string) userFlAnswer {
	return userFlAnswer{question: fmt.Sprintf("the models key maps no model to %s's %s tier; these models may take it:", harness, tier),
		until: fmt.Sprintf("the %s tier's model, by its number or name: ", tier), reply: model}
}

// Dana puts the gateway into every harness on her laptop with one checklist, one disclosure and one approval.
func TestE2eUserInst7(t *testing.T) {
	runInst7Gateway(t, "INST-7", func(ctx context.Context, t testing.TB, world *inst7Gateway) {
		laptop, running := world.laptop, world.laptop.device.Sidecar()
		userDirectDisclosureView(t, ctx, running, 2, 0)

		// 1 to 3. One command, from the checklist to its one approval.
		output := world.converse(t, ctx, slices.Concat([]userFlAnswer{
			{question: "ur install found 2 harnesses on this computer. Pick the ones to set up:", until: inst7RowsEnd, reply: ""},
			inst7Tier(userFlClaude, "opus", cacheStackMarkedModel), inst7Tier(userFlClaude, "sonnet", teeWorldModel), inst7Tier(userFlClaude, "haiku", teeWorldModel),
			inst7Tier(userFlCodex, "model", cacheStackBreakpointModel),
			{question: inst7DisclosureAt, until: "or anything else for Not now: ", reply: sidecar.HarnessDisclosureAcknowledgment},
			// then the search engines, which a model's own web search reaches through the gateway
		}, userSearchNoticeAnswers(sidecar.HarnessDisclosureAcknowledgment), []userFlAnswer{{question: inst7WriteTwo, reply: "y"}}), "install", "--gateway")
		world.closing.Screens().Says("laptop", "ur install --gateway", "claude set up, sealed ", "codex set up, sealed ")
		checklist, rest, _ := strings.Cut(output, inst7RowsEnd)
		if !strings.Contains(checklist, "1 [x] claude") || !strings.Contains(checklist, "2 [x] codex") || strings.Contains(checklist, "] grok") {
			t.Fatalf("the checklist is not Claude Code and Codex, both checked:\n%s", checklist)
		}
		if rows, under, _ := strings.Cut(checklist, "2 [x] codex"); strings.Contains(rows, "--gateway") || strings.Contains(rows, "grok: ") || !strings.Contains(under, "grok: no --gateway, since Grok can't use the local gateway\n") {
			t.Fatalf("grok is not named under the checklist:\n%s", checklist)
		}
		if asked := strings.Count(rest, inst7DisclosureAt); asked != 1 {
			t.Fatalf("the disclosure was shown %d times:\n%s", asked, output)
		}
		preview, _, _ := strings.Cut(rest[strings.LastIndex(rest, "or anything else for Not now: "):], inst7WriteTwo)
		claude, codex, both := strings.Cut(preview, "\nCodex (codex) · ")
		if !both || !strings.Contains(claude, "Claude Code (claude) · ") {
			t.Fatalf("the preview does not show both harnesses:\n%s", preview)
		}
		for path, shown := range map[string]string{
			".claude/settings.json": claude, ".claude/ur-settings.json": claude, ".codex/config.toml": codex, ".codex/ur.config.toml": codex,
		} {
			if !strings.Contains(shown, filepath.Join(laptop.cli.home, path)) {
				t.Errorf("the preview does not show %s beside its harness's other files:\n%s", path, shown)
			}
		}
		grants := map[string]sidecar.Id{}
		status := laptop.cli.status(t, ctx)
		for _, view := range status.Grants.Grants {
			grants[view.Grant.Harness] = view.Grant.GrantId
		}
		if !status.Listener.Serving || len(status.Grants.Grants) != 2 || len(grants) != 2 || grants[userFlClaude] == grants[userFlCodex] ||
			grants[userFlClaude] == (sidecar.Id{}) || grants[userFlCodex] == (sidecar.Id{}) {
			t.Fatalf("each harness does not have a grant of its own: %+v", status)
		}
		userDirectDisclosureView(t, ctx, running, 2, 2)
		if world.callCount() != 0 {
			t.Fatalf("installing made %d paid calls", world.callCount())
		}
		if seals := world.seals(t); !slices.Equal(seals, []string{userFlClaude, userFlCodex}) {
			t.Fatalf("the install sealed %v", seals)
		}
		world.requireOwnModel(t, userFlClaude, true)
		world.requireOwnModel(t, userFlCodex, true)

		// A call from each harness, each in its own run.
		world.converseThroughGateway(t, ctx, userFlClaude, "dana-claude", "Fix the header.", "ur", "claude")
		world.converseThroughGateway(t, ctx, userFlCodex, "dana-codex", "Fix the footer.", "codex", "--profile", "ur")
		calls := map[string]string{"dana-claude": cacheStackMarkedModel, "dana-codex": cacheStackBreakpointModel}
		world.requireCalls(t, ctx, calls)

		// 4. grok, with everything but the gateway.
		installed := userFlTree(t, laptop.cli.home)
		laptop.install(t, ctx, inst7Grok)
		if seals := world.seals(t); !slices.Equal(seals, []string{userFlClaude, userFlCodex, inst7Grok}) {
			t.Fatalf("ur install grok sealed %v", seals)
		}
		for _, path := range inst7Changed(installed, userFlTree(t, laptop.cli.home)) {
			if path = strings.TrimPrefix(path, laptop.cli.home+"/"); path != ".cursor" && path != ".cursor/hooks.json" && path != ".cursor/mcp.json" {
				t.Errorf("ur install grok changed %s", path)
			}
		}
		if after := laptop.cli.status(t, ctx); len(after.Grants.Grants) != 2 {
			t.Fatalf("setting grok up made a grant: %+v", after)
		}

		// Also: --default with the checklist, then ur uninstall. Each harness is the gateway's until then, started plain,
		// and holds what it replaced for the uninstall to put back.
		world.converse(t, ctx, []userFlAnswer{
			{question: "Pick the ones to set up:", until: inst7RowsEnd, reply: ""},
			{question: inst7WriteTwo, reply: "y"},
		}, "install", "--gateway", "--default")
		world.requireOwnModel(t, userFlClaude, false)
		world.requireOwnModel(t, userFlCodex, false)
		world.converseThroughGateway(t, ctx, userFlClaude, "dana-claude-default", "Fix the menu.", "claude")
		world.converseThroughGateway(t, ctx, userFlCodex, "dana-codex-default", "Fix the logo.", "codex")
		calls["dana-claude-default"], calls["dana-codex-default"] = cacheStackMarkedModel, cacheStackBreakpointModel
		world.requireCalls(t, ctx, calls)
		if after := laptop.cli.status(t, ctx); len(after.Grants.Grants) != 2 {
			t.Fatalf("--default made another grant: %+v", after)
		}
		removed := world.converse(t, ctx, []userFlAnswer{
			{question: "ur is set up in 3 harnesses. Pick the ones to take it out of:", until: inst7RowsEnd, reply: ""},
			{question: inst7RemoveAll, reply: "y"},
		}, "uninstall")
		if restored := strings.Count(removed, "\nthe gateway's default: restored\n"); restored != 2 {
			t.Fatalf("the preview names %d defaults restored, want both:\n%s", restored, removed)
		}
		world.closing.Screens().Says("laptop", "ur uninstall", "the gateway's default: restored")
		world.requireHome(t, "ur uninstall")
		if after := laptop.cli.status(t, ctx); after.Listener.Serving || len(after.Grants.Grants) != 0 || len(world.seals(t)) != 0 {
			t.Fatalf("ur uninstall left %v sealed and %+v", world.seals(t), after)
		}
		world.requireCharged(t, ctx)
	})
}

// Dana takes ur out of every harness: every byte that is not ur's stays as it was, and nothing afterwards records.
func TestE2eUserInst11(t *testing.T) {
	runInst7Gateway(t, "INST-11", func(ctx context.Context, t testing.TB, world *inst7Gateway) {
		laptop, running := world.laptop, world.laptop.device.Sidecar()
		disclosure := userDirectDisclosureView(t, ctx, running, 2, 0)
		if output, err := answerUserCliPrompt(t, laptop.cli.command(ctx, laptop.cli.executable, "disclosures", "ack", directFixtureDisclosure),
			strings.TrimSpace(disclosure.TerminalText()), `type "I understand"`, sidecar.HarnessDisclosureAcknowledgment, func() {}); err != nil {
			t.Fatalf("acknowledge the provider's disclosure: %q, %v", output, err)
		}
		for tier, model := range map[string]string{"opus": cacheStackMarkedModel, "sonnet": teeWorldModel, "haiku": teeWorldModel} {
			laptop.cli.setModels(t, ctx, "--harness="+userFlClaude, "--tier="+tier, model)
		}
		laptop.install(t, ctx, userFlClaude, "--gateway", "--default")
		world.requireOwnModel(t, userFlClaude, false)

		// Codex by an earlier ur at another path, which is gone since.
		earlier := *laptop.cli
		earlier.executable = filepath.Join(filepath.Dir(laptop.project), "earlier", "ur")
		if err := os.MkdirAll(filepath.Dir(earlier.executable), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := inst7Copy(laptop.cli.executable, earlier.executable); err != nil {
			t.Fatal(err)
		}
		older := *laptop
		older.cli = &earlier
		older.install(t, ctx, userFlCodex)
		// grok, whose program Dana has removed since. It is the released harness of the three the gateway leaves out.
		laptop.install(t, ctx, inst7Grok)
		if err := os.Remove(world.program(inst7Grok)); err != nil {
			t.Fatal(err)
		}

		// Recorded sessions of both, Claude Code's through the gateway it now uses by itself.
		world.converseThroughGateway(t, ctx, userFlClaude, "dana-claude", "Fix the header.", "claude")
		own := laptop.open(t, ctx, userFlCodex, "dana-codex", userFlCodex)
		own.prompt(t, "Fix the footer.")
		own.finish(t)
		own.close(t)
		before := world.runs(t, ctx)
		if before["dana-claude"] == nil || before["dana-codex"] == nil {
			t.Fatalf("the installs record %v", slices.Collect(maps.Keys(before)))
		}
		world.requireCalls(t, ctx, map[string]string{"dana-claude": cacheStackMarkedModel})
		taints := inst7Taints(t, ctx, laptop.runs)
		if err := os.Remove(earlier.executable); err != nil {
			t.Fatal(err)
		}

		// One skill file Dana edited.
		skills, err := filepath.Glob(filepath.Join(laptop.cli.home, ".agents", "skills", "*", "SKILL.md"))
		if err != nil || len(skills) == 0 {
			t.Fatalf("Codex's install left no skill: %v", err)
		}
		edited := skills[0]
		content, err := os.ReadFile(edited)
		if err != nil {
			t.Fatal(err)
		}
		content = append(content, "\nAsk me before the big ones.\n"...)
		if err := os.WriteFile(edited, content, 0o600); err != nil {
			t.Fatal(err)
		}
		token, err := laptop.cli.command(ctx, laptop.cli.executable, "gateway", "token", "--harness", userFlClaude).Output()
		if err != nil {
			t.Fatalf("read a token of Claude Code's grant: %v", err)
		}
		port := laptop.cli.status(t, ctx).Listener.Port
		if status, err := inst7GatewayModels(ctx, port, string(token)); err != nil || status != http.StatusOK {
			t.Fatalf("the grant's token is not taken before the uninstall: %d, %v", status, err)
		}

		// 1 and 2. The checklist, all of it checked, and one approval.
		installed := userFlTree(t, laptop.cli.home)
		output := world.converse(t, ctx, []userFlAnswer{
			{question: "ur is set up in 3 harnesses. Pick the ones to take it out of:", until: inst7RowsEnd, reply: ""},
			{question: inst7RemoveAll, reply: "y"},
		}, "uninstall")
		checklist, preview, _ := strings.Cut(output, inst7RowsEnd)
		rows := map[string]string{}
		for line := range strings.Lines(checklist) {
			if _, row, checked := strings.Cut(line, "[x] "); checked {
				rows[strings.Fields(row)[0]] = row
			}
		}
		if len(rows) != 3 || strings.Contains(checklist, "[ ]") || !strings.Contains(rows[userFlClaude], "the gateway's default: restored") ||
			rows[userFlCodex] == "" || !strings.Contains(rows[inst7Grok], "program gone; its files still hold ur's entries") {
			t.Fatalf("the checklist does not say what each harness holds:\n%s", checklist)
		}
		for _, says := range []string{"kept: changed since ur wrote it", edited, "revoke the gateway grant and its tokens"} {
			if !strings.Contains(preview, says) {
				t.Errorf("the preview does not say %q:\n%s", says, preview)
			}
		}

		// 3. Every file as Dana had it, but her edited skill. No seal, no grant and no token.
		world.requireHome(t, "ur uninstall", edited)
		if left, err := os.ReadFile(edited); err != nil || string(left) != string(content) {
			t.Fatalf("Dana's skill reads %q: %v", left, err)
		}
		after := laptop.cli.status(t, ctx)
		if after.Listener.Serving || len(after.Grants.Grants) != 0 || len(world.seals(t)) != 0 {
			t.Fatalf("ur uninstall left %v sealed and %+v", world.seals(t), after)
		}
		if status, err := inst7GatewayModels(ctx, port, string(token)); err == nil && status == http.StatusOK {
			t.Fatal("the revoked grant's token is still taken")
		}
		if !strings.Contains(output, "revoked    grant ") {
			t.Fatalf("the uninstall does not name the revoked grant:\n%s", output)
		}
		world.closing.Screens().Says("laptop", "ur uninstall", "kept: changed since ur wrote it", "revoked    grant ")

		// 4. A session of each, on Dana's own plans again. Nothing of them reaches ur.
		calls, vendor := world.callCount(), laptop.vendor.count()
		laptop.cli.env = append(laptop.cli.env, userFlHarnessBareEnv+"=1")
		for _, binary := range []string{userFlClaude, userFlCodex} {
			session := laptop.open(t, ctx, binary, "dana-after-"+binary, binary)
			session.prompt(t, "Fix the menu.")
			if reply := session.shell(t, "echo done"); reply.ExitCode != 0 || strings.TrimSpace(reply.Output) != "done" {
				t.Fatalf("%s's shell after the uninstall: %+v", binary, reply)
			}
			session.finish(t)
			session.close(t)
		}
		if world.callCount() != calls || laptop.vendor.count() <= vendor {
			t.Fatalf("after the uninstall the provider took %d calls and the vendors %d", world.callCount()-calls, laptop.vendor.count()-vendor)
		}
		if runs := world.runs(t, ctx); len(runs) != len(before) {
			t.Fatalf("a session after the uninstall reached Dana's vault: %v", slices.Collect(maps.Keys(runs)))
		}
		if now := inst7Taints(t, ctx, laptop.runs); !maps.Equal(now, taints) {
			t.Fatalf("the sessions after the uninstall changed the laptop's runs from %v to %v", taints, now)
		}

		world.requireCharged(t, ctx)

		// Also: with no daemon running the files are put back, and the grant that stays is named with its command.
		if err := os.WriteFile(edited, []byte(strings.TrimPrefix(installed[edited], "file:")), 0o600); err != nil {
			t.Fatal(err)
		}
		world.converse(t, ctx, []userFlAnswer{{question: "write these changes to claude's files and record its config seal?", reply: "y"}},
			"install", userFlClaude, "--gateway", "--default")
		again := laptop.cli.status(t, ctx)
		if !again.Listener.Serving || len(again.Grants.Grants) != 1 {
			t.Fatalf("installing again made no grant that is served: %+v", again)
		}
		grantId := again.Grants.Grants[0].Grant.GrantId
		renewed, err := laptop.cli.command(ctx, laptop.cli.executable, "gateway", "token", "--harness", userFlClaude).Output()
		if err != nil {
			t.Fatalf("read a token of the second grant: %v", err)
		}
		if status, err := inst7GatewayModels(ctx, again.Listener.Port, string(renewed)); err != nil || status != http.StatusOK {
			t.Fatalf("the second grant's token is not taken: %d, %v", status, err)
		}
		// the same gateway serves again and still refuses the first grant's token
		if status, err := inst7GatewayModels(ctx, again.Listener.Port, string(token)); err != nil || status != http.StatusUnauthorized {
			t.Fatalf("the revoked grant's token is answered %d, %v by the gateway that serves again", status, err)
		}
		laptop.cli.daemon.Close()
		output = world.converse(t, ctx, []userFlAnswer{
			{question: "ur is set up in 1 harnesses. Pick the ones to take it out of:", until: inst7RowsEnd, reply: ""},
			{question: inst7RemoveAll, reply: "y"},
		}, "uninstall")
		if strings.Contains(output, "revoked    grant ") || !strings.Contains(output, "none was revoked") || !strings.Contains(output, "gateway grants revoke <grant>") {
			t.Fatalf("with no daemon the uninstall does not name how to revoke the grant:\n%s", output)
		}
		world.closing.Screens().SaysError("laptop", "ur uninstall", "none was revoked", "gateway grants revoke <grant>")
		world.requireHome(t, "ur uninstall with no daemon", edited)
		if left := world.seals(t); len(left) != 0 {
			t.Fatalf("ur uninstall with no daemon left %v sealed", left)
		}
		// once the daemon runs, the grant still stands, and the command the uninstall named revokes it
		world.startAgain(ctx, t)
		if standing := laptop.cli.status(t, ctx).Grants.Grants; len(standing) != 1 || standing[0].Grant.GrantId != grantId {
			t.Fatalf("with no daemon the uninstall left the grants %+v, not %s", standing, grantId)
		}
		world.converse(t, ctx, nil, "gateway", "grants", "revoke", grantId.String())
		if standing := laptop.cli.status(t, ctx).Grants.Grants; len(standing) != 0 {
			t.Fatalf("the command the uninstall named left the grants %+v", standing)
		}
	})
}

// Dana's daemon again after it ended, with the gateway's commands, which are all her terminal asks of it then.
func (self *inst7Gateway) startAgain(ctx context.Context, t testing.TB) {
	t.Helper()
	directory, running := filepath.Dir(self.laptop.project), self.laptop.device.Sidecar()
	var daemon *sidecar.Daemon
	// the one that ended lets go of the instance's lock as its last act
	awaitUserHelp(t, ctx, "start Dana's daemon again", func() bool {
		var err error
		daemon, err = sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: userFlInstance, Home: self.laptop.cli.home, Version: sidecar.Version,
			StateDirectory: filepath.Join(directory, "state", "ur", userFlInstance), SocketPath: filepath.Join(directory, "ur", userFlInstance+".sock"),
			Local: self.laptop.device.settings.LocalSettings})
		if err != nil && !errors.Is(err, sidecar.ErrDaemonRunning) {
			t.Fatalf("start Dana's daemon again: %v", err)
		}
		return err == nil
	})
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close Dana's second daemon: %v", err)
		}
	})
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	for _, method := range self.laptop.gateway.DaemonMethods() {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	self.laptop.cli.daemon = daemon
}

// Each of the laptop's runs with whether it is tainted, and why.
func inst7Taints(t testing.TB, ctx context.Context, runs *sidecar.RunStore) map[sidecar.Id]string {
	t.Helper()
	listed, err := runs.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	taints := map[sidecar.Id]string{}
	for _, run := range listed {
		taints[run.RunId] = fmt.Sprint(run.Tainted, run.TaintReasons, run.SessionIds)
	}
	return taints
}

// The gateway's answer to token on its model list, which costs nothing.
func inst7GatewayModels(ctx context.Context, port int, token string) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/v1/models", port), nil)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, err
	}
	return response.StatusCode, response.Body.Close()
}

// A second name for a program, or a copy where the two are on different file systems.
func inst7Copy(from, to string) error {
	err := os.Link(from, to)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return err
	}
	content, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, content, 0o755)
}

// The names of the files that differ between two answers of harnessFiles.
func inst7Changed(before, after map[string]string) []string {
	changed := []string{}
	for path, content := range before {
		if now, held := after[path]; !held || now != content {
			changed = append(changed, path)
		}
	}
	for path := range after {
		if _, held := before[path]; !held {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed
}
