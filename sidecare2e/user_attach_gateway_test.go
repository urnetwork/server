//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ATTACH-3: the gateway beside a plain install of Claude Code. A stream that breaks is one call, one tool effect and
// one charge, and taking the gateway out leaves the install Dana had. The provider, its models and the laptop are
// INST-7's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	attach3Session = "dana-claude-streamed"
	attach3Path    = "notes/header.md"
	attach3Content = "The header needs one line less."
	attach3Install = "write these changes to claude's files and record its config seal?"
	attach3Gateway = "take the gateway's settings out of claude's files and revoke its grant?"
	attach3Search  = "search:parallel · version 1 · asks before the first search"
	attach3Closing = "The note is in your vault."
	attach3Changed = "\nAsk me before the big ones.\n"
	attach3NotNow  = "or anything else for Not now: "
	attach3Sealed  = "The remaining config seal is "
)

// What one install of Claude Code left: its seal, and the files under Dana's home.
type attach3State struct {
	seal *mcp.HarnessSeal
	home map[string]string
}

// The one seal the laptop holds for Claude Code, and the files of its home.
func readAttach3State(t testing.TB, world *inst7Gateway) *attach3State {
	t.Helper()
	state := filepath.Join(filepath.Dir(world.laptop.project), "state", "ur", userFlInstance)
	seals, unreadable, err := mcp.ReadHarnessSeals(state, world.laptop.device.settings.Ingest.HarnessConfigByteCount)
	if err != nil || unreadable != 0 || len(seals) != 1 || seals[0].Harness != userFlClaude {
		t.Fatalf("the laptop holds the seals %+v, %d unreadable: %v", seals, unreadable, err)
	}
	return &attach3State{seal: seals[0], home: userFlTree(t, world.laptop.cli.home)}
}

// The files that differ between two states of Dana's home, relative to it, leaving out the vendor's own sessions.
func (self *attach3State) changed(t testing.TB, world *inst7Gateway, before map[string]string) []string {
	t.Helper()
	paths := []string{}
	for _, path := range inst7Changed(before, self.home) {
		relative, err := filepath.Rel(world.laptop.cli.home, path)
		if err != nil {
			t.Fatal(err)
		}
		if relative != ".claude/projects" && !strings.HasPrefix(relative, ".claude/projects/") {
			paths = append(paths, relative)
		}
	}
	return paths
}

// The env block of one of Claude Code's settings files.
func readAttach3Env(t testing.TB, world *inst7Gateway, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(world.laptop.cli.home, path))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return settings.Env
}

// Dana has ur in Claude Code, then adds the gateway beside it. A stream through the gateway breaks and is sent again.
// Then she makes the gateway Claude Code's default, takes the gateway alone out, and at last everything.
func TestE2eUserAttach3(t *testing.T) {
	runInst7Gateway(t, "ATTACH-3", func(ctx context.Context, t testing.TB, world *inst7Gateway) {
		laptop := world.laptop
		userDirectDisclosureView(t, ctx, laptop.device.Sidecar(), 2, 0)

		// 1. The plain install: hooks, relay and skills, and no word of a gateway.
		laptop.install(t, ctx, userFlClaude)
		plain := readAttach3State(t, world)
		if plain.seal.Gateway != nil || slices.ContainsFunc(plain.seal.Files, func(file *mcp.HarnessSealFile) bool { return strings.HasSuffix(file.Path, "ur-settings.json") }) {
			t.Fatalf("the plain install sealed a gateway: %+v", plain.seal)
		}
		own := readAttach3Env(t, world, ".claude/settings.json")
		if own["EDITOR"] != "vi" || own["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != inst7OwnHaiku || own["ANTHROPIC_BASE_URL"] != "" || own[attachFallbackSetting] != "" {
			t.Fatalf("the plain install left Claude Code's settings with %v", own)
		}

		// The gateway's profile, a file of its own beside it. Nothing the plain install wrote changes, and the seal holds
		// the setting that keeps Claude Code from asking twice.
		world.converse(t, ctx, []userFlAnswer{
			inst7Tier(userFlClaude, "opus", cacheStackMarkedModel), inst7Tier(userFlClaude, "sonnet", teeWorldModel), inst7Tier(userFlClaude, "haiku", teeWorldModel),
			{question: inst7DisclosureAt, until: attach3NotNow, reply: sidecar.HarnessDisclosureAcknowledgment},
			{question: attach3Search, until: attach3NotNow, reply: sidecar.HarnessDisclosureAcknowledgment},
			{question: attach3Install, reply: "y"},
		}, "install", userFlClaude, "--gateway")
		profile := readAttach3State(t, world)
		if changed := profile.changed(t, world, plain.home); !slices.Equal(changed, []string{".claude/ur-settings.json"}) {
			t.Fatalf("the gateway's profile changed %v", changed)
		}
		overlay := filepath.Join(laptop.cli.home, ".claude", "ur-settings.json")
		if profile.seal.Gateway == nil || profile.seal.ConfigSha256 == plain.seal.ConfigSha256 ||
			!slices.ContainsFunc(profile.seal.Files, func(file *mcp.HarnessSealFile) bool { return file.Path == overlay }) {
			t.Fatalf("the gateway's profile is sealed as %+v", profile.seal)
		}
		env := readAttach3Env(t, world, ".claude/ur-settings.json")
		if env[attachFallbackSetting] != "1" || !strings.HasPrefix(env["ANTHROPIC_BASE_URL"], "http://127.0.0.1:") || env["ANTHROPIC_DEFAULT_OPUS_MODEL"] != cacheStackMarkedModel {
			t.Fatalf("the gateway's profile holds %v", env)
		}
		requireAttach3Seals(t, ctx, world, overlay)

		version := requireAttach3Resend(t, ctx, world)
		charged := world.callCount()

		// 2. The gateway as Claude Code's default, whatever starts it.
		world.converse(t, ctx, []userFlAnswer{{question: attach3Install, reply: "y"}}, "install", userFlClaude, "--gateway", "--default")
		chosen := readAttach3State(t, world)
		world.requireOwnModel(t, userFlClaude, false)
		if replaced := readAttach3Env(t, world, ".claude/settings.json"); replaced[attachFallbackSetting] != "1" || replaced["ANTHROPIC_BASE_URL"] != env["ANTHROPIC_BASE_URL"] || replaced["EDITOR"] != "vi" {
			t.Fatalf("the default install left Claude Code's settings with %v", replaced)
		}
		if chosen.seal.Gateway == nil || chosen.seal.ConfigSha256 == profile.seal.ConfigSha256 || chosen.seal.ConfigSha256 == plain.seal.ConfigSha256 {
			t.Fatalf("the default install is sealed as %+v", chosen.seal)
		}
		world.converseThroughGateway(t, ctx, userFlClaude, "dana-claude-default", "Fix the menu.", userFlClaude)

		// The gateway alone goes, with one question. What Dana had before it is back to the byte, seal included.
		token, err := laptop.cli.command(ctx, laptop.cli.executable, "gateway", "token", "--harness", userFlClaude).Output()
		if err != nil {
			t.Fatalf("read a token of Claude Code's grant: %v", err)
		}
		port := laptop.cli.status(t, ctx).Listener.Port
		removed := world.converse(t, ctx, []userFlAnswer{{question: attach3Gateway, reply: "y"}}, "uninstall", userFlClaude, "--gateway")
		left := readAttach3State(t, world)
		if changed := left.changed(t, world, plain.home); len(changed) != 0 {
			t.Fatalf("taking the gateway out left %v other than the plain install had them", changed)
		}
		if left.seal.Gateway != nil || left.seal.ConfigSha256 != plain.seal.ConfigSha256 || !strings.Contains(removed, attach3Sealed+plain.seal.ConfigSha256) {
			t.Fatalf("taking the gateway out left the seal %+v, want the plain install's %s:\n%s", left.seal, plain.seal.ConfigSha256, removed)
		}
		// one question and no more: mail is a setting of its own (QD-1658)
		if !strings.Contains(removed, "revoked    grant ") || strings.Count(removed, "[y/N]") != 1 {
			t.Fatalf("the uninstall says:\n%s", removed)
		}
		world.closing.Screens().Says("laptop", "ur uninstall claude --gateway", "revoked    grant ", attach3Sealed+plain.seal.ConfigSha256)
		if after := laptop.cli.status(t, ctx); after.Listener.Serving || len(after.Grants.Grants) != 0 {
			t.Fatalf("taking the gateway out left %+v", after)
		}
		if status, err := inst7GatewayModels(ctx, port, string(token)); err == nil && status == http.StatusOK {
			t.Fatal("the gateway that Dana took out still takes the revoked grant's token")
		}

		// ur is still in Claude Code. A session on Dana's own plan is recorded and reads what the streamed one wrote.
		calls, vendor := world.callCount(), laptop.vendor.count()
		session := laptop.open(t, ctx, userFlClaude, "dana-claude-plain", userFlClaude)
		session.prompt(t, "What does the note say?")
		var read struct {
			Data struct {
				Content string `json:"content"`
				Version uint64 `json:"version"`
			} `json:"data"`
		}
		session.toolAnswer(t, &userFlToolCall{name: "evs_read", args: map[string]any{"repo": world.vaultId.String(), "path": attach3Path}}, &read)
		if !strings.Contains(read.Data.Content, attach3Content) || read.Data.Version != version {
			t.Fatalf("Claude Code reads the note as %+v", read.Data)
		}
		session.finish(t)
		session.close(t)
		if world.callCount() != calls || laptop.vendor.count()-vendor != session.asks {
			t.Fatalf("on Dana's own plan the provider took %d calls and the vendor %d of %d", world.callCount()-calls, laptop.vendor.count()-vendor, session.asks)
		}
		runs := world.runs(t, ctx)
		if runs["dana-claude-plain"] == nil || runs[attach3Session] == nil || runs["dana-claude-default"] == nil {
			t.Fatalf("Dana's vault holds the sessions %v", slices.Sorted(maps.Keys(runs)))
		}
		for id, taint := range inst7Taints(t, ctx, laptop.runs) {
			if strings.HasPrefix(taint, "true") {
				t.Errorf("the installs and the uninstall tainted the run %s: %s", id, taint)
			}
		}
		// installing again finds the install whole, so it asks nothing, about mail neither, and changes nothing
		repeated := world.converse(t, ctx, nil, "install", userFlClaude)
		if strings.Contains(repeated, "[y/N]") || !strings.Contains(repeated, "claude: ur's entries are installed as they are: nothing to change") {
			t.Fatalf("installing again says:\n%s", repeated)
		}
		again := readAttach3State(t, world)
		if changed := again.changed(t, world, plain.home); len(changed) != 0 || again.seal.ConfigSha256 != plain.seal.ConfigSha256 {
			t.Fatalf("installing again changed %v and sealed %s, want %s", changed, again.seal.ConfigSha256, plain.seal.ConfigSha256)
		}

		// All of it goes, but the skill Dana made her own.
		skills, err := filepath.Glob(filepath.Join(laptop.cli.home, ".claude", "skills", "*", "SKILL.md"))
		if err != nil || len(skills) < 2 {
			t.Fatalf("Claude Code's install left the skills %v: %v", skills, err)
		}
		edited := skills[0]
		content, err := os.ReadFile(edited)
		if err != nil {
			t.Fatal(err)
		}
		content = append(content, attach3Changed...)
		if err := os.WriteFile(edited, content, 0o600); err != nil {
			t.Fatal(err)
		}
		output := world.converse(t, ctx, []userFlAnswer{{question: inst7RemoveAll, reply: "y"}}, "uninstall", userFlClaude)
		if !strings.Contains(output, "kept: changed since ur wrote it") || !strings.Contains(output, edited) {
			t.Fatalf("the uninstall does not name the skill it keeps:\n%s", output)
		}
		world.closing.Screens().Says("laptop", "ur uninstall claude", "kept: changed since ur wrote it", edited)
		world.requireHome(t, "ur uninstall claude", edited)
		if kept, err := os.ReadFile(edited); err != nil || string(kept) != string(content) {
			t.Fatalf("Dana's skill reads %q: %v", kept, err)
		}
		if seals := world.seals(t); len(seals) != 0 {
			t.Fatalf("the uninstall left %v sealed", seals)
		}
		world.requireChargedAfter(t, ctx, charged)
	})
}

// One byte of the streaming setting is enough to break the seal, and then ur claude starts nothing. Put back, the
// profile is as it was sealed.
func requireAttach3Seals(t testing.TB, ctx context.Context, world *inst7Gateway, overlay string) {
	t.Helper()
	sealed, err := os.ReadFile(overlay)
	if err != nil {
		t.Fatal(err)
	}
	altered := strings.Replace(string(sealed), `"`+attachFallbackSetting+`": "1"`, `"`+attachFallbackSetting+`": "0"`, 1)
	if altered == string(sealed) {
		t.Fatalf("the profile does not name the streaming setting as Claude Code reads it:\n%s", sealed)
	}
	if err := os.WriteFile(overlay, []byte(altered), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := world.laptop.cli.command(ctx, world.laptop.cli.executable, "claude").CombinedOutput()
	if err == nil || !strings.Contains(string(output), "so nothing was started") {
		t.Fatalf("ur claude over a changed streaming setting: %v\n%s", err, output)
	}
	if err := os.WriteFile(overlay, sealed, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Dana asks Claude Code to keep a note. The answer's stream breaks after its first words, and Claude Code sends the
// same bytes again. The provider served one call for both, streamed, and the note was written once, at the version
// answered.
func requireAttach3Resend(t testing.TB, ctx context.Context, world *inst7Gateway) uint64 {
	t.Helper()
	const callId = "toolu_attach3_note"
	arguments, err := json.Marshal(map[string]any{"repo": world.vaultId.String(), "path": attach3Path, "content": attach3Content, "base_version": 0})
	if err != nil {
		t.Fatal(err)
	}
	stall := computetest.NewScriptedStall(1)
	defer stall.Release()
	first, second := "I will write ", "that down."
	world.provider.Script(
		// the turn after the tool, which its request alone holds
		&computetest.FakeInferenceTurn{Match: callId, Deltas: []string{attach3Closing}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 6}},
		&computetest.FakeInferenceTurn{Match: world.question, Deltas: []string{first, second}, Stall: stall, Usage: &computetest.FakeInferenceUsage{OutputTokens: 9},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: callId, Name: "mcp__ur__evs_write", Arguments: string(arguments)}}})

	vendor := world.laptop.vendor.count()
	session := world.laptop.open(t, ctx, userFlClaude, attach3Session, "ur", "claude")
	if begun := session.call(t, &userFlHarnessCall{Op: "stream", Text: "Keep a note about the header. " + world.question}); begun.Answer != first {
		t.Fatalf("Claude Code read %q before the stream broke", begun.Answer)
	}
	if resent := session.call(t, &userFlHarnessCall{Op: "resume"}); resent.Answer != first || resent.Output != "" {
		t.Fatalf("Claude Code resumed with %q, and asked without a stream for %q", resent.Answer, resent.Output)
	}
	if served := world.provider.Calls(); len(served) != 1 || served[0].State != computetest.FakeInferenceCallInProgress {
		t.Fatalf("the resend reached the provider as %d calls", len(served))
	}
	stall.Release()
	ended := session.call(t, &userFlHarnessCall{Op: "rest"})
	if ended.Answer != attach3Closing {
		t.Fatalf("the turn ended with %q", ended.Answer)
	}
	var wrote struct {
		IsError           bool `json:"isError"`
		StructuredContent struct {
			Data struct {
				Status  string `json:"status"`
				Version uint64 `json:"version"`
			} `json:"data"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(ended.Result, &wrote); err != nil || wrote.IsError || wrote.StructuredContent.Data.Status != "written" || wrote.StructuredContent.Data.Version == 0 {
		t.Fatalf("the note's write answered %s: %v", ended.Result, err)
	}
	session.finish(t)
	session.close(t)

	// One call for the broken stream and its resend, one for the turn after the tool. No request went without a stream.
	served := world.provider.Calls()
	if len(served) != 2 || world.callCount() != 2 || world.laptop.vendor.count() != vendor || world.provider.Remaining() != 0 {
		t.Fatalf("the provider served %d calls of %d, the vendor %d, and %d turns are left", len(served), world.callCount(), world.laptop.vendor.count()-vendor, world.provider.Remaining())
	}
	for _, call := range served {
		if !call.Stream || call.State != computetest.FakeInferenceCallFinished || len(call.Receipts) != 1 {
			t.Errorf("the provider served a call streamed %t, %s, with %d receipts", call.Stream, call.State, len(call.Receipts))
		}
	}
	if seen := strings.Count(string(served[1].Body), callId); seen != 2 {
		t.Errorf("the turn after the tool names its call %d times, want the call and its one result", seen)
	}

	// One effect, and one entry of each call in the session's own run.
	var held strings.Builder
	version, vault := wrote.StructuredContent.Data.Version, world.phone.device.Sidecar().EvsClient().Repo(world.vaultId)
	info, err := vault.ReadHead(ctx, &sidecar.EvsReadArgs{Path: attach3Path, Fresh: true}, &held)
	if err != nil || info.Version != version || held.String() != attach3Content {
		t.Fatalf("the phone reads the note as %q at version %+v: %v", held.String(), info, err)
	}
	// a new path's first version is the vault's next one, so that it is the only one says it was written once
	if history, err := vault.History(ctx, &sidecar.EvsReadArgs{Path: attach3Path, Fresh: true}); err != nil || len(history.Versions) != 1 || history.Versions[0].Version != version {
		t.Fatalf("the phone reads the note's versions %+v: %v", history, err)
	}
	// one for the broken stream with its resend, one for the turn after the tool
	world.closing.Effects().Did(inst7CallEffect, inst7CallKey(attach3Session, 0))
	world.closing.Effects().Did(inst7CallEffect, inst7CallKey(attach3Session, 1))
	world.closing.Screens().Showed("laptop", "the answer after the broken stream", ended.Answer)
	world.closing.Screens().Says("laptop", "the answer after the broken stream", attach3Closing)
	run := world.runs(t, ctx)[attach3Session]
	if run == nil || len(run.Calls) != 2 {
		t.Fatalf("the session's run holds %+v", run)
	}
	for _, call := range run.Calls {
		if call.Body.GetModel() != cacheStackMarkedModel || call.Body.GetRoute() != sidecar.RecordModelCallRouteDirect {
			t.Errorf("the run records a call to %s by %s", call.Body.GetModel(), call.Body.GetRoute())
		}
	}
	world.showCalls(t, ctx, attach3Session, run)
	world.requireCharged(t, ctx)
	return version
}
