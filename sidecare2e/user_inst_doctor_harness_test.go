//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-22 and INST-25: ur doctor and the harnesses recorded on a computer, their sessions, their files and what a fix
// may change there.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Where the recorded harnesses are on a computer, out of the way of its PATH.
const userDocRecorded = "/recorded"

// A computer whose recorded harnesses run on it: this test binary, lent to it under each one's name. Sam has an account
// there too.
func (self *userDocWorld) NewRecorded(ctx context.Context, t testing.TB, name string, harnesses ...string) *userOffComputer {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	on := self.NewComputer(ctx, t, name, computetest.FakeInstallByScript, &computer.Args{Lends: []string{executable}, Others: []string{"sam"}}, harnesses...)
	for _, harness := range harnesses {
		if err := on.Symlink(executable, on.Home()+userDocRecorded+"/"+harness); err != nil {
			t.Fatal(err)
		}
	}
	return on
}

// Runs one session of a recorded harness in the person's home, to its end.
func (self *userOffComputer) Session(ctx context.Context, t testing.TB, harness string, script *inst1Script) *inst1Report {
	t.Helper()
	report := self.runSession(ctx, t, harness, script)
	if report.Error != "" {
		t.Fatalf("%s: the recorded %s session: %s", self.Name, harness, report.Error)
	}
	return report
}

// The same, whatever it came to.
func (self *userOffComputer) runSession(ctx context.Context, t testing.TB, harness string, script *inst1Script) *inst1Report {
	t.Helper()
	text, err := json.Marshal(script)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	result, err := self.Run(ctx, &computer.Command{Argv: []string{self.Home() + userDocRecorded + "/" + harness}, Env: append(slices.Clone(self.Env), inst1SessionEnv+"="+string(text))})
	report := &inst1Report{}
	if err == nil {
		err = json.Unmarshal([]byte(result.Stdout), report)
	}
	if err != nil || result.Exit != 0 {
		t.Fatalf("%s: the recorded %s session: %v\n%+v", self.Name, harness, err, result)
	}
	return report
}

// Dana's own record, as her phone reads what the computer writes of its sessions: the vault her yes to ur install made,
// or, where no ur install has run in her network yet, one that her first device opens.
func (self *userOffWorld) Record(ctx context.Context, t testing.TB, on *userOffComputer) *inst1World {
	t.Helper()
	vaultId, made := self.vault(ctx, t)
	if !made {
		var err error
		if vaultId, err = createWorldMemberVault(ctx, &WorldNetwork{T3Network: self.Network, Clients: []*sidecart3.T3Device{self.Owner}}); err != nil {
			t.Fatalf("open Dana's vault: %v", err)
		}
	}
	return &inst1World{userVariantWorld: self.userVariantWorld, VaultId: vaultId, Settings: DefaultInst1Settings(),
		Laptop: &inst1Laptop{userVariantNative: &userVariantNative{Name: on.Name, Binding: on.Binding}}}
}

// The vault Dana has by now, if she has one. A second one would take nothing: the member's vault is the earliest.
func (self *userOffWorld) vault(ctx context.Context, t testing.TB) (sidecar.Id, bool) {
	t.Helper()
	client := self.Owner.Follower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatalf("read the network's log to its head: %v", err)
	}
	acl, err := client.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	memberId, vaultIds := self.Network.MemberId(), []sidecar.Id{}
	for _, repoId := range acl.RepoIds() {
		if repo := acl.Repo(repoId); repo.GetKind() == protocol.RepoKind_REPO_KIND_VAULT && bytes.Equal(repo.GetOwnerMemberId(), memberId.Bytes()) {
			vaultIds = append(vaultIds, repoId)
		}
	}
	if 1 < len(vaultIds) {
		t.Fatalf("Dana has the vaults %s, where one device or another makes one", vaultIds)
	}
	if len(vaultIds) == 0 {
		return sidecar.Id{}, false
	}
	return vaultIds[0], true
}

// A session with one prompt and one call of ur's that only reads.
func userDocScript(privacy *userVariantPrivacy, kind string) *inst1Script {
	return &inst1Script{SessionId: server.NewId().String(), Prompt: "Split the parser " + privacy.Canary(kind), Tool: "evs_repos"}
}

// Puts ur in the harnesses from an install at /opt/ur alone, as they are where ur was there first.
func (self *userOffComputer) InstallOld(ctx context.Context, t testing.TB, harnesses ...string) {
	t.Helper()
	self.Do(ctx, t, 0, "sudo", "install", "-D", "-m", "0755", userDocUr, userDocOldUr)
	self.Do(ctx, t, 0, append([]string{"ur", "uninstall", "--yes"}, harnesses...)...)
	self.Do(ctx, t, 0, append([]string{userDocOldUr, "install", "--yes"}, harnesses...)...)
}

// The same, and then takes that ur away, as somebody does who moves ur.
func (self *userOffComputer) InstallFromOld(ctx context.Context, t testing.TB, harnesses ...string) {
	t.Helper()
	self.InstallOld(ctx, t, harnesses...)
	self.Do(ctx, t, 0, "sudo", "rm", "-r", "/opt/ur")
}

// The person's files of the harnesses' and ur's skills there: everything of the home but ur's own state, the sessions a
// harness keeps and what git has.
func userDocHarnessFiles(t testing.TB, on *userOffComputer) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, folder := range []string{".claude", ".codex", ".agents", ".gemini"} {
		if on.Exists(on.Home() + "/" + folder) {
			maps.Copy(files, userOffFiles(t, on, on.Home()+"/"+folder, func(name string) bool { return strings.Contains(name, "/sessions") }))
		}
	}
	data, err := on.ReadFile(on.Home() + "/.claude.json")
	if err != nil {
		t.Fatal(err)
	}
	files[on.Home()+"/.claude.json"] = string(data)
	return files
}

// Each harness's seal, by its name.
func userDocSeals(t testing.TB, on *userOffComputer) map[string]string {
	t.Helper()
	found, unreadable, err := mcp.ReadHarnessSeals(on.Host(on.State()), sidecar.DefaultSidecarSettings().Ingest.HarnessConfigByteCount)
	if err != nil || unreadable != 0 {
		t.Fatalf("%s: read the seals: %d unreadable, %v", on.Name, unreadable, err)
	}
	seals := map[string]string{}
	for _, seal := range found {
		data, err := json.Marshal(seal)
		if err != nil {
			t.Fatal(err)
		}
		seals[seal.Harness] = string(data)
	}
	return seals
}

// Changes one file of the person's as they would in an editor.
func (self *userOffComputer) Edit(t testing.TB, name string, old string, new string) {
	t.Helper()
	data, err := self.ReadFile(self.Home() + "/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), old) != 1 {
		t.Fatalf("%s: %s does not hold %q once:\n%s", self.Name, name, old, data)
	}
	info, err := os.Stat(self.Host(self.Home() + "/" + name))
	if err != nil {
		t.Fatal(err)
	}
	if err := self.WriteFile(self.Home()+"/"+name, []byte(strings.Replace(string(data), old, new, 1)), info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
}

var userDocAllow = regexp.MustCompile(`"allow":\s*\[\s*"Read"`)

// Lets every session of Claude Code call one of ur's tools unasked, by a rule of the person's own. Answers its line.
func (self *userOffComputer) AllowUr(t testing.TB) int {
	t.Helper()
	const file = ".claude/settings.json"
	data, err := self.ReadFile(self.Home() + "/" + file)
	if err != nil {
		t.Fatal(err)
	}
	at := userDocAllow.FindIndex(data)
	if at == nil {
		t.Fatalf("%s: %s has no rule of the person's:\n%s", self.Name, file, data)
	}
	allow := string(data[at[0]:at[1]])
	self.Edit(t, file, allow, allow+`, "`+userDocRule+`"`)
	return 1 + strings.Count(string(data[:at[1]]), "\n")
}

const userDocRule = "mcp__ur__evs_repos"

// The prompt of a session whose hooks nobody trusted.
const userDocUntold = "a prompt no hook told"

// As much of the daemon's own log as a failure shows.
const userDocLogTail = 4096

// Holds that a doctor's run wrote nowhere but in the harnesses' files and the seals.
func requireUserDocWrote(t testing.TB, on *userOffComputer, daemons map[int]bool, from int) {
	t.Helper()
	for _, write := range on.Writes()[from:] {
		if daemons[write.Pid] || userOffUnitAsked(&write) || slices.ContainsFunc([]string{on.Home() + "/.claude", on.Home() + "/..claude.json.ur-install-", on.Home() + "/.codex", on.Home() + "/.agents", on.State() + "/harness"}, func(start string) bool {
			return strings.HasPrefix(write.Path, start)
		}) {
			continue
		}
		t.Errorf("%s: ur doctor asked for %s %s", on.Name, write.Kind, write.Path)
	}
}

// Waits until the computer's daemon has seen a session of the harness that called a tool of ur's.
func (self *userOffComputer) AwaitToolsSeen(ctx context.Context, t testing.TB, harness string) {
	t.Helper()
	ctx, cancel := userOffStep(ctx)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		var activity struct {
			Sources map[string]struct {
				ToolMillis int64 `json:"tool_millis"`
				HookMillis int64 `json:"hook_millis"`
			} `json:"sources"`
		}
		if err := self.call(ctx, "status.hooks", struct{}{}, &activity); err != nil {
			return err
		}
		if seen := activity.Sources[harness]; seen.ToolMillis == 0 {
			return fmt.Errorf("it has seen %+v", activity.Sources)
		}
		return nil
	}); err != nil {
		words, _ := self.ReadFile(userDocUnits + "/ur@default.service.log")
		t.Fatalf("%s: the record of the %s session: %v\nits daemon says\n%s", self.Name, harness, err, words[max(0, len(words)-userDocLogTail):])
	}
}

const (
	userDocCodexOld = "codex: ur's hooks name /opt/ur/bin/ur, which is gone, not /usr/local/bin/ur"
	userDocHooksOff = "Open codex and trust ur's hooks in /hooks. Sessions have used ur tools without hook events."
)

// ur moved after Codex had it, Claude Code's MCP entry was edited, an older release's skill lies in ~/.agents, and a
// rule of Dana's allows ur's tools. One approval writes ur's own entries and the skill back as ur install does; the rule
// is hers, and taints Claude Code's runs until she takes it out.
func TestE2eUserInst22(t *testing.T) {
	unshown := map[string]string{userDocUntold: "no hook told ur of it, so the record has the session's call and not its prompt"}
	runUserDoc(t, &userDocCase{Name: "INST-22", Host: 122, Variants: []string{"default"}, Unshown: unshown, Act: func(ctx context.Context, t testing.TB, world *userDocWorld, privacy *userVariantPrivacy) {
		on := world.NewRecorded(ctx, t, "laptop", "claude", "codex")
		world.Enroll(ctx, t, on, "claude", "codex")
		record := world.Record(ctx, t, on)
		address := world.Push(ctx, t, on, privacy.Canary("a file of the repo")+"\n")
		healthy, seals := userDocHarnessFiles(t, on), userDocSeals(t, on)
		on.DoctorWithoutHost(ctx, t, world.run)
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))

		on.InstallFromOld(ctx, t, "codex")
		on.Edit(t, ".claude.json", `"command": "`+userDocUr+`"`, `"command": "`+on.Home()+`/bin/my-ur"`)
		skill := on.Home() + "/.agents/skills/" + sidecar.SkillName + "/SKILL.md"
		text, err := on.ReadFile(skill)
		if err != nil {
			t.Fatal(err)
		}
		// an older release said less
		on.Edit(t, ".agents/skills/"+sidecar.SkillName+"/SKILL.md", string(text[strings.LastIndex(string(text), "\n\n")+1:]), "")
		line := on.AllowUr(t)
		rule := fmt.Sprintf("%s/.claude/settings.json:%d allows ur's tools. Yours to remove. It makes runs tainted.", on.Home(), line)
		wrong := userDocHarnessFiles(t, on)

		// 1. Every problem with its fix, and a no changes nothing.
		var screen string
		requireUserOffIdle(t, on, "ur doctor and a no", func() { screen = on.Doctor(ctx, t, 1, userOffAnswer{"Apply these 2 fixes? [y/N] ", "n"}) })
		fails := []string{rule, "claude: ur's entries or skills changed", userDocCodexOld + "; not this release's skill: " + skill}
		requireUserDocFails(t, on, screen, fails...)
		for _, harness := range []string{"claude", "codex"} {
			if strings.Count(screen, "\nRestore "+harness+" from ur install's template and check the seal.\n") != 1 {
				t.Errorf("the preview does not restore %s once:\n%s", harness, screen)
			}
		}

		// 2. One yes, and both are as ur install left them. Her rule is still there.
		daemons, writes := on.daemons(t), len(on.Writes())
		screen = on.Doctor(ctx, t, 1, userOffAnswer{"Apply these 2 fixes? [y/N] ", "y"})
		requireUserDocSays(t, on, screen, "✓ Fixed "+fails[1], "✓ Fixed "+fails[2])
		requireUserDocWrote(t, on, daemons, writes)
		settings := on.Home() + "/.claude/settings.json"
		healthyButRule := maps.Clone(healthy)
		healthyButRule[settings] = wrong[settings]
		if changes := userOffChanges(healthyButRule, userDocHarnessFiles(t, on)); len(changes) != 0 {
			t.Errorf("the fix wrote other than ur install: %q", changes)
		}
		if now := userDocSeals(t, on); !maps.Equal(now, seals) {
			t.Errorf("the seals are %q, want %q", now, seals)
		}
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 1), rule)

		// Also: a Codex session whose hooks nobody trusted yet calls ur's tools, and doctor says where to trust them.
		silent := userDocScript(privacy, userDocUntold)
		silent.Tool = "evs_write"
		written := privacy.Canary("what Codex wrote")
		silent.Args = map[string]any{"repo": path.Base(strings.Replace(address, "id:", "", 1)), "path": "from-codex.md", "content": written, "base_version": 0}
		if report := on.Session(ctx, t, "codex", silent); len(report.Hooks) != 0 || len(report.Skipped) == 0 {
			t.Errorf("an untrusted Codex ran hooks: %+v", report)
		}
		world.Wrote(t, on, address, "from-codex.md", written)
		// a session no hook named is one run all the same, by its one call
		world.closing.Effects().Did(inst7RunEffect, "ur/"+silent.Tool)
		// a run no hook ends is over when the daemon stops
		on.Do(ctx, t, 0, "systemctl", "--user", "restart", "ur@default.service")
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		on.AwaitToolsSeen(ctx, t, "codex")
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 1), rule, userDocHooksOff)

		// 3. Codex records untainted; Claude Code does once the rule is gone.
		on.Session(ctx, t, "codex", &inst1Script{Trust: true})
		script := userDocScript(privacy, "a prompt to Codex")
		on.Session(ctx, t, "codex", script)
		world.Ran(script)
		if run := record.AwaitRun(ctx, t, "codex", script); slices.Contains(run.Gaps, inst1GapConfigChanged) {
			t.Errorf("the restored Codex's run is tainted: %+v", run)
		}
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 1), rule)
		script = userDocScript(privacy, "a prompt to Claude Code")
		on.Session(ctx, t, "claude", script)
		world.Ran(script)
		if run := record.AwaitRun(ctx, t, "claude", script); !slices.Contains(run.Gaps, inst1GapConfigChanged) {
			t.Errorf("Claude Code's run under Dana's rule is not tainted: %+v", run)
		}
		on.Edit(t, ".claude/settings.json", `, "`+userDocRule+`"`, "")
		screen = on.DoctorIdle(ctx, t, 0)
		requireUserDocFails(t, on, screen)
		requireUserDocSays(t, on, screen, "✓ claude matches its seal and this release's skills", "✓ codex matches its seal and this release's skills")
		if now := userDocHarnessFiles(t, on)[settings]; now != healthy[settings] {
			t.Errorf("Claude Code's settings are not as before the rule: %s", now)
		}
		script = userDocScript(privacy, "a later prompt to Claude Code")
		on.Session(ctx, t, "claude", script)
		world.Ran(script)
		if run := record.AwaitRun(ctx, t, "claude", script); slices.Contains(run.Gaps, inst1GapConfigChanged) {
			t.Errorf("Claude Code's run without the rule is tainted: %+v", run)
		}
	}})
}

// INST-22's Team: acme begins to require fail-closed hooks after Sam set Codex up on his desktop. ur doctor fails the
// fail-open entries and, with the daemon up, writes the fail-closed form ur install would.
func TestE2eUserInst22Team(t *testing.T) {
	const prompt = "a prompt under acme's rule"
	unshown := map[string]string{prompt: "it is in Sam's own vault, which he has no second device to read with"}
	runUserDoc(t, &userDocCase{Name: "INST-22-team", Host: 132, Variants: []string{"default"}, Unshown: unshown, Act: func(ctx context.Context, t testing.TB, world *userDocWorld, privacy *userVariantPrivacy) {
		team, _, invite, ben, side := inst9Acme(ctx, t, &inst7World{userVariantWorld: world.userVariantWorld})
		acme := &userDocWorld{userOffWorld: &userOffWorld{userVariantWorld: side, kit: world.kit, release: world.release, t: world.t}, closing: world.closing}
		on := acme.NewRecorded(ctx, t, "desktop", "codex")
		on.SignIn(ctx, t, "--invite="+invite.Link)
		request := approveUserJoin(ctx, t, newCasePerson(world.closing, "ben", nil), "Ben's phone", ben.app, on.Binding.IdentityPublicKey)
		anchor, err := ben.app.Core().LogAnchor()
		if err != nil {
			t.Fatal(err)
		}
		number, err := sidecar.SafetyNumber(anchor.GenesisSha256, bridge.SigningKeyHash(on.Binding.IdentityPublicKey))
		if err != nil {
			t.Fatal(err)
		}
		world.closing.Screens().Showed("Ben's phone", "the request of Sam's desktop", request.SafetyNumber)
		world.closing.Screens().Says("Ben's phone", "the request of Sam's desktop", number)
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		names := map[sidecar.Id]string{ben.app.Core().Identity().SidecarId: "Ben's phone", on.Binding.SidecarId: "Sam's desktop"}
		for _, member := range team.Members() {
			for _, device := range member.Devices() {
				names[device.Sidecar().Identity().SidecarId] = map[bool]string{true: "acme's first device", false: "Ben's computer"}[member == team.Owner]
			}
		}
		world.others = append(world.others, &caseNetwork{network: side.Network, client: ben.app.Core().ConfigFollower().Client(), deviceNames: names,
			// acme's settings are a file its first device writes, sealed, so the case knows no size of it
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: []string{
				"repo_create(directory) by acme's first device", "member_admit by acme's first device", "sidecar_admit by acme's first device",
				"admin_set by acme's first device", "sidecar_admit by Ben's computer", "repo_create(vault) by Ben's phone",
				"member_admit by acme's first device", "sidecar_admit by Ben's phone",
			}})
		on.Do(ctx, t, 0, "ur", "install", "--yes", "codex")
		on.DoctorWithoutHost(ctx, t, world.run)
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))
		hooks := on.Home() + "/.codex/hooks.json"
		if data, err := on.ReadFile(hooks); err != nil || strings.Contains(string(data), mcp.HarnessHookRequiredFlag) {
			t.Fatalf("Codex is not set up fail-open: %v\n%s", err, data)
		}

		required := true
		if filed, err := team.Owner.Devices()[0].Sidecar().SaveServiceSettings(ctx, &sidecar.ServiceSettingsChange{RecordRequired: &required}, sidecar.SidecarActConfirmed); err != nil || !filed.RecordRequired {
			t.Fatalf("acme's owner could not require recording: %+v, %v", filed, err)
		}
		if err := s5Wait(ctx, func() error {
			if words := on.Do(ctx, t, 0, "ur", "status"); !strings.Contains(words, "record_required on: ur install writes fail-closed hooks") {
				return fmt.Errorf("ur status says\n%s", words)
			}
			return nil
		}); err != nil {
			t.Fatalf("the requirement on Sam's desktop: %v", err)
		}

		const fails = "codex: a Team requires fail-closed hooks"
		daemons, writes := on.daemons(t), len(on.Writes())
		screen := on.Doctor(ctx, t, 0, userOffAnswer{"Apply this fix? [y/N] ", "y"})
		requireUserDocFails(t, on, screen, fails)
		requireUserDocSays(t, on, screen, "✓ Fixed "+fails)
		requireUserDocWrote(t, on, daemons, writes)
		data, err := on.ReadFile(hooks)
		if err != nil {
			t.Fatal(err)
		}
		if commands, closed := strings.Count(string(data), userDocUr+" "), strings.Count(string(data), mcp.HarnessHookRequiredFlag); commands == 0 || commands != closed {
			t.Errorf("%d of ur's %d hook commands are fail-closed:\n%s", closed, commands, data)
		}
		requireUserDocFails(t, on, on.DoctorIdle(ctx, t, 0))
		// and it is ur install's own form, which then has nothing to write
		if words := on.Do(ctx, t, 0, "ur", "install", "--dry-run", "codex"); !strings.HasSuffix(words, "\ncodex: nothing to change\n") {
			t.Errorf("ur install would still change Codex:\n%s", words)
		}
		// the hooks run with the daemon up, and stop the session without it
		on.Session(ctx, t, "codex", &inst1Script{Trust: true})
		on.Session(ctx, t, "codex", userDocScript(privacy, prompt))
		daemon := func(verb string) {
			on.Do(ctx, t, 0, "systemctl", "--user", verb, "ur@default.service")
		}
		daemon("stop")
		if stopped := on.runSession(ctx, t, "codex", userDocScript(privacy, prompt)); !strings.Contains(stopped.Error, " hook of "+hooks) ||
			!strings.Contains(stopped.Error, "exit status 2") || stopped.Result != nil {
			t.Errorf("Codex went on with no daemon to record it: %+v", stopped)
		}
		daemon("start")
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		on.Session(ctx, t, "codex", userDocScript(privacy, prompt))
	}})
}

// A job on Dana's build machine runs ur doctor with no terminal: --dry-run and no flag at all report and change nothing,
// --yes mends Codex's entries, and the exit status says whether anything is still wrong, which a note never does.
func TestE2eUserInst25(t *testing.T) {
	stamp := &computetest.FakeReleaseUrArgs{Harnesses: []string{"claude", "codex", "grok", "gemini"}}
	runUserDoc(t, &userDocCase{Name: "INST-25", Host: 125, Variants: []string{"default"}, Stamp: stamp, Act: func(ctx context.Context, t testing.TB, world *userDocWorld, _ *userVariantPrivacy) {
		on := world.SetUp(ctx, t, "build machine", computetest.FakeInstallByScript, "claude", "codex")
		if err := on.Harness.Install(&computetest.FakeHomeHarness{Name: "gemini", Form: computetest.FakeHomeNpm, Version: "0.9.0", Configured: true}); err != nil {
			t.Fatal(err)
		}
		healthy := userDocHarnessFiles(t, on)
		on.DoctorWithoutHost(ctx, t, world.run)
		on.InstallFromOld(ctx, t, "codex")
		const note = "· gemini is found and not set up. Run ur install gemini."

		// 1 and 2. The same report, and nothing changes.
		report := func(exit int, args ...string) string {
			screen := on.Do(ctx, t, exit, append([]string{"ur", "doctor"}, args...)...)
			t.Logf("ur doctor %q: exit %d\n%s", args, exit, screen)
			userDocShowed(on, userDocScreen, screen)
			return screen
		}
		var dry, silent string
		requireUserOffIdle(t, on, "ur doctor --dry-run", func() { dry = report(1, "--dry-run") })
		requireUserOffIdle(t, on, "ur doctor in a job", func() { silent = report(1) })
		if dry != silent {
			t.Errorf("without a terminal ur doctor says\n%s\nand --dry-run\n%s", silent, dry)
		}
		requireUserDocFails(t, on, dry, userDocCodexOld)
		requireUserDocSays(t, on, dry, note, "· Use a terminal for interactive ur setup.")
		if proposed := userDocSection(dry, userDocProposed); len(proposed) == 0 || proposed[0] != "Restore codex from ur install's template and check the seal." ||
			!strings.Contains(dry, "\n1 fix.\n") || strings.Contains(dry, "[y/N]") {
			t.Errorf("the report does not end with its one fix:\n%s", dry)
		}

		// 3. --yes prints the same preview and applies it; gemini stays a note.
		daemons, writes := on.daemons(t), len(on.Writes())
		done := report(0, "--yes")
		preview, _, _ := strings.Cut(dry, "\n1 fix.\n")
		if !strings.HasPrefix(done, preview+"\n1 fix.\n") {
			t.Errorf("ur doctor --yes does not print the preview:\n%s", done)
		}
		requireUserDocSays(t, on, done, note, "✓ Fixed "+userDocCodexOld)
		requireUserDocWrote(t, on, daemons, writes)
		if changes := userOffChanges(healthy, userDocHarnessFiles(t, on)); len(changes) != 0 {
			t.Errorf("ur doctor --yes wrote other than ur install: %q", changes)
		}
		requireUserOffIdle(t, on, "ur doctor once mended", func() { done = report(0) })
		requireUserDocFails(t, on, done)
		requireUserDocSays(t, on, done, note)

		// Also: a fix that fails is named, the others are applied, and the status says so.
		on.InstallFromOld(ctx, t, "codex")
		wrong := userDocHarnessFiles(t, on)
		open := on.State() + "/sidecar.json"
		on.Do(ctx, t, 0, "chmod", "0644", open)
		refusal, err := on.Refuse(&computer.Refusal{Path: on.Home() + "/.codex/", Error: "EACCES"})
		if err != nil {
			t.Fatal(err)
		}
		failed := report(1, "--yes")
		if !strings.Contains(failed, "\n  ✗ "+userDocCodexOld+". Fix failed. ") {
			t.Errorf("ur doctor does not name the fix that failed:\n%s", failed)
		}
		requireUserDocSays(t, on, failed, "✓ Fixed "+open+" is open to others.")
		if refusal.Acted() == 0 {
			t.Error("ur doctor wrote nothing into ~/.codex")
		}
		if changes := userOffChanges(wrong, userDocHarnessFiles(t, on)); len(changes) != 0 {
			t.Errorf("a fix that failed left %q", changes)
		}
		if info, err := os.Stat(on.Host(open)); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, %v", open, info.Mode(), err)
		}
		on.ClearFaults()
		report(0, "--yes")
		if changes := userOffChanges(healthy, userDocHarnessFiles(t, on)); len(changes) != 0 {
			t.Errorf("the second ur doctor --yes wrote other than ur install: %q", changes)
		}
	}})
}
