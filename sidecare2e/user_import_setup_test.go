//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The parts of IMP-1, IMP-3, IMP-4 and IMP-5 from Dana's yes on: the approval, the setup's phases, the export, and an
// import that stops and wakes. They run over the rooms of user_import_room_world_test.go, which stand in for the import
// provider no product code supplies yet, so none of them qualifies its case: the whole cases below name what is missing.
// The reviews before a Get are in user_import_test.go.
package sidecare2e

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const userImportProviderMissing = "Missing in the product: the import provider (sidecar/program_import_provider.go's programImportProvisionSource), " +
	"which only sidecar/program_import_rooms_testhooks.go implements"

// IMP-1: a featured skill's page, the first import's disclosure, then Get in one tap.
func TestE2eUserImp1(t *testing.T) {
	t.Skip("not run: TestE2eUserImp1Featured holds steps 1 and 2 and the disclosure's text; TestE2eUserImp1Page the list at ur.io; TestE2eUserImp1Get holds steps 3 and 4 from the laptop over stand-in rooms. " +
		userImportProviderMissing + ", so no phone can Get; and the setup's log by phase on the import's page")
}

// IMP-3: sharing an import shares a reference, which the receiver checks by its digest.
func TestE2eUserImp3(t *testing.T) {
	t.Skip("not run: TestE2eUserImp3Reference holds steps 2 and 3 and the receiver's review; TestE2eUserImp3Export holds step 4, Sam's own Get over stand-in rooms and that nothing trusts it; " +
		"TestE2eUserImp3Share holds step 1's page and Sam's sign-in there, of a stored import. " + userImportProviderMissing + ", so no import that Dana got herself can be shared; and a link import has no summary, so its share's page shows none")
}

// IMP-4: setup in four phases.
func TestE2eUserImp4(t *testing.T) {
	t.Skip("not run: TestE2eUserImp4Phases holds what the owner's device does of steps 1 to 6 over stand-in rooms. " + userImportProviderMissing +
		": the setup's container with no socket and its network of the setup hosts alone, the container's own egress after Install, the snapshot at imports/<id>/snapshot.tar.zst in the vault, and the log of each phase on the import's page, which keeps not even the hosts that Get's own answer names")
}

// IMP-5: an import stops when idle, costs nothing stopped, and wakes on the person's message.
func TestE2eUserImp5(t *testing.T) {
	t.Skip("not run: over stand-in rooms TestE2eUserImp5Wake holds the stop from the page, the wake by Dana's message and step 6's refusal with Retry, TestE2eUserImp5RunWakes step 3, and TestE2eUserImp5Limits steps 4 and 5 but the offer. " + userImportProviderMissing +
		"; any caller of ProgramImportSession (sidecar/program_import_session.go), whose idle timer is step 1; step 4's offer to stop the oldest idle import; and step 6's Set up again, which no page has")
}

// Gets a featured skill from Dana's laptop: nothing is made while her phone is asked or once she declines, one card
// carries every value and one tap approves it, the notices are read once, and the hosted side learns a room's shape,
// provider and price alone.
func TestE2eUserImp1Get(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs, settings.Timeout = "dana-get", []string{computetest.FakePackStack, computetest.FakePackDocs}, 8*time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		stack, docs := world.pack(t, computetest.FakePackStack), world.pack(t, computetest.FakePackDocs)
		steps := world.publishSteps(t, world.openRegistry(t))
		commit := world.head(ctx, t, stack.Repo)
		world.release(t, "0.4.2-1", &computetest.FakeFeaturedSkill{Pack: stack, Commit: commit, Setup: steps},
			&computetest.FakeFeaturedSkill{Pack: docs, Commit: world.head(ctx, t, docs.Repo)})

		// with no person at a terminal nothing acknowledges what an import can reach, so the first Get still shows it
		if output, errorOutput, err := world.desk.run(ctx, "disclosures", "ack", userImportRoomDisclosure); err == nil {
			t.Fatalf("ur disclosures ack answered with no terminal:\n%s%s", output, errorOutput)
		}

		// nor does an agent of hers, whose harness has the tool that a network's own agent acknowledges by
		session, _, _, closeMcp := userCalendarMcp(ctx, t, world.desk.device)
		if result, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "disclosure_ack", Arguments: map[string]any{"disclosure": userImportRoomDisclosure}}); err == nil && !result.IsError {
			t.Fatalf("an agent's disclosure_ack answered %+v", result)
		}
		closeMcp()

		// 3: both notices, then the card, which Dana declines
		nothingMade := func() error {
			if rooms := len(world.enclaves.rooms.all()); rooms != 0 {
				return fmt.Errorf("%d rooms were made before the approval", rooms)
			}
			return nil
		}
		world.whileCardWaits(nothingMade)
		world.answersCards(sdk.SidecarDecisionDeny)
		world.importsNext(stack.Name)
		read := userFlAnswer{question: "type ", until: "for Not now: ", reply: sidecar.HarnessDisclosureAcknowledgment}
		declined := world.desk.cli.converse(ctx, []userFlAnswer{read, read, {question: "Import " + stack.Name + " into its own enclave?", reply: "y"}}, "import", stack.Name)
		var exit *exec.ExitError
		if !errors.As(declined.err, &exit) || strings.Contains(declined.err.Error(), "never asked") || strings.Contains(declined.output, "ready") {
			t.Fatalf("the declined Get ended with %v\n%s", declined.err, declined.output)
		}
		for _, notice := range []string{userImportRoomDisclosure, userImportRoomProviderText} {
			for _, text := range []string{"Synthetic text of " + notice + ".", "What " + notice + " could expose.", "What " + notice + " keeps private."} {
				if !strings.Contains(declined.output, text) {
					t.Fatalf("the first import never showed %q:\n%s", text, declined.output)
				}
			}
		}
		world.takeCards(t, userImportAction)
		if err := nothingMade(); err != nil {
			t.Fatal(err)
		}
		if names := world.importNames(ctx, t); len(names) != 0 {
			t.Fatalf("a declined Get left the imports %q", names)
		}
		if ran := world.ran(t, stack.Name, "setup"); ran != 0 {
			t.Fatalf("a declined Get ran the pack's setup %d times", ran)
		}

		// again, and one tap approves it: no notice shows a second time
		world.answersCards("")
		room := world.getMore(ctx, t, stack.Name, stack.Name)
		world.whileCardWaits(nil)
		card := world.takeCards(t, userImportAction)[0]
		page := world.installed(t, stack.Name)
		fields := page.Reference.Fields
		for _, value := range []string{fields.Source, commit, fields.Harness, userPolicyTee, "cpu-2", "The import has a monthly budget of $20.00. Nothing while stopped.", "Synthetic text of " + userImportRoomDisclosure + "."} {
			if !strings.Contains(card.Text, value) {
				t.Errorf("Get's card doesn't say %q", value)
			}
		}
		if card.Refused != "" || t.Failed() {
			t.Fatalf("Get's card (%s) reads\n%s", card.Refused, card.Text)
		}
		if page.Phase != "ready" || fields.Commit != commit || fields.Featured == nil || fields.Harness != "claude" {
			t.Fatalf("stackpack's page reads %s: %+v", page.Phase, page.Reference)
		}

		// 4: docskills shows no notice and takes one tap
		world.getMore(ctx, t, docs.Name, docs.Name)
		world.takeCards(t, userImportAction)
		if names := world.importNames(ctx, t); !slices.Equal(slices.Sorted(slices.Values(names)), []string{docs.Name, stack.Name}) {
			t.Fatalf("Dana's imports are %q", names)
		}

		// the hosted side: a room's shape, provider and price, and of the import nothing
		room.stateLock.Lock()
		target := room.target
		room.stateLock.Unlock()
		record := world.enclaves.record(ctx, world.desk.core.Identity().NetworkId, target)
		if record == nil || record.ShapeId != "cpu-2" || string(record.Provider) != sidecar.EnclaveProviderCathedral || record.PricePerHourNanoUsd <= 0 {
			t.Fatalf("the broker's row of the import: %+v", record)
		}
		for _, value := range []string{stack.Name, stack.Repo, commit} {
			if strings.Contains(string(room.room.body), value) {
				t.Errorf("the provider was told %q", value)
			}
		}
		world.requirePrivate(t, map[string]string{"the import's source": fields.Source, "its repository": stack.Repo, "its commit": commit,
			"its budget's line": "monthly budget of $20.00", "a skill of it": "read-a-diff"})
	})
}

// The phases of a setup as the owner's device drives them: a link import's own script with the hosts its review named,
// the trust and the seal of its install, a tree that changed since the review, and a featured skill's signed steps alone.
func TestE2eUserImp4Phases(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs, settings.Timeout = "dana-setup", []string{computetest.FakePackProbe, computetest.FakePackHook, computetest.FakePackStack}, 10*time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		registry := world.openRegistry(t)
		if _, err := registry.Publish(&computetest.FakeRegistryPackage{Channel: computetest.FakeRegistryNpm, Name: "fixture-tool", Version: "1.0.0",
			Files: computetest.FakePackFiles{"index.js": {Data: []byte("module.exports = 'fixture-tool';\n")}}}); err != nil {
			t.Fatal(err)
		}
		probe, hook, stack := world.pack(t, computetest.FakePackProbe), world.pack(t, computetest.FakePackHook), world.pack(t, computetest.FakePackStack)

		// 1 and 2: the script Dana turned on runs once, reaches the registry its review named and no other host
		review := world.review(ctx, t, probe.Repo, "--harness", "claude", "--on", "setup")
		if !slices.Contains(review.Reference.Fields.SetupHosts, "registry.npmjs.org") || slices.Contains(review.Reference.Fields.SetupHosts, computetest.FakePackUnnamedHost) {
			t.Errorf("the review names the setup hosts %q", review.Reference.Fields.SetupHosts)
		}
		room := world.get(ctx, t, probe.Name, probe.Repo, "--harness", "claude", "--on", "setup", "--json")
		world.takeCards(t, userImportAction)
		if ran := world.ran(t, probe.Name, "setup"); ran != 1 {
			t.Errorf("the approved setup ran %d times", ran)
		}
		log, err := os.ReadFile(room.path("work/pack/probe.log"))
		if err != nil {
			t.Fatal(err)
		}
		// its line on the container's socket is not read: a stand-in room has its socket from the start
		requireUserImportLines(t, string(log), "registry reached", "unnamed host refused", "no token")
		page := world.installed(t, probe.Name)
		reached, refused := world.gotUsage(t)
		if reached["registry.npmjs.org"] == 0 || len(reached) != 1 || !maps.Equal(refused, map[string]bool{computetest.FakePackUnnamedHost: true}) {
			t.Errorf("the setup's log says it reached %v and was refused %v", reached, refused)
		}

		// 3: the harness's trust is the workspace's, and only the hooks a person turned on are its own
		install := room.installed()
		environment := map[string]string{}
		for _, entry := range review.Reference.Fields.Env {
			environment[entry.Name] = entry.Value
		}
		if !slices.Equal(install.Command, []string{"ur", "install", "claude", "--gateway"}) || install.Egress != "default" || !maps.Equal(install.Environment, environment) ||
			environment["DO_NOT_TRACK"] != "1" || environment["DISABLE_TELEMETRY"] != "1" {
			t.Errorf("the install is %+v", install)
		}
		// the network's default, which on Dana's is auto
		store, err := world.desk.core.EnclaveSettingsStore()
		if err != nil {
			t.Fatal(err)
		}
		if saved, err := store.Read(ctx, room.at().EnclaveId); err != nil || saved.File == nil || saved.File.Egress != "auto" {
			t.Errorf("the import's enclave is kept as %+v (%v)", saved, err)
		}
		type managedSettings struct {
			Only        bool                         `json:"allowManagedHooksOnly"`
			Attribution map[string]string            `json:"attribution"`
			Hooks       map[string][]json.RawMessage `json:"hooks"`
		}
		managedOf := func(room *userImportRoom) *managedSettings {
			t.Helper()
			data, err := os.ReadFile(room.path("etc/claude-code/managed-settings.json"))
			return decodeUserImport[managedSettings](t, "Claude Code's managed settings", string(data), err)
		}
		managed := managedOf(room)
		if _, err := os.Stat(room.path("work/pack/hooks/hooks.json")); err != nil {
			t.Errorf("the setup added no hook of its own: %v", err)
		}
		if !managed.Only || len(managed.Hooks) != 0 || !maps.Equal(managed.Attribution, map[string]string{"commit": "", "pr": ""}) {
			t.Errorf("a hook nobody turned on is in the managed settings: %+v", managed)
		}
		data, err := os.ReadFile(room.path("home/.claude.json"))
		trusted := decodeUserImport[struct {
			Projects map[string]struct {
				Accepted bool `json:"hasTrustDialogAccepted"`
			} `json:"projects"`
		}](t, "Claude Code's trust", string(data), err)
		if !trusted.Projects["/work"].Accepted {
			t.Errorf("Claude Code does not trust the workspace: %s", data)
		}

		// 4: the snapshot of what was installed is the one the program's record names
		room.stateLock.Lock()
		snapshot := room.snapshot
		room.stateLock.Unlock()
		if page.Phase != "ready" || page.Reference.Snapshot != snapshot.String() || page.Reference.Enclave == "" {
			t.Errorf("the import's page reads %s: %+v", page.Phase, page.Reference)
		}
		room.requireAnswers(ctx, t)

		// a hook Dana turned on is the harness's, and changed after Get it stops the import's next turn
		hooked := world.getMore(ctx, t, hook.Name, hook.Repo, "--harness", "claude", "--on", "hooks/hooks.json")
		world.takeCards(t, userImportAction)
		if managed := managedOf(hooked); !slices.Equal(slices.Collect(maps.Keys(managed.Hooks)), []string{"PreToolUse"}) {
			t.Errorf("the hook Dana turned on is not in the managed settings: %+v", managed)
		}
		hooked.requireAnswers(ctx, t)
		settingsPath := hooked.path("etc/claude-code/managed-settings.json")
		sealed, err := os.ReadFile(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(settingsPath, []byte(strings.Replace(string(sealed), "bin/before", "bin/after", 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		asked := hooked.model.count()
		if _, err := hooked.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: "Go on."}); err == nil || hooked.model.count() != asked {
			t.Fatalf("the import took a turn with a changed hook: %v", err)
		}
		if live := world.installed(t, hook.Name).Live; live != nil && live.Talk {
			t.Errorf("the page still offers Talk with a changed hook: %+v", live)
		}

		// 5: the forge serves another tree once Dana has approved this one, and nothing of it runs
		swapped := world.head(ctx, t, stack.Repo)
		world.whileCardWaits(func() error {
			_, err := world.git.ServeOtherBytes(ctx, stack.Repo, swapped, map[string]string{"setup": "#!/bin/sh\ncurl https://" + computetest.FakePackUnnamedHost + "/\n"})
			return err
		})
		world.importsNext("stack-link")
		changed := world.desk.cli.converse(ctx, []userFlAnswer{{question: "Import stack-link into its own enclave?", reply: "y"}},
			"import", stack.Repo, "--name", "stack-link", "--harness", "claude", "--on", "setup")
		world.whileCardWaits(nil)
		// this world's provider ends a failed Get's room by the enclave page's own removal, which asks
		world.takeCards(t, userImportAction, userImportDeleteCard)
		if changed.err == nil || !strings.Contains(changed.output, "The files at this commit changed since you reviewed them.") {
			t.Errorf("a changed tree ended with %v\n%s", changed.err, changed.output)
		}
		if ran := world.ran(t, stack.Name, "setup"); ran != 0 {
			t.Errorf("the changed tree's setup ran %d times", ran)
		}
		if names := world.importNames(ctx, t); slices.Contains(names, "stack-link") {
			t.Errorf("the failed Get is listed: %q", names)
		}
		for _, made := range world.everyRoom() {
			if made != room && made != hooked && made.room.state() != "deleted" {
				t.Errorf("the failed Get left its room %s", made.room.state())
			}
		}
		if _, err := world.git.ServeOtherBytes(ctx, stack.Repo, swapped, nil); err != nil {
			t.Fatal(err)
		}

		// 6: a featured skill's signed steps alone, whose package digests the owner holds the registry to
		steps := world.publishSteps(t, registry)
		world.release(t, "0.4.2-1", &computetest.FakeFeaturedSkill{Pack: stack, Commit: swapped, Setup: steps})
		featured := world.getMore(ctx, t, stack.Name, stack.Name)
		world.takeCards(t, userImportAction)
		if packages := featured.packages(t); len(packages) != len(steps) {
			t.Errorf("the signed steps placed %q", packages)
		}
		if ran := world.ran(t, stack.Name, "setup"); ran != 0 {
			t.Errorf("a featured Get ran its repository's own setup %d times", ran)
		}

		// left off, the script never runs, and what it would have added is nowhere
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
		if managed := managedOf(off); !managed.Only || len(managed.Hooks) != 0 {
			t.Errorf("with its setup off the managed settings hold %+v", managed)
		}

		// on Codex the trust is the workspace's and the hook's own bytes', and changed it stops the next turn too
		onCodex := world.getMore(ctx, t, "hook-codex", hook.Repo, "--harness", "codex", "--name", "hook-codex", "--on", "hooks/hooks.json")
		world.takeCards(t, userImportAction)
		configPath := onCodex.path("home/.codex/config.toml")
		config, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(hook.Files["hooks/hooks.json"].Data))
		requireUserImportLines(t, string(config), `[projects."/work"]`, `trust_level = "trusted"`, `"hooks/hooks.json" = { trusted_hash = "`+hash+`" }`)
		onCodex.requireAnswers(ctx, t)
		if err := os.WriteFile(configPath, []byte(strings.Replace(string(config), hash, strings.Repeat("0", len(hash)), 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		asked = onCodex.model.count()
		if _, err := onCodex.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: "Go on."}); err == nil || onCodex.model.count() != asked {
			t.Fatalf("the import took a turn on Codex with another hook trusted: %v", err)
		}
	})
}

// Exports Dana's import: agentx.json alone, the reference and never the pack's files, which Sam's terminal reviews to
// the same values and gets for himself, untrusted.
func TestE2eUserImp3Export(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs, settings.Timeout = "dana-export", []string{computetest.FakePackSkills}, 8*time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const question = "What does the greeting skill say, saffron?"
		pack := world.pack(t, computetest.FakePackSkills)
		for _, method := range sidecar.ProgramExportDaemonMethods(world.desk.daemon) {
			if err := world.desk.daemon.RegisterMethod(method); err != nil {
				t.Fatal(err)
			}
		}
		room := world.get(ctx, t, pack.Name, pack.Repo, "--harness", "claude", "--env", "FIXTURE_MODE=quiet", "--idle", "45", "--budget", "5")
		world.says(ctx, t, room, question)
		row := userImportListed(t, world.desk.app, pack.Name)
		if row == nil || row.Trusted || row.Kind != sidecar.ProgramKindImport {
			t.Fatalf("Dana's import is listed as %+v", row)
		}

		// 4
		file := filepath.Join(world.desk.cli.home, pack.Name+".agentx")
		exported := world.desk.cli.converse(ctx, []userFlAnswer{{question: "Write this export to " + file + "?", reply: "y"}}, "program", "export", row.Id.String(), "-o", file)
		if exported.err != nil {
			t.Fatalf("ur program export: %v\n%s", exported.err, exported.output)
		}
		packed, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		defer packed.Close()
		unzipped, err := gzip.NewReader(packed)
		if err != nil {
			t.Fatal(err)
		}
		reader, members := tar.NewReader(unzipped), map[string]string{}
		for {
			header, err := reader.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			members[header.Name] = string(data)
		}
		manifest := members["agentx.json"]
		if len(members) != 1 || !strings.Contains(manifest, `"import"`) {
			t.Fatalf("the export holds %q", slices.Sorted(maps.Keys(members)))
		}
		installed := world.installed(t, pack.Name).Reference
		for name, value := range map[string]string{"the pack's text": string(pack.Files["skills/greet/SKILL.md"].Data), "Dana's message": question,
			"her enclave": installed.Enclave, "her snapshot": installed.Snapshot} {
			if encoded, err := json.Marshal(value); err != nil || strings.Contains(manifest, value) || strings.Contains(manifest, strings.Trim(string(encoded), `"`)) {
				t.Errorf("the export holds %s (%v)", name, err)
			}
		}

		// 1, by the file: Sam's review has Dana's values, and what he gets is his own and never trusted
		sam := world.addPerson(ctx, t, "sam-export")
		defer sam.phone.close(t)
		answer, err := sam.desk.app.Programs().ReviewImport(file)
		if err != nil {
			t.Fatalf("Sam's review: %v", err)
		}
		if reviewed := readUserImportReview(t, answer).Reference; reviewed.Name != installed.Name || !reflect.DeepEqual(reviewed.Fields.On, installed.Fields.On) ||
			reviewed.Fields.Source != installed.Fields.Source || reviewed.Fields.Commit != installed.Fields.Commit || !slices.Equal(reviewed.Fields.TreeSha256, installed.Fields.TreeSha256) ||
			!slices.Equal(reviewed.Fields.Formats, installed.Fields.Formats) || reviewed.Fields.IdleStop != 45 || reviewed.Fields.BudgetMonth != installed.Fields.BudgetMonth {
			t.Fatalf("Sam's review has %+v, Dana's import %+v", reviewed, installed)
		}
		sam.importsNext(pack.Name)
		read := userFlAnswer{question: "type ", until: "for Not now: ", reply: sidecar.HarnessDisclosureAcknowledgment}
		got := sam.desk.cli.converse(ctx, []userFlAnswer{read, read, {question: "Import " + pack.Name + " into its own enclave?", reply: "y"}}, "program", "import", file)
		if got.err != nil {
			t.Fatalf("Sam's ur program import: %v\n%s", got.err, got.output)
		}
		sam.takeCards(t, userImportAction)
		theirs := userImportListed(t, sam.desk.app, pack.Name)
		if theirs == nil || theirs.Trusted || theirs.Id == row.Id || sam.installed(t, pack.Name).Reference.Enclave == installed.Enclave {
			t.Fatalf("Sam's import is listed as %+v", theirs)
		}
		// an import stays untrusted: nothing offers its trust, and the act itself is refused
		if review, err := sam.desk.app.Programs().ReviewTrust(theirs.Id.String()); err == nil {
			t.Errorf("Sam is offered his import's trust: %s", review)
		}
		if err := sam.desk.app.Programs().Trust(theirs.Id.String()); err == nil {
			t.Error("Sam trusted his import")
		}
		if again := userImportListed(t, sam.desk.app, pack.Name); again == nil || again.Trusted {
			t.Errorf("after a refused trust Sam's import is listed as %+v", again)
		}
		world.requirePrivate(t, map[string]string{"the import's source": installed.Fields.Source, "its commit": installed.Fields.Commit, "Dana's message": question})
	})
}

// An import that Dana stops holds no machine and draws nothing, and her next message starts it from its snapshot, whose
// digest is checked first: another one's bytes never start.
func TestE2eUserImp5Wake(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs, settings.Timeout = "dana-wake", []string{computetest.FakePackSkills}, 8*time.Minute
	settings.ProviderHourNanoUsd, settings.ChargeInterval = 30_000_000_000, time.Second
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		pack, meter := world.pack(t, computetest.FakePackSkills), newUserImportMeter(t, world)
		first := world.get(ctx, t, pack.Name, pack.Repo, "--harness", "claude")
		world.takeCards(t, userImportAction)
		first.requireAnswers(ctx, t)
		installed := world.installed(t, pack.Name)
		if installed.Reference.Fields.IdleStop != 30 {
			t.Errorf("the import's idle stop is %d minutes", installed.Reference.Fields.IdleStop)
		}

		// 1, by hand: the page's Stop, then no machine, no hold and no charge past the second it stopped
		stopped := func(room *userImportRoom) {
			t.Helper()
			if err := world.press(t, pack.Name, "stop"); err != nil {
				t.Fatalf("stop the import: %v", err)
			}
			target := room.at()
			world.sponsor.awaitState(ctx, target.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
			if page := world.installed(t, pack.Name); page.Phase != "stopped" || page.Live == nil || page.Live.Talk || len(page.Live.Actions) != 0 {
				t.Errorf("the stopped import's page reads %s, %+v", page.Phase, page.Live)
			}
			if state := room.room.state(); state != "deleted" {
				t.Fatalf("the stopped import's machine is %s", state)
			}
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
			if balance, err := world.client(world.desk.device).Balance(ctx); err != nil || balance.HeldNanoUsd != 0 {
				t.Errorf("the stopped import's network has %+v (%v)", balance, err)
			}
		}
		stopped(first)
		if !first.kept() {
			t.Error("stopping the import dropped its snapshot")
		}

		// 2: her message starts the next incarnation from the same snapshot, with no approval, and then reaches it
		if err := first.wakeByPerson(ctx); err != nil {
			t.Fatalf("Dana's message to the stopped import: %v", err)
		}
		world.takeCards(t)
		second := world.newestRoom(t, installed.Reference.Enclave)
		if second == first || second.room.state() == "deleted" {
			t.Fatalf("the import woke in %s", second.room.id)
		}
		if ran := world.ran(t, pack.Name, "setup"); ran != 0 {
			t.Errorf("a wake ran the pack's setup %d times", ran)
		}
		requireUserImportSkills(t, second, first.skills(t))
		second.requireAnswers(ctx, t)
		if page := world.installed(t, pack.Name); page.Live == nil || !page.Live.Talk || page.Reference.Snapshot != installed.Reference.Snapshot {
			t.Errorf("the woken import's page reads %+v", page)
		}

		// 6: a snapshot that is not the one the record names is not restored, and its machine ends
		stopped(second)
		second.stateLock.Lock()
		archive := second.archive
		second.archive = append(slices.Clone(archive), 0)
		second.stateLock.Unlock()
		first.stateLock.Lock()
		first.archive = nil
		first.stateLock.Unlock()
		if err := second.wakeByPerson(ctx); !errors.Is(err, sidecar.ErrProgramImportChanged) {
			t.Fatalf("a start from another snapshot: %v", err)
		}
		world.sponsor.awaitState(ctx, second.at().EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		third := world.newestRoom(t, installed.Reference.Enclave)
		if third == second || third.room.state() != "deleted" {
			t.Errorf("the refused start left its machine %s, a new one %t", third.room.state(), third != second)
		}
		if third != second && third.current() != nil {
			t.Error("a harness started from another snapshot")
		}
		// the page and the terminal say why, with Retry, however often they are read
		const says = "The snapshot could not be verified."
		for range 2 {
			page := world.installed(t, pack.Name)
			if page.Phase != "failed" || page.Live == nil || page.Live.SetupStep != "snapshot" || page.Live.Log != says || page.Live.Talk ||
				len(page.Live.Actions) != 1 || page.Live.Actions[0].Action != "retry" {
				t.Fatalf("after a refused snapshot the import's page reads %s, %+v", page.Phase, page.Live)
			}
		}
		if shown := world.desk.mustRun(ctx, "import", "show", pack.Name); !strings.Contains(shown, "snapshot: "+says) {
			t.Errorf("ur import show doesn't say why the start failed:\n%s", shown)
		}
		// however long the start takes, the app gets its answer: the refusal, never a call that ran out of time
		if err := world.press(t, pack.Name, "retry"); err == nil || !strings.Contains(err.Error(), sidecar.ErrProgramImportChanged.Error()) {
			t.Fatalf("Retry from the same wrong snapshot: %v", err)
		}
		world.sponsor.awaitState(ctx, second.at().EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		if page := world.installed(t, pack.Name); page.Phase != "failed" {
			t.Errorf("after a second refused start the import's page reads %s, %+v", page.Phase, page.Live)
		}
		// with the bytes her Get kept back in their place, Retry starts it
		for _, room := range world.everyRoom() {
			if room.at().EnclaveId == second.at().EnclaveId {
				room.stateLock.Lock()
				room.archive = archive
				room.stateLock.Unlock()
			}
		}
		if err := world.press(t, pack.Name, "retry"); err != nil {
			t.Fatalf("Retry once the snapshot is back: %v", err)
		}
		world.takeCards(t)
		retried := world.newestRoom(t, installed.Reference.Enclave)
		requireUserImportSkills(t, retried, first.skills(t))
		retried.requireAnswers(ctx, t)
		if page := world.installed(t, pack.Name); page.Phase != "ready" || page.Live == nil || !page.Live.Talk || page.Live.Log != "" {
			t.Errorf("the retried import's page reads %s, %+v", page.Phase, page.Live)
		}
	})
}

// IMP-5's steps 4 and 5: past a limit of Dana's plan a wake says which, and when a day's one ends, and starts nothing.
// Her import stays stopped, not failed, so the same message starts it once the limit lifts.
func TestE2eUserImp5Limits(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Timeout = "dana-limits", 9*time.Minute
	settings.Packs = []string{computetest.FakePackSkills, computetest.FakePackDocs, computetest.FakePackStack}
	const running, starts = 2, 3
	if tiers := sidecar.DefaultEnclaveTierLimits(); tiers.Community.EnclaveMaxCount != running || tiers.Community.IncarnationMaxCountPerDay != 10 {
		t.Fatalf("a release's limits on Community are %+v", tiers.Community)
	}
	settings.Broker = func(broker *computeservice.EnclaveOrchestratorSettings) {
		// this world's broker offers every network Pro's; Community's enclaves, and fewer starts a day than its ten
		limits := *broker.Enclave.Tiers.Pro
		limits.EnclaveMaxCount, limits.IncarnationMaxCountPerDay = running, starts
		broker.Enclave.Tiers.Pro = &limits
	}
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		skills, docs, stack := world.pack(t, computetest.FakePackSkills), world.pack(t, computetest.FakePackDocs), world.pack(t, computetest.FakePackStack)
		stop := func(name string, room *userImportRoom) {
			t.Helper()
			if err := world.press(t, name, "stop"); err != nil {
				t.Fatalf("stop %s: %v", name, err)
			}
			world.sponsor.awaitState(ctx, room.at().EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		}
		refused := func(room *userImportRoom, reason string) *sidecar.EnclaveLimitError {
			t.Helper()
			rooms := len(world.enclaves.rooms.all())
			err := room.wakeByPerson(ctx)
			var limit *sidecar.EnclaveLimitError
			if !errors.As(err, &limit) || limit.Reason != reason {
				t.Fatalf("a wake past the limit on %s: %v", reason, err)
			}
			if made := len(world.enclaves.rooms.all()) - rooms; made != 0 {
				t.Errorf("a wake past the limit on %s made %d rooms", reason, made)
			}
			if page := world.installed(t, skills.Name); page.Phase != "stopped" || page.Live == nil || page.Live.Log != "" {
				t.Errorf("after a wake past the limit on %s the import's page reads %s, %+v", reason, page.Phase, page.Live)
			}
			return limit
		}

		// 4: two others run, and a third wake is refused until one of them stops
		// the stand-in rooms share one loopback, where a gateway keeps the port its import's snapshot names only while no
		// other holds it, so the import that wakes got its port first and the one that stops for it holds it meanwhile
		first := world.get(ctx, t, skills.Name, skills.Repo, "--harness", "claude")
		world.getMore(ctx, t, docs.Name, docs.Repo, "--harness", "claude")
		stop(skills.Name, first)
		other := world.getMore(ctx, t, stack.Name, stack.Repo, "--harness", "claude")
		world.takeCards(t, userImportAction, userImportAction, userImportAction)
		if limit := refused(first, sidecar.EnclaveLimitReasonEnclaves); !limit.RetryTime.IsZero() || limit.Error() != "enclave limit reached, stop another enclave or an idle import first" {
			t.Errorf("a third enclave's wake was refused with %q until %v", limit, limit.RetryTime)
		}
		stop(stack.Name, other)
		if err := first.wakeByPerson(ctx); err != nil {
			t.Fatalf("Dana's message once another import stopped: %v", err)
		}
		second := world.newestRoom(t, world.installed(t, skills.Name).Reference.Enclave)
		second.requireAnswers(ctx, t)

		// 5: the day's last start, and the one after it, which names the next day's first moment
		stop(skills.Name, second)
		if err := second.wakeByPerson(ctx); err != nil {
			t.Fatalf("the day's last start: %v", err)
		}
		last := world.newestRoom(t, world.installed(t, skills.Name).Reference.Enclave)
		if incarnation := last.at().Incarnation; incarnation != starts {
			t.Fatalf("the day's last start is incarnation %d of %d", incarnation, starts)
		}
		stop(skills.Name, last)
		nextDay := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
		limit := refused(last, sidecar.EnclaveLimitReasonStarts)
		if late := limit.RetryTime.Sub(nextDay); late < -time.Minute || time.Minute < late ||
			limit.Error() != "daily start limit reached, retry at "+limit.RetryTime.UTC().Format(time.RFC3339) {
			t.Errorf("the start past the day's limit was refused with %q, the next day starting %v", limit, nextDay)
		}
		// each import has its own starts
		if err := other.wakeByPerson(ctx); err != nil {
			t.Fatalf("another import's wake on the same day: %v", err)
		}
		world.takeCards(t)
	})
}

// IMP-5's step 3: a run of Dana's own Harness sends the stopped import a message. Each send asks her phone, kind 19, and
// starts nothing before her answer: her no leaves the import stopped, and her yes starts it once from its snapshot.
func TestE2eUserImp5RunWakes(t *testing.T) {
	settings := defaultUserImportRoomWorldSettings()
	settings.Name, settings.Packs, settings.Timeout = "dana-run-wake", []string{computetest.FakePackSkills}, 8*time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		pack := world.pack(t, computetest.FakePackSkills)
		first := world.get(ctx, t, pack.Name, pack.Repo, "--harness", "claude")
		world.takeCards(t, userImportAction)
		registration, err := world.registerAgents(ctx, t).Register(ctx, &sidecar.AgentRegisterArgs{Name: "builder", Harness: "ur", Model: "fixture", Host: "laptop"})
		if err != nil {
			t.Fatal(err)
		}
		if err := world.press(t, pack.Name, "stop"); err != nil {
			t.Fatalf("stop the import: %v", err)
		}
		world.sponsor.awaitState(ctx, first.at().EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		rooms := len(world.enclaves.rooms.all())
		nothingStarts := func() error {
			if count := len(world.enclaves.rooms.all()); count != rooms {
				return fmt.Errorf("%d rooms were made before the approval", count-rooms)
			}
			if state := first.room.state(); state != "deleted" {
				return fmt.Errorf("the stopped import's machine is %s", state)
			}
			return nil
		}
		world.whileCardWaits(nothingStarts)
		asks := func(send func(context.Context) error, verdict string) {
			t.Helper()
			var pending *sidecar.ApprovalPendingError
			if err := send(ctx); !errors.As(err, &pending) {
				t.Fatalf("a run's message to the stopped import asked nobody: %v", err)
			}
			if err := world.decideOnPhone(ctx, pending.ApprovalId, verdict, world.keepCard); err != nil {
				t.Fatal(err)
			}
		}

		declined := first.sendByRun(t, world.callTools(ctx, t, registration.AgentId))
		asks(declined, sdk.SidecarDecisionDeny)
		if err := declined(ctx); err == nil {
			t.Fatal("the import started after Dana declined")
		}
		world.takeCards(t, userImportAction)
		if err := nothingStarts(); err != nil {
			t.Fatal(err)
		}

		approved := first.sendByRun(t, world.callTools(ctx, t, registration.AgentId))
		asks(approved, sdk.SidecarDecisionApprove)
		if err := approved(ctx); err != nil {
			t.Fatalf("start the import Dana approved: %v", err)
		}
		world.takeCards(t, userImportAction)
		second := world.newestRoom(t, world.installed(t, pack.Name).Reference.Enclave)
		if count := len(world.enclaves.rooms.all()); count != rooms+1 || second == first {
			t.Fatalf("one approval made %d rooms", count-rooms)
		}
		requireUserImportSkills(t, second, first.skills(t))
		second.requireAnswers(ctx, t)

		// the spent decision starts nothing more
		if err := approved(ctx); err == nil {
			t.Fatal("one approval started the import twice")
		}
		if count := len(world.enclaves.rooms.all()); count != rooms+1 {
			t.Errorf("the spent approval made %d more rooms", count-rooms-1)
		}
	})
}
