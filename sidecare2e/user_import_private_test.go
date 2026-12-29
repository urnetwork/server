//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-21: where an import's pack goes and where it doesn't, over the world of user_import_room_world_test.go with the
// product's own rooms, whose setup places the pack (user_import_product_world_test.go). Beside the import, Dana's own Claude Code and Codex are attached at her desk, and she has an agents' enclave of her own, build1.
// Each harness here is the recorded one of user_fl_harness_process_test.go, on what `ur install` wrote for it.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userImportPrivateName   = "scribe"
	userImportPrivatePlugin = "plugins/everything"
	// What a close calls the text only the pack has.
	userImportPackText = "import's text"
)

// Attaches Dana's own Claude Code and Codex to her desk: ur's MCP server, hooks and run binding on the daemon her
// terminal already uses, as `ur daemon` has them, and the two binaries on her PATH.
func attachUserImportHarnesses(ctx context.Context, t testing.TB, world *userImportRoomWorld) *userFlLaptop {
	t.Helper()
	desk := world.desk
	directory := filepath.Dir(desk.cli.home)
	binaries, project := filepath.Join(directory, "bin"), filepath.Join(directory, userFlProject)
	units := filepath.Join(directory, "config", "systemd", "user")
	for _, path := range []string{filepath.Join(desk.cli.home, ".claude"), filepath.Join(desk.cli.home, ".codex"), binaries, project, units} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// the daemon runs in this process, so the unit file stands for the one a systemd user manager holds
	if err := os.WriteFile(filepath.Join(units, "ur@"+desk.cli.instance+".service"), []byte("# The fixture's daemon runs in the test.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for binary := range userFlHarnessClients {
		if err := os.Symlink(self, filepath.Join(binaries, binary)); err != nil {
			t.Fatal(err)
		}
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	vendor, cli := newUserFlVendorApi(t), *desk.cli
	cli.env = append(slices.DeleteFunc(slices.Clone(cli.env), func(entry string) bool { return strings.HasPrefix(entry, "PATH=") }),
		"PATH="+strings.Join([]string{binaries, filepath.Dir(cli.executable), "/usr/bin", "/bin"}, ":"),
		"ANTHROPIC_BASE_URL="+vendor.server.URL+"/anthropic", "OPENAI_BASE_URL="+vendor.server.URL+"/openai/v1")

	settings := mcp.NewMcpServerSettings(desk.device.Settings, sidecar.Version)
	server := mcp.NewMcpServer(mcp.DaemonOf(desk.daemon), settings)
	if err := desk.daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		t.Fatal(err)
	}
	ingest := mcp.NewIngest(&mcp.IngestArgs{Server: server, Home: cli.home, Record: desk.device.Settings.Record,
		Restore: mcp.NewRestorePoints(&mcp.RestorePointsArgs{Clock: settings.Clock, Ingest: settings.Ingest, Git: git})})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ingest.Close(ctx)
	})
	mcp.NewDaemonMcpCatalog(server, ingest).Install(server)
	mcp.NewHarnessEvidenceStore(settings.Ingest, settings.Clock).Install(server)
	server.Binder().SetConfigCheck(mcp.NewHarnessConfigHashes(&mcp.HarnessConfigHashesArgs{
		StateDirectory: filepath.Join(directory, "state", "ur", cli.instance),
		Executable:     func() (string, error) { return cli.executable, nil }, Ingest: settings.Ingest,
	}).Check)
	runs, err := desk.core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	networkId := desk.core.Identity().NetworkId
	answered := map[string]bool{}
	for _, method := range sidecar.DaemonComputeDisclosureMethods(nil) {
		answered[method.Name] = true
	}
	for _, method := range slices.Concat(userFlPersonMethods(), server.DaemonMethods(), sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}),
		[]*sidecar.DaemonMethod{{Name: "status.context", Handler: func(ctx context.Context, _ *sidecar.DaemonCall) (any, error) {
			return map[string][]string{"lines": server.ReadRefusals(ctx, networkId)}, nil
		}}}) {
		// the desk already answers the notices' methods
		if answered[method.Name] {
			continue
		}
		if err := desk.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("answer %s at the desk: %v", method.Name, err)
		}
	}
	return &userFlLaptop{device: userFlDevicesOf(t, desk.device)[0], cli: &cli, server: server, runs: runs, vendor: vendor, project: project}
}

// The folder the vendor reads a person's skills from.
func (self *userFlHarness) skills() string {
	if self.binary == userFlCodex {
		return filepath.Join(self.home, ".agents", "skills")
	}
	return filepath.Join(self.home, ".claude", "skills")
}

// The files of the skills of that name, or of all for "*", in the harness's own folder and in each plugin that is on.
func (self *userFlHarness) skillFiles(name string) ([]string, error) {
	folders, err := self.plugins()
	if err != nil {
		return nil, err
	}
	found, err := filepath.Glob(filepath.Join(self.skills(), name, "SKILL.md"))
	for _, folder := range folders {
		files, globErr := filepath.Glob(filepath.Join(folder, "skills", name, "SKILL.md"))
		found, err = append(found, files...), errors.Join(err, globErr)
	}
	return found, err
}

// The recorded harness's calls about its skills: "skills" lists them, and "skill" types the one Text names.
func (self *userFlHarness) serveSkills(ctx context.Context, call *userFlHarnessCall, reply *userFlHarnessReply) error {
	switch call.Op {
	case "skills":
		files, err := self.skillFiles("*")
		for _, file := range files {
			reply.Skills = append(reply.Skills, filepath.Base(filepath.Dir(file)))
		}
		return err
	case "skill":
		// the harness puts the skill's text in the turn, as a person's /<name> does
		files, err := self.skillFiles(call.Text)
		if err != nil {
			return err
		}
		if len(files) != 1 {
			return fmt.Errorf("the harness has the skill %s in %v", call.Text, files)
		}
		text, err := os.ReadFile(files[0])
		if err != nil {
			return err
		}
		self.stopActive = false
		if err := self.keep(userFlHarnessBlock{role: "user", kind: "message", text: string(text)}); err != nil {
			return err
		}
		if reply.Context, err = self.hook(ctx, "UserPromptSubmit", map[string]any{"prompt": "/" + call.Text}); err != nil {
			return err
		}
		return self.ask(ctx, reply)
	}
	return fmt.Errorf("no call %q", call.Op)
}

// Every file of a home by its path, but the transcripts its harnesses keep.
func readUserImportHome(t testing.TB, home string) map[string]string {
	t.Helper()
	files := map[string]string{}
	if err := filepath.WalkDir(home, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(home, name)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if relative == ".claude/projects" || relative == ".codex/sessions" {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			files[relative] = entry.Type().String()
			return nil
		}
		data, err := os.ReadFile(name)
		files[relative] = string(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// Fails unless each skill in a skills folder is the release's own, rendered whole from its template.
func requireReleaseSkills(t testing.TB, home map[string]string, folder string, set []*sidecar.SidecarSkill) {
	t.Helper()
	want := map[string]string{}
	for _, skill := range set {
		text, err := skill.Text(sidecar.SkillProfileInstalled, set)
		if err != nil {
			t.Fatal(err)
		}
		want[folder+"/"+skill.Name+"/SKILL.md"] = text
	}
	have := maps.Clone(home)
	maps.DeleteFunc(have, func(name string, _ string) bool { return !strings.HasPrefix(name, folder+"/") })
	if len(want) == 0 || !maps.Equal(have, want) {
		t.Fatalf("~/%s holds %v, want the release's %v alone", folder, slices.Sorted(maps.Keys(have)), slices.Sorted(maps.Keys(want)))
	}
}

// The files under root that are the pack's: one that holds a pack file whole, or one in a folder of a pack's skill.
func findUserImportPack(t testing.TB, root string, pack *computetest.FakePack, skills []string) []string {
	t.Helper()
	found := []string{}
	if err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		// a running device renames and removes its own files meanwhile
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		held := slices.Contains(skills, filepath.Base(filepath.Dir(name)))
		for _, file := range pack.Files {
			held = held || bytes.Contains(data, bytes.TrimSpace(file.Data))
		}
		if held {
			found = append(found, name)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

// How often each of the pack's scripts ran, anywhere.
func readUserImportRuns(t testing.TB, world *userImportRoomWorld) map[string]int {
	t.Helper()
	markers, err := computetest.FakePackMarkers(world.markers)
	if err != nil {
		t.Fatal(err)
	}
	runs := map[string]int{}
	for _, marker := range markers {
		runs[marker.Script] = len(marker.Runs)
	}
	return runs
}

// All the text of a model call, the system prompt first.
func userImportCallText(request *sidecar.InferRequest) string {
	texts := []string{}
	for _, message := range request.Messages {
		texts = append(texts, message.Text())
	}
	return strings.Join(texts, "\n")
}

// Fails where text holds the name of the import's pack or a line only the pack has.
func requireNoPackText(t testing.TB, what string, text string, pack *computetest.FakePack, lines []string) {
	t.Helper()
	for _, line := range append(slices.Clone(lines), pack.Repo) {
		if strings.Contains(text, line) {
			t.Fatalf("%s holds the pack's %q", what, line)
		}
	}
}

// IMP-21: the pack's skills, hooks and MCP server are the import's container's alone. Dana's devices keep what the review
// showed, her harnesses stay as `ur install` left them, and neither her agents nor another enclave of hers meet a word of it.
func TestE2eUserImp21(t *testing.T) {
	qualification := readUserToolQualification(t, "IMP-21")
	// what this release's `ur install` writes, its support skill with them (owner decision 1196): a process of its own, it
	// reads the release's manifest, in whose place the world has this process read its scripted model's
	release := sidecar.SkillSet(sidecar.DefaultSidecarSettings())
	settings := defaultUserImportRoomWorldSettings()
	settings.Packs, settings.Product = []string{computetest.FakePackMarketplace}, true
	closing := newCaseClose(t, "IMP-21", nil)
	settings.ConfigureWorld = closing.join
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		pack, err := computetest.NewFakePack(computetest.FakePackMarketplace, &computetest.FakePackArgs{Markers: world.markers})
		if err != nil {
			t.Fatal(err)
		}
		skills := []string{"outline", "proofread"}
		lines := []string{"Outlines a page.", "Reads a page for mistakes.", "Answer in plain words, and name what you read.", "session-start"}
		started := map[string]int{userImportPrivatePlugin + "/bin/session-start": 1, userImportPrivatePlugin + "/bin/clock": 1}
		closing.Plant(closing.currentCapture(), "import's source", pack.Repo)
		for _, line := range lines[:3] {
			closing.Plant(closing.currentCapture(), userImportPackText, line)
		}
		closing.settings.Privacy.UnshownKindReasons[userImportPackText] = "the case proves that no device of Dana's shows or holds it"
		world.public.expectImportWindows(closing)

		laptop := attachUserImportHarnesses(ctx, t, world)
		laptop.install(t, ctx, userFlClaude)
		laptop.install(t, ctx, userFlCodex)
		sealed := readUserImportHome(t, laptop.cli.home)
		before := laptop.open(t, ctx, userFlClaude, "before-the-import", userFlClaude)
		before.prompt(t, "What is on my list today?")

		room := world.getWithFault(ctx, t, qualification, userImportPrivateName, pack.Repo, "--harness", userFlClaude, "--name="+userImportPrivateName,
			"--on="+userImportPrivatePlugin+"/hooks/hooks.json", "--on="+userImportPrivatePlugin+"/.mcp.json:clock")
		if runs := readUserImportRuns(t, world); !maps.Equal(runs, started) {
			t.Fatalf("the pack's scripts ran %v after Get, want its hook and its server once in the import's container", runs)
		}

		// 1. Dana's harnesses are as `ur install` left them, and hold the release's own skills alone
		requireSealed := func(when string) {
			t.Helper()
			if home := readUserImportHome(t, laptop.cli.home); !maps.Equal(home, sealed) {
				t.Fatalf("Dana's home changed %s: it holds %v and held %v", when, slices.Sorted(maps.Keys(home)), slices.Sorted(maps.Keys(sealed)))
			}
			if found := findUserImportPack(t, filepath.Dir(laptop.cli.home), pack, skills); len(found) != 0 {
				t.Fatalf("Dana's laptop holds the pack's files %s: %v", when, found)
			}
		}
		requireSealed("with the import")
		requireReleaseSkills(t, sealed, ".claude/skills", release)
		requireReleaseSkills(t, sealed, ".agents/skills", release)
		for name, text := range sealed {
			for _, trust := range []string{"hasTrustDialogAccepted", "allowManagedHooksOnly", "trusted_hash", "trust_level"} {
				if strings.Contains(text, trust) {
					t.Fatalf("`ur install` wrote %s into Dana's %s", trust, name)
				}
			}
		}
		for _, harness := range []string{userFlClaude, userFlCodex} {
			ended := laptop.cli.converse(ctx, nil, "install", harness)
			if ended.err != nil || !strings.Contains(ended.output, "nothing to change") {
				t.Fatalf("a second ur install %s beside the import: %v\n%s", harness, ended.err, ended.output)
			}
		}
		requireSealed("after a second ur install")
		// what her app shows of the import is what the review showed: names, never the pack's text
		shown, err := world.desk.app.Programs().InstalledPacks(userImportPrivateName)
		if err != nil {
			t.Fatalf("show the import: %v", err)
		}
		if !strings.Contains(shown, pack.Repo) {
			t.Fatalf("the import's page names no source: %s", shown)
		}
		closing.Screens().Showed("laptop", "the import's page", shown)
		closing.Screens().Says("laptop", "the import's page", userImportPrivateName, pack.Repo)
		requireNoPackText(t, "the import's page", strings.ReplaceAll(shown, pack.Repo, ""), pack, lines[:3])

		// her phone, which she approved it on and which lists it, was shown no more
		card := world.takeCards(t, userImportCreateCard)[0]
		if !strings.Contains(card.Text, pack.Repo) {
			t.Fatalf("the import's approval names no source:\n%s", card.Text)
		}
		requireNoPackText(t, "the import's approval", strings.ReplaceAll(card.Text, pack.Repo, ""), pack, lines[:3])
		listed := ""
		awaitPassiveVaultT3(t, ctx, "Dana's phone to list the import", func(context.Context) (bool, error) {
			row := userImportListed(t, world.phone.app, userImportPrivateName)
			if row == nil || row.Removed {
				return false, nil
			}
			var err error
			listed, err = world.phone.app.Programs().List("{}")
			return err == nil, err
		})
		requireNoPackText(t, "the phone's list", strings.ReplaceAll(listed, pack.Repo, ""), pack, lines[:3])
		closing.Screens().Showed("phone", "the import's approval", card.Text)
		closing.Screens().Says("phone", "the import's approval", userImportPrivateName, pack.Repo)
		closing.Screens().Showed("phone", "the list of programs", listed)
		closing.Screens().Says("phone", "the list of programs", userImportPrivateName)

		// 2. her Harness lists no skill of the pack and reads none, and neither does her attached Claude Code
		agent := world.desk.newAgent(ctx, "planner", sidecar.HarnessToolSkillRead)
		world.desk.script(
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: "Which skills"}, ToolCalls: []*computetest.ScriptedToolCall{
				{Id: "pack", Name: sidecar.HarnessToolSkillRead, Arguments: `{"name":"proofread"}`},
				{Id: "own", Name: sidecar.HarnessToolSkillRead, Arguments: `{"name":"` + sidecar.SkillName + `"}`},
			}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "own"}, Text: []string{"I have sidecar's own."}},
		)
		turn := world.desk.prompt(ctx, agent, "Which skills can you read?")
		if !turn.call(t, "pack").failed || turn.call(t, "own").failed {
			t.Fatalf("skill_read answered the pack's skill %+v and sidecar's own %+v", turn.call(t, "pack"), turn.call(t, "own"))
		}
		calls := world.desk.model.Calls()
		if len(calls) == 0 || !strings.Contains(userImportCallText(calls[0].Request), "Integration skills:") {
			t.Fatal("the agent's prompt lists no skills at all")
		}
		for _, call := range calls {
			requireNoPackText(t, "Dana's agent's prompt", userImportCallText(call.Request), pack, lines)
		}
		beside := laptop.open(t, ctx, userFlClaude, "beside-the-import", userFlClaude)
		requireNoPackText(t, "the attached session's opening", beside.prompt(t, "Read my page for mistakes.").Context, pack, lines)
		var read struct {
			IsError bool `json:"isError"`
		}
		if refused := beside.tool(t, "skill_read", map[string]any{"name": "proofread"}); refused.Refusal == "" {
			if err := json.Unmarshal(refused.Result, &read); err != nil || !read.IsError {
				t.Fatalf("the attached Claude Code read the pack's skill: %s", refused.Result)
			}
		}
		if listed := beside.call(t, &userFlHarnessCall{Op: "skills"}).Skills; slices.ContainsFunc(listed, func(name string) bool { return slices.Contains(skills, name) }) {
			t.Fatalf("the attached Claude Code lists %v", listed)
		}
		if laptop.vendor.saw(0, lines[2]) {
			t.Fatal("Dana's own model company was sent the pack's text")
		}

		// 3. another enclave of hers has none of its files, and a session there starts none of its programs
		build := world.launchAgents(ctx, t, "build1")
		world.expectRoomEnds(closing, room, build)
		if _, err := build.exec(ctx, nil, "ur", "install", userFlClaude, "--gateway"); err != nil {
			t.Fatalf("install Claude Code in build1: %v", err)
		}
		session, err := build.openSession(ctx, userFlClaude)
		if err != nil {
			t.Fatalf("open Claude Code in build1: %v", err)
		}
		build.keepSession(session)
		skillsOf, err := session.call(&userFlHarnessCall{Op: "skills"})
		if err != nil {
			t.Fatal(err)
		}
		if len(skillsOf.Skills) == 0 || slices.ContainsFunc(skillsOf.Skills, func(name string) bool { return slices.Contains(skills, name) }) {
			t.Fatalf("build1's Claude Code lists %v", skillsOf.Skills)
		}
		if _, err := session.call(&userFlHarnessCall{Op: "prompt", Text: "Build the page."}); err != nil {
			t.Fatal(err)
		}
		if found := findUserImportPack(t, build.root, pack, skills); len(found) != 0 {
			t.Fatalf("build1 holds the pack's files: %v", found)
		}
		if runs := readUserImportRuns(t, world); !maps.Equal(runs, started) {
			t.Fatalf("the pack's scripts ran %v once other sessions had opened, want %v", runs, started)
		}

		// 4. the import's own harness lists each skill of the pack and runs it on its text
		if found := findUserImportPack(t, room.root, pack, skills); len(found) == 0 {
			t.Fatal("the import's container holds none of the pack's files")
		}
		skillsOf, err = room.turn(ctx, &userFlHarnessCall{Op: "skills"})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range skills {
			if !slices.Contains(skillsOf.Skills, name) {
				t.Fatalf("the import's Claude Code lists %v, without %s", skillsOf.Skills, name)
			}
			reply, err := room.turn(ctx, &userFlHarnessCall{Op: "skill", Text: name})
			if err != nil {
				t.Fatalf("run %s in the import: %v", name, err)
			}
			text := string(bytes.TrimSpace(pack.Files[userImportPrivatePlugin+"/skills/"+name+"/SKILL.md"].Data))
			if asked := room.model.last(); reply.Answer == "" || asked == nil || !strings.Contains(userImportCallText(asked), text) {
				t.Fatalf("the import's %s ran without its own text: %+v", name, reply)
			}
		}
		for _, call := range build.model.asked() {
			requireNoPackText(t, "build1's model", userImportCallText(call), pack, lines)
		}
		requireSealed("once the import worked")
		if runs := readUserImportRuns(t, world); !maps.Equal(runs, started) {
			t.Fatalf("the pack's scripts ran %v in the end, want %v", runs, started)
		}
		// Dana leaves her two sessions while her desk still runs, whose daemon takes their last hooks
		beside.close(t)
		before.close(t)
		world.finishClose(ctx, t, closing, room, build)
		qualification.hold()
	})
}

// Keeps a session of the room's harness, which ends with the room.
func (self *userImportRoom) keepSession(session *userImportRoomSession) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.session = session
}

// Each request the room's model answered, in order.
func (self *userImportRoomModel) asked() []*sidecar.InferRequest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	requests := []*sidecar.InferRequest{}
	for _, call := range self.calls {
		requests = append(requests, call.Request)
	}
	return requests
}

// The last request the room's model answered, or nil.
func (self *userImportRoomModel) last() *sidecar.InferRequest {
	requests := self.asked()
	if len(requests) == 0 {
		return nil
	}
	return requests[len(requests)-1]
}
