//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-8 on computers that have no ur yet (user_inst_computer_test.go): Dana types install.sh's line and `ur setup`,
// and her next session of Claude Code is recorded. Her browser is a stand-in for xdg-open that keeps the address ur
// gave it, and claude is the recorded harness (user_inst_session_test.go) in the place its installer put the program.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// Where the browser stand-in keeps the address it was given.
	inst8Browser = "/tmp/browser"
	inst8Next    = "\ninstall.sh: Next: ur setup\ninstall.sh: ur checks for updates once a day: ur update --daily off turns that off.\n"
	inst8Help    = "ur setup is ur login, then ur install. Anything it does, those two do."
	inst8Write   = "Write these changes to 1 harness's files and seal them? "
	// What clears the terminal before each drawing of the checklist, and the last words of one.
	inst8Clear    = "\x1b[H\x1b[2J"
	inst8RowsKeys = "Esc cancel"
)

// A new computer with Claude Code on it and ur just installed by install.sh, as Dana reads it on ur.io. Answers what
// install.sh said.
func (self *userOffWorld) newInst8Computer(ctx context.Context, t testing.TB, name string) (*userOffComputer, string) {
	t.Helper()
	on := self.layOutInst8Computer(t, name)
	result, err := on.Install(ctx, self.release)
	if err != nil {
		t.Fatalf("install ur on the %s: %v\n%+v", name, err, result)
	}
	return on, result.Stdout
}

// The same computer before anything of ur's is on it.
func (self *userOffWorld) layOutInst8Computer(t testing.TB, name string) *userOffComputer {
	t.Helper()
	recorded, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	browser := "#!/bin/sh\nprintf '%s' \"$1\" > " + inst8Browser + ".part && mv " + inst8Browser + ".part " + inst8Browser + "\n"
	on := self.LayOut(t, name, computetest.FakeInstallByScript, &computer.Args{Lends: []string{recorded},
		Programs: map[string][]byte{"/usr/bin/xdg-open": []byte(browser)}}, inst1Claude)
	// she sits at a desktop, where ur opens her browser: with no display it would show a code to type elsewhere
	on.Env = append(on.Env, "DISPLAY=:0")
	claude := on.Harness.Programs[inst1Claude][0]
	program, err := on.Resolve(claude)
	if err == nil {
		err = os.Remove(on.Host(program))
	}
	if err == nil {
		err = on.Symlink(recorded, program)
	}
	if err == nil {
		err = on.Symlink(claude, on.Home()+userDocRecorded+"/"+inst1Claude)
	}
	if err != nil {
		t.Fatalf("put the recorded Claude Code on the %s: %v", name, err)
	}
	return on
}

// Dana answers the page the command at terminal opened in her browser, where it shows the terminal's code, and then her
// phone, where the waiting computer shows the terminal's number.
func (self *userOffComputer) browserSignIn(ctx context.Context, t testing.TB, terminal *computer.Terminal) {
	t.Helper()
	// what the terminal showed after heading, once it showed end after it
	after := func(heading string, ends ...string) string {
		t.Helper()
		self.Expect(ctx, t, terminal, heading)
		for _, end := range ends {
			self.Expect(ctx, t, terminal, end)
		}
		_, shown, _ := strings.Cut(terminal.Screen(), strings.ReplaceAll(heading, "\r\n", "\n"))
		return shown
	}
	code, _, _ := strings.Cut(strings.TrimSpace(after(inst7ConsentPrompt, "\r\n\r\n")), "\n")
	address := []byte{}
	if err := s5Wait(ctx, func() (err error) {
		address, err = self.ReadFile(inst8Browser)
		return err
	}); err != nil {
		t.Fatalf("the %s opened no browser: %v\n%s", self.Name, err, terminal.Screen())
	}
	if page := answerInst7Consent(ctx, t, self.World.userVariantWorld, self.Name, string(address), self.World.Credential, true); page != code {
		t.Fatalf("the page shows the code %q and the %s's terminal %q", page, self.Name, code)
	}
	after("Signed in to network " + inst7Label(ctx, t, self.World.userVariantWorld) + " on ")
	// the number and who lets the computer in, after which ur setup goes on
	self.Expect(ctx, t, terminal, strings.ReplaceAll(userTerminalWaitsWay, "\n", "\r\n"))
	number := userTerminalSafetyNumber(t, terminal.Screen(), userTerminalWaits)
	self.Binding = awaitUserStartSelectionBinding(ctx, t, self.networks, self.World.Network.NetworkId, self.Name)
	if userStart2Device(self.World.Phone.app, self.Binding.SidecarId) != nil {
		t.Fatalf("the phone lists the %s before Dana's yes there", self.Name)
	}
	request := openUserStart2Request(t, self.World.userVariantWorld, self.Binding.SidecarId, self.Binding.IdentityPublicKey)
	if request.SafetyNumber != number {
		t.Fatalf("the phone shows %s and the %s %s", request.SafetyNumber, self.Name, number)
	}
	decideUserStart2(ctx, t, self.World.userVariantWorld, request, sdk.SidecarDecisionApprove)
}

// Dana goes on with the rows the checklist at terminal checked, and says yes to its one preview, before which nothing
// of a harness's may be written. Answers the checklist, the preview and the rest of the screen.
func (self *userOffComputer) approveChecklist(ctx context.Context, t testing.TB, terminal *computer.Terminal) (string, string, string) {
	t.Helper()
	self.Expect(ctx, t, terminal, inst8RowsKeys)
	screen := terminal.Screen()
	checklist := screen[max(0, strings.LastIndex(screen, inst8Clear)):]
	files := inst8HarnessFiles(t, self)
	if err := terminal.Type(inst1KeyEnter); err != nil {
		t.Fatal(err)
	}
	self.Expect(ctx, t, terminal, inst7YesOrNo)
	shown := terminal.Screen()
	preview := shown[strings.LastIndex(shown, inst8RowsKeys):]
	if changed := userOffChanges(files, inst8HarnessFiles(t, self)); len(changed) != 0 {
		t.Fatalf("the %s's harness files changed before Dana's yes: %q", self.Name, changed)
	}
	self.Type(t, terminal, "y")
	_, rest, _ := strings.Cut(self.Finish(ctx, t, terminal, 0), inst8Write)
	return checklist, preview, rest
}

// The identity an edit's record keeps of each skill folder ur made: where it lies on this disk and when it was made there,
// which no two computers share.
var inst8FolderIdentity = regexp.MustCompile(`("(?:inode|birth_unix_nano)":)[1-9][0-9]*`)

// Every file Claude Code and ur's record of it keep on a computer, the harness's own sessions aside: its mode and its
// content, the device's own ids taken out.
func inst8HarnessFiles(t testing.TB, on *userOffComputer) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, root := range []string{on.Home() + "/.claude", on.Home() + "/.claude.json", on.Home() + "/.agents", on.State() + "/harness"} {
		maps.Copy(files, userOffFiles(t, on, root, func(name string) bool { return strings.Contains(name, "/sessions") }))
	}
	own := strings.NewReplacer()
	if on.Binding != nil {
		own = strings.NewReplacer(on.Binding.SidecarId.String(), "<device>", on.Binding.ClientId.String(), "<client>")
	}
	for name, seen := range files {
		mode, _, regular := strings.Cut(seen, " ")
		if !regular || strings.HasPrefix(seen, "-> ") {
			continue
		}
		data, err := on.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = mode + "\n" + inst8FolderIdentity.ReplaceAllString(own.Replace(string(data)), "$1<this computer's>")
	}
	return files
}

// files and seals without the telemetry pair the install drew, which no two computers share (DESIGN §16.18, owner
// decision 463): the loopback port and the token that Claude Code's settings name, and the hashes over what names them,
// each taken out only where it is the hash of what the computer holds. requireSealed holds the seal's own.
func (self *userOffComputer) withoutTelemetryPair(t testing.TB, files map[string]string, seals map[string]string) (map[string]string, map[string]string, *mcp.HarnessTelemetry) {
	t.Helper()
	ingest := sidecar.DefaultSidecarSettings().Ingest
	pair, err := mcp.ReadHarnessTelemetry(self.Host(self.State()), ingest.HarnessConfigByteCount)
	if err != nil || len(pair.Token) != 2*ingest.TelemetryTokenByteCount {
		t.Fatalf("the %s's telemetry pair: %v", self.Name, err)
	}
	seal := &mcp.HarnessSeal{}
	if err := json.Unmarshal([]byte(seals[inst1Claude]), seal); err != nil || seal.TelemetryPort != pair.Port {
		t.Fatalf("the %s's seal names the telemetry port %d, not %d: %v", self.Name, seal.TelemetryPort, pair.Port, err)
	}
	name := self.Home() + "/.claude/settings.json"
	settings, err := self.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	// a hash as the edits' record writes it
	hashed := func(data []byte) string {
		encoded, err := json.Marshal(sha256.Sum256(data))
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	own := []string{pair.Token, "<token>", seal.ConfigSha256, "<the config's hash>",
		hashed(settings), "<the settings' hash>", hashed([]byte(seals[inst1Claude])), "<the seal's hash>"}
	for _, file := range seal.Files {
		if file.Path == name {
			own = append(own, file.Sha256, "<the hash of ur's settings>")
		}
	}
	for _, before := range []string{"127.0.0.1:", `"port": `, `"telemetry_port": `, `"telemetry_port":`} {
		own = append(own, before+strconv.Itoa(pair.Port), before+"<port>")
	}
	replacer := strings.NewReplacer(own...)
	without := func(held map[string]string) map[string]string {
		left := map[string]string{}
		for name, text := range held {
			left[name] = replacer.Replace(text)
		}
		return left
	}
	return without(files), without(seals), pair
}

// ur doctor finds the harness's config as its seal has it. Whatever else doctor says of the computer is no matter here.
func (self *userOffComputer) requireSealed(ctx context.Context, t testing.TB, harness string) {
	t.Helper()
	result, err := self.Run(ctx, &computer.Command{Argv: []string{"ur", "doctor", "--dry-run"}, Env: self.Env})
	if err != nil {
		t.Fatalf("%s: ur doctor: %v", self.Name, err)
	}
	if !strings.Contains(result.Stdout, harness+" matches its seal and this release's skills") {
		t.Errorf("%s: ur doctor does not find %s as it is sealed:\n%s\n%s", self.Name, harness, result.Stdout, result.Stderr)
	}
}

// What Dana typed on the computer: every program that no other one started, as she would type it.
func (self *userOffComputer) typed() []string {
	commands, seen := []string{}, map[int]bool{}
	for _, exec := range self.Execs() {
		if exec.Parent == os.Getpid() && !seen[exec.Pid] {
			commands = append(commands, exec.String())
		}
		seen[exec.Pid] = true
	}
	return commands
}

// Dana's hosted network with her phone, and a release on ur.io, up to the shared close.
func runInst8(t *testing.T, act func(ctx context.Context, t testing.TB, world *userOffWorld, privacy *userVariantPrivacy, closing *caseClose)) {
	t.Helper()
	// the close's findings withhold the qualification
	qualification := newUserVariantRun(t, "INST-8", "default")
	closing := newCaseClose(t, "INST-8", nil)
	kit := newReleaseKit(t, 45)
	release := kit.promote(t, userDocRelease(t, kit, releaseKitFirst, nil))
	e2eTestEnv().Run(t, func(outer testing.TB) {
		// the world closes before the stores go, since the close reads the ledger then
		scope := &inst1Scope{TB: outer}
		defer scope.close()
		privacy := newUserVariantPrivacy(scope)
		world := newUserOffWorld(t, scope, kit, release, DefaultUserVariantSettings(userVariantHosted))
		world.run = qualification
		ctx, cancel := world.World.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		world.SignUp(ctx, scope)
		world.OpenDevices(ctx, scope)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))
		act(ctx, scope, world, privacy, closing)
		if scope.Failed() {
			scope.FailNow()
		}
		privacy.Check(ctx, scope)
		closing.finish(ctx, scope)
	})
	qualification.Complete()
}

// Two commands take a computer from no ur on it to its first recorded run, and ur setup does nothing the two commands
// it names don't: a second computer set up by those two ends the same.
func TestE2eUserInst8(t *testing.T) {
	runInst8(t, func(ctx context.Context, t testing.TB, world *userOffWorld, privacy *userVariantPrivacy, closing *caseClose) {
		// 1. install.sh leaves Dana with the command that goes on from it. The one line after it is §45.13's, on the
		// daily check for updates.
		laptop, said := world.newInst8Computer(ctx, t, "laptop")
		if !strings.HasSuffix(said, inst8Next) {
			t.Errorf("install.sh ends with something else than what to run next:\n%s", said)
		}
		if err := laptop.CheckRoot(laptop.RootSteps()...); err != nil {
			t.Error(err)
		}
		if networks, err := laptop.networks(ctx); err == nil {
			t.Fatalf("a fresh laptop runs a daemon: %+v", networks)
		}
		untouched := inst8HarnessFiles(t, laptop)

		// 2. ur setup, which signs in first.
		terminal := laptop.Open(ctx, t, "ur", "setup")
		laptop.Expect(ctx, t, terminal, inst8Intro+inst8StepOne)
		laptop.browserSignIn(ctx, t, terminal)

		// 3. The checklist follows by itself, and one yes sets Claude Code up.
		laptop.Expect(ctx, t, terminal, inst8StepTwo)
		checklist, preview, rest := laptop.approveChecklist(ctx, t, terminal)
		rows := inst1Rows(checklist)
		if !strings.Contains(checklist, "ur install found 1 harnesses on this computer. Pick the ones to set up:") || len(rows) != 1 ||
			rows[0].Name != inst1Claude || !rows[0].Checked || !strings.Contains(rows[0].Label, "not set up") {
			t.Errorf("the checklist does not offer Claude Code alone: %+v\n%s", rows, checklist)
		}
		if !strings.HasSuffix(preview, inst8Write+inst7YesOrNo) {
			t.Errorf("the preview asks something else:\n%s", preview)
		}
		if !strings.Contains(rest, "claude set up, sealed ") || !strings.Contains(rest, "start a new claude session to use ur") {
			t.Errorf("setup does not end with Claude Code set up:\n%s", rest)
		}
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		first, firstSeals := inst8HarnessFiles(t, laptop), userDocSeals(t, laptop)
		if !slices.Contains(userOffChanges(untouched, first), "changed "+laptop.Home()+"/.claude/settings.json") || len(firstSeals) != 1 || firstSeals[inst1Claude] == "" {
			t.Errorf("the setup left Claude Code as it was, with the seals %q: %q", firstSeals, userOffChanges(untouched, first))
		}

		// Dana's app makes her vault by itself, for the requests it decides
		awaitWorldMemberVault(ctx, t, world.Owner.Follower(), world.Network.MemberId())
		record := world.Record(ctx, t, laptop)
		script := userDocScript(privacy, "what Dana asked Claude Code")
		disturbed := world.run.DisturbDevice(t, world.userVariantWorld, 0, 1, userVariantPushOf(laptop.Name))
		laptop.Session(ctx, t, inst1Claude, script)
		// Holds: from a fresh computer to the first recorded run Dana typed two commands, and then her harness's own.
		if typed, want := laptop.typed(), []string{"sh -c curl -fsSL " + computetest.FakeReleaseScriptUrl + "/install.sh | sh", "ur setup", inst1Claude}; !slices.Equal(typed, want) {
			t.Errorf("Dana typed %q, want %q", typed, want)
		}
		if run := record.AwaitRun(ctx, t, inst1Claude, script); slices.Contains(run.Gaps, inst1GapConfigChanged) {
			t.Errorf("the first run reads as one of a changed config: %+v", run)
		}
		disturbed()

		// 4. The two commands by themselves, on a second new computer, with the same answers.
		second, _ := world.newInst8Computer(ctx, t, "second laptop")
		terminal = second.Open(ctx, t, "ur", "login")
		second.browserSignIn(ctx, t, terminal)
		second.Finish(ctx, t, terminal, 0)
		second.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		if again, _, _ := second.approveChecklist(ctx, t, second.Open(ctx, t, "ur", "install")); again != checklist {
			t.Errorf("ur install's checklist differs from ur setup's:\n%q\n%q", again, checklist)
		}
		if second.Binding.SidecarId == laptop.Binding.SidecarId || slices.Equal(second.Binding.IdentityPublicKey, laptop.Binding.IdentityPublicKey) {
			t.Error("the two laptops share a device")
		}
		other, seals := inst8HarnessFiles(t, second), userDocSeals(t, second)
		// each laptop's seal holds the settings that name its own telemetry pair
		for _, on := range []*userOffComputer{laptop, second} {
			on.requireSealed(ctx, t, inst1Claude)
		}
		first, firstSeals, pair := laptop.withoutTelemetryPair(t, first, firstSeals)
		other, seals, otherPair := second.withoutTelemetryPair(t, other, seals)
		if pair.Token == otherPair.Token {
			t.Error("the two laptops' installs drew one telemetry token")
		}
		for _, change := range userOffChanges(first, other) {
			_, name, _ := strings.Cut(change, " ")
			t.Errorf("by the two commands %s:\n%s\nby ur setup:\n%s", change, other[name], first[name])
		}
		if !maps.Equal(seals, firstSeals) {
			t.Errorf("the two laptops' seals are %q and %q", firstSeals, seals)
		}
		for _, settings := range [][]string{{"ur", "models"}, {"ur", "models", "settings"}} {
			if one, two := laptop.Do(ctx, t, 0, settings...), second.Do(ctx, t, 0, settings...); one != two {
				t.Errorf("%q on the two laptops:\n%s\n%s", settings, one, two)
			}
		}
		for _, on := range []*userOffComputer{laptop, second} {
			if userStart2Device(world.Phone.app, on.Binding.SidecarId) == nil {
				t.Errorf("the phone does not list the %s", on.Name)
			}
		}

		// Also: the help says what it is.
		if help := laptop.Do(ctx, t, 0, "ur", "setup", "--help"); !strings.Contains(help, inst8Help) {
			t.Errorf("ur setup --help says\n%s", help)
		}

		// What the shared close holds the case to: two laptops admitted by the phone, and one session in Dana's vault.
		screens := closing.Screens()
		screens.Showed("laptop", "ur setup", rest)
		screens.Says("laptop", "ur setup", "claude set up, sealed ", "start a new claude session to use ur")
		closing.Effects().Did(inst7RunEffect, script.SessionId)
		closing.Effects().Read(inst7RunEffect, func(ctx context.Context) ([]string, error) {
			runs, err := record.runs(ctx)
			keys := []string{}
			for _, run := range runs {
				keys = append(keys, run.key())
			}
			return keys, err
		})
		screens.Reads("phone", inst7RunView, func(ctx context.Context) (string, error) {
			runs, err := record.runs(ctx)
			var shown strings.Builder
			for _, run := range runs {
				shown.WriteString(run.key() + "\n" + strings.Join(run.Prompts, "\n") + "\n")
			}
			return shown.String(), err
		})
		screens.Says("phone", inst7RunView, script.SessionId, script.Prompt)
		closing.expect(&caseNetwork{
			network: world.Network, client: world.Owner.Follower().Client(),
			deviceNames: map[sidecar.Id]string{world.Owner.Sidecar().Identity().SidecarId: "first device", world.Phone.app.Core().Identity().SidecarId: "phone",
				laptop.Binding.SidecarId: laptop.Name, second.Binding.SidecarId: second.Name},
			draws:      map[string]int64{sidecar.QuotaMeterEvs: int64(len(script.Prompt))},
			statements: []string{"sidecar_admit by first device", "sidecar_admit by phone", "sidecar_admit by phone"},
		})
		expectInst7KeptAuthKeys(ctx, t, 2)
	})
}
