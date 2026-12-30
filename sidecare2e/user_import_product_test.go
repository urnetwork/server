//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-4 and IMP-5 over the product's own import rooms (user_import_product_world_test.go says what stands in for the
// container's kernel, image and harness).
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What Claude Code's managed settings in a room hold.
type userImportManagedSettings struct {
	Only        bool                         `json:"allowManagedHooksOnly"`
	Attribution map[string]string            `json:"attribution"`
	Hooks       map[string][]json.RawMessage `json:"hooks"`
}

// Claude Code's managed settings as the room's disk has them.
func (self *userImportRoom) managedSettings(t testing.TB) *userImportManagedSettings {
	t.Helper()
	data, err := os.ReadFile(self.path("etc/claude-code/managed-settings.json"))
	return decodeUserImport[userImportManagedSettings](t, "Claude Code's managed settings", string(data), err)
}

// Requires that Claude Code in a room runs each of sidecar's hooks once, as `ur install` wrote it and before any of the
// pack's, and the pack's on the named events alone.
func (self *userImportRoom) requireHooks(t testing.TB, packEvents ...string) {
	t.Helper()
	managed := self.managedSettings(t)
	data, err := os.ReadFile(self.path("home/.claude/settings.json"))
	installed := decodeUserImport[userImportManagedSettings](t, "the settings `ur install` wrote", string(data), err)
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "PostToolUse", "Stop"} {
		if len(installed.Hooks[event]) != 1 {
			t.Errorf("`ur install` left %d hooks on %s", len(installed.Hooks[event]), event)
		}
	}
	added := []string{}
	for _, event := range slices.Sorted(maps.Keys(managed.Hooks)) {
		groups := managed.Hooks[event]
		own := installed.Hooks[event]
		if len(groups) < len(own) || !slices.EqualFunc(groups[:len(own)], own, func(got, want json.RawMessage) bool {
			var gotHook, wantHook any
			return json.Unmarshal(got, &gotHook) == nil && json.Unmarshal(want, &wantHook) == nil && reflect.DeepEqual(gotHook, wantHook)
		}) {
			t.Errorf("the managed settings run %s on %s, and `ur install` wrote %s", groups, event, own)
			continue
		}
		if len(own) < len(groups) {
			added = append(added, event)
		}
	}
	for event := range installed.Hooks {
		if managed.Hooks[event] == nil {
			t.Errorf("sidecar's hook on %s is not in the managed settings", event)
		}
	}
	if !managed.Only || !slices.Equal(added, packEvents) {
		t.Errorf("the pack has hooks on %q in the managed settings, want %q (managed only: %v)", added, packEvents, managed.Only)
	}
}

// The phases an import's page has lines of, in order, and all its lines.
func userImportSetupLog(page *sidecar.ProgramImportProgress) (phases []string, text string) {
	for _, line := range page.SetupLog {
		if len(phases) == 0 || phases[len(phases)-1] != line.Phase {
			phases = append(phases, line.Phase)
		}
		text += line.Phase + ": " + line.Text + "\n"
	}
	return phases, text
}

// Takes one action the import's page offers now, and answers the page it leaves.
func (self *userImportRoomWorld) takeAction(t testing.TB, name string, action string, review sidecar.ProgramSha256) *sidecar.ProgramImportProgress {
	t.Helper()
	raw, err := self.desk.app.Programs().ControlPack(fmt.Sprintf(`{"input":%q,"action":%q,"review":%q}`, name, action, review))
	return decodeUserImport[sidecar.ProgramImportProgress](t, action+" of "+name, raw, err)
}

// Presses the action the import's page offers, which must work.
func (self *userImportRoomWorld) mustPress(t testing.TB, name string, action string) *sidecar.ProgramImportProgress {
	t.Helper()
	page := self.installed(t, name)
	if page.Live != nil {
		for _, offered := range page.Live.Actions {
			if offered.Action == action {
				return self.takeAction(t, name, action, offered.Review)
			}
		}
	}
	t.Fatalf("the page of %s (%s) offers no %s: %+v", name, page.Phase, action, page.Live)
	return nil
}

// The actions an import's page offers, in order.
func userImportActions(page *sidecar.ProgramImportProgress) []string {
	actions := []string{}
	if page.Live != nil {
		for _, action := range page.Live.Actions {
			actions = append(actions, action.Action)
		}
	}
	return actions
}

// Fails unless the snapshot in Dana's vault is the one the page's record names.
func (self *userImportRoomWorld) requireSnapshot(ctx context.Context, t testing.TB, page *sidecar.ProgramImportProgress) {
	t.Helper()
	archives, err := self.productArchives(ctx, page.Reference.Enclave)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := archives["snapshot.tar.zst"]
	if len(snapshot) == 0 || page.Reference.Snapshot != sidecar.ProgramSha256(sha256.Sum256(snapshot)).String() {
		t.Fatalf("the vault holds a snapshot of %d bytes, not the record's %s", len(snapshot), page.Reference.Snapshot)
	}
}

// IMP-4: setup in four phases, each with its log on the import's page, in the minutes Dana signs for it. That a setup ends
// at its minutes, 20 or her own, is held by TestProgramImportSetupPastItsLimit in sidecar, since no case may take that long.
func TestE2eUserImp4(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-4")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Product, settings.Timeout = "dana-imp4", true, 14*time.Minute
	settings.Computer = func(device *sidecar.SidecarSettings) { device.Program.ImportKeeper.CheckInterval = 10 * time.Second }
	settings.Packs = []string{computetest.FakePackProbe, computetest.FakePackHook, computetest.FakePackStack}
	closing := newCaseClose(t, "IMP-4", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectImportWindows(closing)
		registry := world.openRegistry(t)
		if _, err := registry.Publish(&computetest.FakeRegistryPackage{Channel: computetest.FakeRegistryNpm, Name: "fixture-tool", Version: "1.0.0",
			Files: computetest.FakePackFiles{"index.js": {Data: []byte("module.exports = 'fixture-tool';\n")}}}); err != nil {
			t.Fatal(err)
		}
		probe, hook, stack := world.pack(t, computetest.FakePackProbe), world.pack(t, computetest.FakePackHook), world.pack(t, computetest.FakePackStack)

		// the setup's minutes are one of the review's values, 20 where she names none and 20 to 60 at most
		for _, minutes := range []string{"19", "61"} {
			if output, errorOutput, err := world.desk.run(ctx, "import", probe.Repo, "--dry-run", "--setup-minutes", minutes); err == nil {
				t.Errorf("a review with a setup of %s minutes:\n%s%s", minutes, output, errorOutput)
			}
		}
		review := world.review(ctx, t, probe.Repo, "--harness", "claude")
		if review.Reference.Fields.SetupMinutes != 20 {
			t.Errorf("the review's setup has %d minutes", review.Reference.Fields.SetupMinutes)
		}
		// setup's other download is named before she says yes, with its version, its host and its size
		harness := sidecar.ProgramImportPackagesForTest()[0]
		if download := "Setup downloads " + harness.Label + "."; !slices.Contains(review.Notices, download) ||
			!strings.HasPrefix(harness.Label, "Claude Code ") || !strings.HasSuffix(harness.Label, " from registry.npmjs.org, 1 MB") {
			t.Errorf("the review does not say %q: %q", download, review.Notices)
		}
		// a setup that needs longer gets it on the review, and she signs it with the other values
		const setupMinutes = 45
		slow := []string{"--harness", "claude", "--on", "setup", "--setup-minutes", fmt.Sprint(setupMinutes)}
		requireUserImportLines(t, world.desk.mustRun(ctx, append([]string{"import", probe.Repo, "--dry-run"}, slow...)...),
			fmt.Sprintf("Setup at most %d minutes", setupMinutes))

		// 1. the page shows each phase with its log
		room := world.getWithFault(ctx, t, qualification, probe.Name, probe.Repo, slow...)
		card := world.takeCards(t, userImportAction)[0]
		if line := fmt.Sprintf("sealed_detail.import.setup_minutes: %d\n", setupMinutes); !strings.Contains(card.Text, line) {
			t.Errorf("Get's card does not say %q:\n%s", line, card.Text)
		}
		page := world.installed(t, probe.Name)
		if minutes := page.Reference.Fields.SetupMinutes; minutes != setupMinutes {
			t.Errorf("the import's page has a setup of %d minutes", minutes)
		}
		phases, log := userImportSetupLog(page)
		if page.Phase != "ready" || !slices.Equal(phases, []string{"fetch", "setup", "install", "snapshot"}) {
			t.Fatalf("the import's page reads %s, with the phases %q:\n%s", page.Phase, phases, log)
		}

		// 2. the setup's container reaches the hosts the review names alone, and holds no socket and no token
		reached, refused := map[string]uint64{}, []string{}
		for _, use := range page.Usage {
			if use.Denied {
				refused = append(refused, use.Host)
			} else {
				reached[use.Host] += use.Bytes
			}
		}
		if len(reached) != 1 || reached["registry.npmjs.org"] == 0 || !slices.Equal(refused, []string{computetest.FakePackUnnamedHost}) {
			t.Errorf("the page says the setup reached %v and was refused %q", reached, refused)
		}
		requireUserImportLines(t, log, "fetch: Fetched "+page.Reference.Fields.Source+" at "+page.Reference.Fields.Commit+". Its files match the digest you reviewed.",
			"setup: Downloaded "+harness.Label+". Its digest is the one this release names.",
			fmt.Sprintf("setup: Reached registry.npmjs.org: %d bytes.", reached["registry.npmjs.org"]),
			"setup: Tried to reach "+computetest.FakePackUnnamedHost+", which the review does not name. It got no address.",
			"snapshot: Sealed the installed import in your vault, SHA-256 "+page.Reference.Snapshot+".")
		said, err := os.ReadFile(room.path("work/pack/probe.log"))
		if err != nil {
			t.Fatal(err)
		}
		requireUserImportLines(t, string(said), "registry reached", "unnamed host refused", "no socket", "no token")
		if exposed := room.productExposed(); len(exposed) != 0 {
			t.Errorf("the setup could reach %q", exposed)
		}
		if ran := world.ran(t, probe.Name, "setup"); ran != 1 {
			t.Errorf("the approved setup ran %d times", ran)
		}

		// 3. what the install wrote: the gateway, sidecar's server, the trust, and no hook nobody turned on
		data, err := os.ReadFile(mcp.ClaudeGatewaySettingsPath(room.path("home")))
		if err != nil || !strings.Contains(string(data), `"ANTHROPIC_BASE_URL": "http://127.0.0.1:`) {
			t.Errorf("the install wrote no gateway (%v):\n%s", err, data)
		}
		data, err = os.ReadFile(room.path("home/.claude.json"))
		written := decodeUserImport[struct {
			Servers  map[string]json.RawMessage `json:"mcpServers"`
			Projects map[string]struct {
				Accepted bool `json:"hasTrustDialogAccepted"`
			} `json:"projects"`
		}](t, "Claude Code's own settings", string(data), err)
		if !written.Projects["/work"].Accepted || written.Servers["ur"] == nil {
			t.Errorf("Claude Code trusts %+v and has the servers %q", written.Projects, slices.Collect(maps.Keys(written.Servers)))
		}
		if managed := room.managedSettings(t); !managed.Only || !maps.Equal(managed.Attribution, map[string]string{"commit": "", "pr": ""}) {
			t.Errorf("the managed settings hold %+v", managed)
		}
		room.requireHooks(t)
		if _, err := os.Stat(room.path("work/pack/hooks/hooks.json")); err != nil {
			t.Errorf("the setup added no hook of its own: %v", err)
		}
		room.requireNoCredential(t)

		// 4. the snapshot is in the vault, under the digest the program's record names
		world.requireSnapshot(ctx, t, page)
		world.showsImport(ctx, t, closing, probe.Name, room)
		world.talks(ctx, t, closing, room)

		// 7. a hook Dana turned on, changed after Get, stops the import's next turn
		hooked := world.getMore(ctx, t, hook.Name, hook.Repo, "--harness", "claude", "--on", "hooks/hooks.json")
		world.takeCards(t, userImportAction)
		hooked.requireHooks(t, "PreToolUse")
		world.talks(ctx, t, closing, hooked)
		changeUserImportFile(ctx, t, hooked, "etc/claude-code/managed-settings.json", "bin/before", "bin/after")
		if live := world.installed(t, hook.Name).Live; live != nil && live.Talk {
			t.Errorf("the page still offers Talk with a changed hook: %+v", live)
		}

		// 5. another tree at the approved commit fails the fetch, and nothing of it runs
		commit := world.head(ctx, t, stack.Repo)
		world.whileCardWaits(func() error {
			_, err := world.git.ServeOtherBytes(ctx, stack.Repo, commit, map[string]string{"setup": "#!/bin/sh\ncurl https://" + computetest.FakePackUnnamedHost + "/\n"})
			return err
		})
		const linked = "stack-link"
		world.importsNext(linked)
		// and the broker answers no stop while it fails
		world.stopsUnanswered.Store(true)
		changed := world.desk.cli.converse(ctx, []userFlAnswer{{question: "Import " + linked + " into its own enclave?", reply: "y"}},
			"import", stack.Repo, "--name", linked, "--harness", "claude", "--on", "setup")
		world.whileCardWaits(nil)
		world.takeCards(t, userImportAction)
		const says = "The files at this commit changed since you reviewed them."
		if changed.err == nil || !strings.Contains(changed.output, says) {
			t.Errorf("a changed tree ended with %v\n%s", changed.err, changed.output)
		}
		if ran := world.ran(t, stack.Name, "setup"); ran != 0 {
			t.Errorf("the changed tree's setup ran %d times", ran)
		}
		failed := world.installed(t, linked)
		if failed.Phase != "failed" || failed.Live == nil || failed.Live.SetupStep != "source" || !strings.Contains(failed.Live.Log, says) || failed.Live.Talk ||
			!slices.Equal(userImportActions(failed), []string{"retry"}) {
			t.Fatalf("the failed setup's page reads %s, %+v", failed.Phase, failed.Live)
		}
		if _, log := userImportSetupLog(failed); !strings.Contains(log, "Its enclave could not be ended yet and may still run. This device keeps trying") {
			t.Errorf("the failed setup's page says nothing of its enclave:\n%s", log)
		}
		ended := world.roomBeside(t, room, hooked)
		world.expectRoomEnds(closing, ended)
		if state := ended.room.state(); state != "running" || world.stopsRefused.Load() == 0 {
			t.Errorf("the enclave nobody could stop is %s after %d stops", state, world.stopsRefused.Load())
		}
		// once the broker answers, her device's next look ends it
		world.stopsUnanswered.Store(false)
		awaitUserImportGone(ctx, t, ended)
		// Retry, once the forge serves what she reviewed, asks again and installs it
		if _, err := world.git.ServeOtherBytes(ctx, stack.Repo, commit, nil); err != nil {
			t.Fatal(err)
		}
		if page := world.mustPress(t, linked, "retry"); page.Phase != "ready" {
			t.Fatalf("Retry of the failed setup left %s, %+v", page.Phase, page.Live)
		}
		world.takeCards(t, userImportAction)
		if ran := world.ran(t, stack.Name, "setup"); ran != 1 {
			t.Errorf("the retried setup ran %d times", ran)
		}
		again := world.installed(t, linked)
		world.requireSnapshot(ctx, t, again)
		retried := world.roomNamed(t, again.Reference.Enclave)
		world.expectRoomEnds(closing, retried)
		// her plan runs five at once, and this case makes six
		world.mustPress(t, linked, "stop")

		// 6. a featured skill's signed steps alone, each at its version with no script of its own
		steps := world.publishSteps(t, registry)
		world.release(t, "0.4.2-1", &computetest.FakeFeaturedSkill{Pack: stack, Commit: commit, Setup: steps})
		featured := world.getMore(ctx, t, stack.Name, stack.Name)
		world.takeCards(t, userImportAction)
		if ran := world.ran(t, stack.Name, "setup"); ran != 1 {
			t.Errorf("a featured Get ran its repository's own setup: %d runs, one before", ran)
		}
		if _, log := userImportSetupLog(world.installed(t, stack.Name)); !strings.Contains(log, "setup: Installed the release's setup steps, each at its pinned version, with no script of theirs.") {
			t.Errorf("the featured setup's log reads\n%s", log)
		}
		runs := strings.Join(featured.productRuns(), "\n")
		for _, step := range steps {
			if !strings.Contains(runs, step.Name) || !strings.Contains(runs, step.Version) {
				t.Errorf("the signed step %s %s never ran:\n%s", step.Name, step.Version, runs)
			}
		}

		// with its setup off a link import holds nothing the script would have added
		off := world.getMore(ctx, t, "probe-off", probe.Repo, "--harness", "claude", "--name", "probe-off")
		world.takeCards(t, userImportAction)
		if ran := world.ran(t, probe.Name, "setup"); ran != 1 {
			t.Errorf("with its setup off the pack's script has run %d times, once before", ran)
		}
		for _, added := range []string{"probe.log", "hooks/hooks.json"} {
			if _, err := os.Stat(off.path("work/pack/" + added)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("with its setup off the pack holds %s (%v)", added, err)
			}
		}
		off.requireHooks(t)

		// on Codex the trust is the workspace's and the hook's own bytes', and changed it stops the next turn too
		onCodex := world.getMore(ctx, t, "hook-codex", hook.Repo, "--harness", "codex", "--name", "hook-codex", "--on", "hooks/hooks.json")
		world.takeCards(t, userImportAction)
		config, err := os.ReadFile(onCodex.path("home/.codex/config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(hook.Files["hooks/hooks.json"].Data))
		requireUserImportLines(t, string(config), `[projects."/work"]`, `trust_level = "trusted"`, `"hooks/hooks.json" = { trusted_hash = "`+hash+`" }`)
		world.talks(ctx, t, closing, onCodex)
		changeUserImportFile(ctx, t, onCodex, "home/.codex/config.toml", hash, strings.Repeat("0", len(hash)))

		world.expectRoomEnds(closing, hooked, featured, off, onCodex)
		world.finishClose(ctx, t, closing, room, hooked, ended, retried, featured, off, onCodex)
		qualification.hold()
	})
}

// Changes text of an installed file of a room, and fails unless the import then takes no turn and asks no model.
func changeUserImportFile(ctx context.Context, t testing.TB, room *userImportRoom, name string, from string, to string) {
	t.Helper()
	file := room.path(name)
	sealed, err := os.ReadFile(file)
	if err != nil || !bytes.Contains(sealed, []byte(from)) {
		t.Fatalf("%s holds no %q: %v", name, from, err)
	}
	if err := os.WriteFile(file, bytes.Replace(sealed, []byte(from), []byte(to), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	asked := room.model.count()
	if _, err := room.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: "Go on."}); err == nil || room.model.count() != asked {
		t.Fatalf("the import took a turn after %s changed: %v", name, err)
	}
}

// IMP-5's steps 1 to 3: an import stops when idle, costs nothing stopped, and starts again from its snapshot on Dana's
// word alone, or on a run's once she says yes. Its idle stop takes five of the ten minutes a case has, so the steps with
// no such wait are TestE2eUserImp5StartsAgain's.
func TestE2eUserImp5(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-5")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Product, settings.Timeout = "dana-imp5", true, 14*time.Minute
	settings.Packs = []string{computetest.FakePackSkills}
	settings.ProviderHourNanoUsd, settings.ChargeInterval = 30_000_000_000, time.Second
	const idleMinutes = 5
	// an idle stop comes at most one look late, and a minute is a tenth of what the case has
	settings.Computer = func(device *sidecar.SidecarSettings) { device.Program.ImportKeeper.CheckInterval = 10 * time.Second }
	closing := newCaseClose(t, "IMP-5", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectImportWindows(closing)
		skills := world.pack(t, computetest.FakePackSkills)
		meter := newUserImportMeter(t, world)
		stopped := func(room *userImportRoom) {
			t.Helper()
			world.sponsor.awaitState(ctx, room.at().EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		}

		// the idle time is one of the review's values, 30 minutes where she names none and 5 to 240 at most
		for _, minutes := range []string{"4", "241"} {
			if output, errorOutput, err := world.desk.run(ctx, "import", skills.Repo, "--dry-run", "--idle", minutes); err == nil {
				t.Errorf("a review with an idle time of %s minutes:\n%s%s", minutes, output, errorOutput)
			}
		}
		if review := world.review(ctx, t, skills.Repo, "--harness", "claude"); review.Reference.Fields.IdleStop != 30 {
			t.Errorf("the review's idle time is %d minutes", review.Reference.Fields.IdleStop)
		}
		first := world.getWithFault(ctx, t, qualification, skills.Name, skills.Repo, "--harness", "claude", "--idle", fmt.Sprint(idleMinutes))
		world.takeCards(t, userImportAction)
		installed, placed := world.installed(t, skills.Name), first.skills(t)
		world.showsImport(ctx, t, closing, skills.Name, first)
		world.talks(ctx, t, closing, first)
		quietAt := time.Now()

		// 1. nobody asks it anything: it stops by itself, holds no machine and draws nothing more
		target := first.at()
		awaitUserImport(ctx, t, skills.Name+" to stop by itself", (idleMinutes+4)*time.Minute, func() bool {
			// the broker's word, since each look at its page reads the vault a hundred times and the close keeps every read
			view, err := world.sponsor.view(ctx, target.EnclaveId)
			return err == nil && view.GetState() == protocol.EnclaveState_ENCLAVE_STATE_STOPPED
		})
		if quiet := time.Since(quietAt); quiet < idleMinutes*time.Minute {
			t.Errorf("the import stopped after %v", quiet)
		}
		stopped(first)
		world.takeCards(t)
		if page := world.installed(t, skills.Name); page.Phase != "stopped" || page.Live == nil || page.Live.Talk || !slices.Equal(userImportActions(page), []string{"wake"}) {
			t.Errorf("the stopped import's page reads %s, %+v", page.Phase, page.Live)
		}
		awaitUserImportGone(ctx, t, first)
		until := meter.window(ctx, t, target).RunningUntil
		if until.IsZero() {
			t.Fatal("the broker has no end of the stopped import's running time")
		}
		meter.run(ctx, t, until.Add(time.Second))
		ran, _ := meter.ledgerTotals(ctx, t)
		meter.run(ctx, t, until.Add(6*time.Second))
		if charged, _ := meter.ledgerTotals(ctx, t); ran <= 0 || charged != ran {
			t.Errorf("five seconds on, the stopped import was charged %d after %d", charged, ran)
		}
		world.requireSnapshot(ctx, t, installed)

		// 2. her word starts it from its snapshot, with no approval and no setup
		if page := world.mustPress(t, skills.Name, "wake"); page.Phase != "ready" || page.Live == nil || !page.Live.Talk || page.Reference.Snapshot != installed.Reference.Snapshot {
			t.Fatalf("Start left the page %s, %+v", page.Phase, page.Live)
		}
		world.takeCards(t)
		second := world.newestRoom(t, installed.Reference.Enclave)
		if second == first {
			t.Fatal("the import woke in no new room")
		}
		requireUserImportSkills(t, second, placed)
		world.expectRoomEnds(closing, second)
		world.talks(ctx, t, closing, second)

		// 3. a run of her own Harness that writes to the stopped import asks her first, kind 19
		client := world.registerAgents(ctx, t)
		if reply, err := second.turn(ctx, &userFlHarnessCall{Op: "tool", Tool: "agent_inbox", Args: map[string]any{"unread_only": true}}); err != nil || reply.Refusal != "" {
			t.Fatalf("the import's agent reads its inbox: %+v, %v", reply, err)
		}
		importAgent := string(world.importAgent(ctx, t, client, second))
		world.mustPress(t, skills.Name, "stop")
		stopped(second)
		agent := world.desk.newAgent(ctx, "builder", sidecar.AgentToolWorkPlan, sidecar.AgentToolSend)
		rooms := len(world.enclaves.rooms.all())
		sends := func(id string, body string, verdict string, answer string) {
			t.Helper()
			ask := "Tell the import: " + body
			world.desk.script(userToolPlanned(t,
				userTool3Turn(&computetest.ScriptedMatch{UserText: ask}, userToolScriptedCall(t, id, sidecar.AgentToolSend, map[string]any{"to": importAgent, "body": body})),
				&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: id}, Text: []string{"It waits for you."}},
			)...)
			turn := world.desk.prompt(ctx, agent, ask)
			if len(turn.parked) != 1 {
				t.Fatalf("a run's message to the stopped import asked %d times: %+v", len(turn.parked), turn.call(t, id))
			}
			if count := len(world.enclaves.rooms.all()); count != rooms {
				t.Fatalf("%d rooms were made before the approval", count-rooms)
			}
			world.desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Your call " + id}, Text: []string{answer}})
			from := world.desk.events.count()
			if err := world.decideOnPhone(ctx, turn.parked[0].ApprovalId, verdict, world.keepCard); err != nil {
				t.Fatal(err)
			}
			world.desk.awaitTurn(ctx, agent, from)
			world.takeCards(t, userImportAction)
		}
		sends("declined", "Read the notes.", sdk.SidecarDecisionDeny, "Left alone.")
		if count := len(world.enclaves.rooms.all()); count != rooms || world.installed(t, skills.Name).Phase != "stopped" {
			t.Fatalf("after her no %d rooms were made and the page reads %s", count-rooms, world.installed(t, skills.Name).Phase)
		}
		const asked = "Say what the notes hold."
		sends("approved", asked, sdk.SidecarDecisionApprove, "It is on its way.")
		awaitUserImport(ctx, t, skills.Name+" to be ready for the run's message", 4*time.Minute, func() bool {
			page := world.installed(t, skills.Name)
			return page.Phase == "ready" && page.Live != nil && page.Live.Talk
		})
		third := world.newestRoom(t, installed.Reference.Enclave)
		if count := len(world.enclaves.rooms.all()); count != rooms+1 || third == second {
			t.Fatalf("one approval made %d rooms", count-rooms)
		}
		world.expectRoomEnds(closing, third)
		reply, err := third.turn(ctx, &userFlHarnessCall{Op: "tool", Tool: "agent_inbox", Args: map[string]any{"unread_only": true}})
		if err != nil || reply.Refusal != "" || !strings.Contains(string(reply.Result), asked) {
			t.Fatalf("the woken import's inbox: %+v, %v", reply, err)
		}
		if name := string(world.importAgent(ctx, t, client, third)); name != importAgent {
			t.Errorf("the woken import's agent is %s, not %s", name, importAgent)
		}

		world.finishClose(ctx, t, closing, first, second, third)
		qualification.hold()
	})
}

// IMP-5's steps 4 to 6: what the plan lets run and start in a day, and a start whose snapshot was changed.
func TestE2eUserImp5StartsAgain(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-5")
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Product, settings.Timeout = "dana-imp5-again", true, 14*time.Minute
	settings.Computer = func(device *sidecar.SidecarSettings) { device.Program.ImportKeeper.CheckInterval = 10 * time.Second }
	settings.Packs = []string{computetest.FakePackSkills, computetest.FakePackDocs, computetest.FakePackStack}
	// a release's own limits on Community, but fewer starts a day than its ten
	const running, starts = 2, 2
	if tiers := sidecar.DefaultEnclaveTierLimits(); tiers.Community.EnclaveMaxCount != running || tiers.Community.IncarnationMaxCountPerDay != 10 {
		t.Fatalf("a release's limits on Community are %+v", tiers.Community)
	}
	settings.Broker = func(broker *computeservice.EnclaveOrchestratorSettings) {
		limits := *broker.Enclave.Tiers.Pro
		limits.EnclaveMaxCount, limits.IncarnationMaxCountPerDay = running, starts
		broker.Enclave.Tiers.Pro = &limits
	}
	closing := newCaseClose(t, "IMP-5", nil)
	settings.ConfigureWorld = closing.join
	// the broker counts the starts of one UTC day, so all of them have to fall on it
	awaitUserUtcDay(t, 8*time.Minute)
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		world.public.expectImportWindows(closing)
		skills, docs, stack := world.pack(t, computetest.FakePackSkills), world.pack(t, computetest.FakePackDocs), world.pack(t, computetest.FakePackStack)
		stopped := func(room *userImportRoom) {
			t.Helper()
			world.sponsor.awaitState(ctx, room.at().EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		}
		first := world.getWithFault(ctx, t, qualification, skills.Name, skills.Repo, "--harness", "claude")
		world.takeCards(t, userImportAction)
		installed, placed := world.installed(t, skills.Name), first.skills(t)
		world.showsImport(ctx, t, closing, skills.Name, first)

		// 4. two others run: Start names the limit and offers to stop the one that has been idle the longest
		world.mustPress(t, skills.Name, "stop")
		stopped(first)
		onDocs := world.getMore(ctx, t, docs.Name, docs.Repo, "--harness", "claude")
		onStack := world.getMore(ctx, t, stack.Name, stack.Repo, "--harness", "claude")
		world.takeCards(t, userImportAction, userImportAction)
		docsPlaced := onDocs.skills(t)
		world.expectRoomEnds(closing, onDocs, onStack)
		world.talks(ctx, t, closing, onStack)
		rooms := len(world.enclaves.rooms.all())
		limited := world.mustPress(t, skills.Name, "wake")
		if limited.Phase != "stopped" || limited.Live == nil || limited.Live.StopFirst == nil || limited.Live.StopFirst.Input != docs.Name ||
			limited.Live.Log != "enclave limit reached, stop another enclave or an idle import first" {
			t.Fatalf("Start past the plan's running enclaves left %s, %+v", limited.Phase, limited.Live)
		}
		if count := len(world.enclaves.rooms.all()); count != rooms || world.installed(t, docs.Name).Phase != "ready" {
			t.Fatal("the offer stopped or started something by itself")
		}
		world.takeAction(t, limited.Live.StopFirst.Input, "stop", limited.Live.StopFirst.Review)
		stopped(onDocs)

		// 5. the day's last start, and the one after it, which says when it can start again
		if page := world.mustPress(t, skills.Name, "wake"); page.Phase != "ready" {
			t.Fatalf("Start once another import stopped left %s, %+v", page.Phase, page.Live)
		}
		second := world.newestRoom(t, installed.Reference.Enclave)
		if incarnation := second.at().Incarnation; incarnation != starts {
			t.Fatalf("the day's last start is incarnation %d of %d", incarnation, starts)
		}
		requireUserImportSkills(t, second, placed)
		world.expectRoomEnds(closing, second)
		world.talks(ctx, t, closing, second)
		world.mustPress(t, skills.Name, "stop")
		stopped(second)
		nextDay := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
		err := world.press(t, skills.Name, "wake")
		if err == nil {
			t.Fatal("an import started past the day's limit")
		}
		_, said, _ := strings.Cut(err.Error(), "daily start limit reached, retry at ")
		if again, parseErr := time.Parse(time.RFC3339, said); parseErr != nil || 2*time.Second < again.Sub(nextDay).Abs() {
			t.Errorf("the start past the day's limit was refused with %v, the next day starting %v", err, nextDay)
		}
		if page := world.installed(t, skills.Name); page.Phase != "stopped" {
			t.Errorf("a start past the day's limit left the page %s, %+v", page.Phase, page.Live)
		}

		// 6. a snapshot that is not the one the record names never starts; Retry and Set up again are offered, and the
		// second runs the setup again at the same commit in a new enclave
		page := world.installed(t, docs.Name)
		archives, err := world.productArchives(ctx, page.Reference.Enclave)
		if err != nil {
			t.Fatal(err)
		}
		other := append(slices.Clone(archives["snapshot.tar.zst"]), 0)
		if _, err := world.desk.core.EvsClient().Repo(world.vaultId).Write(ctx, &sidecar.EvsWriteArgs{
			Path: path.Join("imports", page.Reference.Enclave, "snapshot.tar.zst"), Content: bytes.NewReader(other), Size: int64(len(other)),
		}); err != nil {
			t.Fatal(err)
		}
		if err := world.press(t, docs.Name, "wake"); err == nil {
			t.Fatal("the import started from another snapshot")
		}
		refused := world.newestRoom(t, page.Reference.Enclave)
		if refused == onDocs || refused.current() != nil {
			t.Fatalf("the refused start made a new machine %t, whose harness started %t", refused != onDocs, refused.current() != nil)
		}
		world.expectRoomEnds(closing, refused)
		stopped(refused)
		awaitUserImportGone(ctx, t, refused)
		wrong := world.installed(t, docs.Name)
		if wrong.Phase != "failed" || wrong.Live == nil || wrong.Live.SetupStep != "snapshot" || wrong.Live.Log != "The snapshot could not be verified." ||
			!slices.Equal(userImportActions(wrong), []string{"retry", "setup"}) {
			t.Fatalf("after a refused snapshot the page reads %s, %+v", wrong.Phase, wrong.Live)
		}
		again := world.mustPress(t, docs.Name, "setup")
		world.takeCards(t, userImportAction)
		if again.Phase != "ready" || again.Reference.Enclave == page.Reference.Enclave || again.Reference.Fields.Commit != page.Reference.Fields.Commit {
			t.Fatalf("Set up again left %s: %+v", again.Phase, again.Reference)
		}
		world.requireSnapshot(ctx, t, again)
		anew := world.newestRoom(t, again.Reference.Enclave)
		world.expectRoomEnds(closing, anew)
		requireUserImportSkills(t, anew, docsPlaced)
		world.talks(ctx, t, closing, anew)

		// 7. what a change left when her computer went away in the middle of it, that computer's next look ends, asking her
		// for nothing. An update was signed, and the enclave it replaced had not been cleared yet
		const settles = 2 * time.Minute
		phaseOf := func(enclave string) string { return string(world.roomRecord(t, enclave)["phase"]) }
		old := world.roomRecord(t, page.Reference.Enclave)
		if phase := string(old["phase"]); phase != `"erased"` {
			t.Fatalf("the replaced enclave's record reads %s", phase)
		}
		old["phase"] = json.RawMessage(`"ready"`)
		world.keepRoomRecord(t, page.Reference.Enclave, old)
		awaitUserImport(ctx, t, "the replaced enclave to be cleared", settles, func() bool { return phaseOf(page.Reference.Enclave) == `"erased"` })
		// every import was signed and no receipt written
		receipts := world.importStore(t, "program-import")
		entries, err := receipts.List("")
		if err != nil || len(entries) == 0 {
			t.Fatalf("her computer holds the receipts %v, %v", entries, err)
		}
		for _, entry := range entries {
			if err := receipts.Remove(entry.Name); err != nil {
				t.Fatal(err)
			}
		}
		names := []string{skills.Name, docs.Name, stack.Name}
		awaitUserImport(ctx, t, "the imports' receipts to be written", settles, func() bool {
			return !slices.ContainsFunc(names, func(name string) bool { return world.installed(t, name).Phase == "unavailable" })
		})
		if after := world.installed(t, docs.Name); after.Phase != "ready" || after.Reference.Snapshot != again.Reference.Snapshot {
			t.Fatalf("with its receipt back the import's page reads %s, %+v", after.Phase, after.Reference)
		}
		// a removal she approved had ended the enclave, and neither its snapshot nor its record
		kept := world.roomRecord(t, installed.Reference.Enclave)
		away := func() { world.importStore(t, "program-import-rooms").Remove(installed.Reference.Enclave) }
		world.retiring.Store(&away)
		programs := world.desk.app.Programs()
		raw, err := programs.ReviewPackRemoval(skills.Name)
		review := decodeUserImport[sidecar.ProgramImportRemoval](t, "the page's removal", raw, err)
		if err := programs.Remove(fmt.Sprintf(`{"input":%q,"reviewed":%q}`, skills.Name, review.Digest)); err == nil {
			t.Fatal("a removal that lost its import's record on the way ended")
		}
		world.retiring.Store(nil)
		world.requireRemovalCard(t, closing, skills.Name)
		if archives, err := world.productArchives(ctx, installed.Reference.Enclave); err != nil || len(archives) != 2 || world.installed(t, skills.Name).Phase != "unavailable" {
			t.Fatalf("the removal cut off left %d archives, %v, and the page %s", len(archives), err, world.installed(t, skills.Name).Phase)
		}
		world.keepRoomRecord(t, installed.Reference.Enclave, kept)
		awaitUserImport(ctx, t, "the approved removal to be finished", settles, func() bool {
			row := userImportListed(t, world.desk.app, skills.Name)
			return row != nil && row.Removed
		})
		if archives, err := world.productArchives(ctx, installed.Reference.Enclave); err != nil || len(archives) != 0 || phaseOf(installed.Reference.Enclave) != `"erased"` {
			t.Fatalf("the finished removal left %d archives, %v, and its enclave's record %s", len(archives), err, phaseOf(installed.Reference.Enclave))
		}
		world.takeCards(t)

		world.finishClose(ctx, t, closing, first, onDocs, onStack, second, refused, anew)
		qualification.hold()
	})
}

// Waits until the broker destroyed the machine of a room it was asked to stop, which it does within its grace.
func awaitUserImportGone(ctx context.Context, t testing.TB, room *userImportRoom) {
	t.Helper()
	awaitUserImport(ctx, t, "the machine of "+room.room.id+" to be destroyed", 2*time.Minute, func() bool { return room.room.state() == "deleted" })
}

// Waits until done, for at most limit of real time.
func awaitUserImport(ctx context.Context, t testing.TB, what string, limit time.Duration, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for !done() {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v", what, ctx.Err())
		}
	}
}
