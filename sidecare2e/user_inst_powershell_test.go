//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-19 (INTEGRATION.md 10.10): uninstall.ps1 over a Windows account's folders, run by the PowerShell that
// UR_E2E_PWSH names, which the worker's image lacks. The script is ur.io's own, unchanged, and so is ur, which takes
// itself to be on Windows. What Windows would answer is written in PowerShell too, in testdata/inst19: schtasks and reg
// as programs, and the registry, the Authenticode check and user32.dll in the person's profile. The computer's record of
// what ran and windows.log are what they were asked.
//
// It is Linux underneath, and these stay for the runs on real Windows before each release (DESIGN-COMPUTE §18):
//
//	paths        a \ in one is a / (computer.Windows), but a path .NET puts together has / in it, so the person's PATH
//	             entry is %LOCALAPPDATA%/Programs/URnetwork, with /, and there is no drive letter; ur makes no folder
//	             whose name follows a \, so its native-host folder is there before ur install-daemon
//	registry     HKCU: is a drive of the profile's over a file, without a key's own rights, and there is no HKLM:
//	signatures   the stand-in reads one of the test's own at a file's end; no certificate or chain is looked at
//	schtasks     an exit code has eight bits, so /HRESULT's 0x80070002 is 2; a task starts from /Run alone, not at a logon
//	running .exe Linux removes the file of a running program and Windows refuses it: what is held here is that ur's task
//	             is ended before the script takes ur.exe away
//	rights       no ACL and no UAC: what is held is that nothing outside the person's own folders is asked for
//	PowerShell   7, where a Windows computer starts with 5.1; -ExecutionPolicy is taken and means nothing, since Linux
//	             has no such policy

package sidecare2e

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Windows' own programs and what its PowerShell has, as far as uninstall.ps1 and ur ask.
var (
	//go:embed testdata/inst19/hive.ps1
	inst19Hive []byte
	//go:embed testdata/inst19/profile.ps1
	inst19Profile []byte
	//go:embed testdata/inst19/reg.ps1
	inst19Reg []byte
	//go:embed testdata/inst19/schtasks.ps1
	inst19Schtasks []byte
)

const (
	// The script as ur.io's page names it.
	inst19Script = computetest.FakeReleaseScriptUrl + "/uninstall.ps1"
	// The process of the default instance's task, while it runs.
	inst19TaskProcess = "/run/user/1000/tasks/URnetwork/ur-default.pid"
	inst19Task        = `\URnetwork\ur-default`
	inst19Log         = "/run/user/1000/windows.log"
	// Read-Host's own ": " follows a question of the script's.
	inst19RemoveQuestion = "Remove ur from this computer? [y/N]: "
	inst19DataQuestion   = "Also delete ur's data on this computer? [y/N]: "
	// The signer uninstall.ps1 looks for, and one whose name only starts as ur's does.
	inst19Signer = "CN=URnetwork, O=URnetwork, L=San Francisco, S=California, C=US"
	inst19Other  = "CN=URnetwork Tools, O=Example Tools LLC, C=US"
	// The zip unpacked whole where its README.txt says ur's .exe files go: %s is its address.
	inst19Unpack = `Invoke-WebRequest %s -OutFile ur.zip; Expand-Archive ur.zip -DestinationPath "$env:LOCALAPPDATA\Programs\URnetwork"; Remove-Item ur.zip`
	// The entry README.txt has the person add to their PATH, with Linux's separator.
	inst19PathEntry = "%LOCALAPPDATA%/Programs/URnetwork"
	// The person's PATH without it: another folder of theirs, one of Windows' and one in quotes, and an empty entry.
	inst19Path = `%USERPROFILE%\bin;%SystemRoot%\System32;;"C:\My Tools"`
	// The task another program has, by a name like ur's.
	inst19OtherTask = "/run/user/1000/tasks/Example/ur-default"
)

// The browsers whose registrations ur install-daemon writes, by their keys below HKCU:\Software.
var inst19Browsers = []string{`Google\Chrome`, "Chromium", `Microsoft\Edge`, `BraveSoftware\Brave-Browser`}

// The key of a browser's registration of ur, below HKEY_CURRENT_USER.
func inst19Key(browser string) string {
	return `Software\` + browser + `\NativeMessagingHosts\network.ur.ur`
}

// The PowerShell the run was given. A run without one is not a pass.
func inst19PowerShell(t *testing.T) string {
	t.Helper()
	program := os.Getenv("UR_E2E_PWSH")
	if program == "" {
		t.Skip("not run: uninstall.ps1 needs PowerShell, which the worker's image lacks: UR_E2E_PWSH names none")
	}
	if result, err := exec.CommandContext(t.Context(), program, "-NoLogo", "-NoProfile", "-Command", "$PSVersionTable.PSVersion.ToString()").CombinedOutput(); err != nil {
		t.Fatalf("UR_E2E_PWSH names %s, which does not run: %v\n%s", program, err, result)
	}
	return program
}

// How the person gives PowerShell a line.
func inst19Shell(words string) []string {
	return []string{"pwsh", "-NoLogo", "-Command", words}
}

// How the guide has the person run a copy of uninstall.ps1 they saved (38.14).
func inst19Saved(options ...string) []string {
	return append([]string{"pwsh", "-NoLogo", "-ExecutionPolicy", "Bypass", "-File", `.\uninstall.ps1`}, options...)
}

// A program with a signature of the test's own at its end, which the profile's Get-AuthenticodeSignature reads. A
// program cut short has lost it, as one of Windows' has, whose signature is at its end too.
func inst19Sign(program []byte, signer string) []byte {
	return fmt.Appendf(slices.Clip(program), "\nauthenticode %x %s\n", sha256.Sum256(program), signer)
}

// The release with the Windows zip, whose ur takes a Windows account's folders and Task Scheduler and has the
// extension's id. It has no other archive, since nobody here has another system.
func inst19Release(t *testing.T, kit *releaseKit) *computetest.FakeRelease {
	t.Helper()
	script, err := kit.Ur.Script("uninstall.ps1")
	if err != nil {
		t.Fatal(err)
	}
	pair := kit.pair(t, 1)
	program, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{Version: releaseKitFirst, Pair: pair, Goos: "windows", ChromeIds: []string{userDocExtension}})
	if err != nil {
		t.Fatal(err)
	}
	program.Ur = inst19Sign(program.Ur, inst19Signer)
	data, err := computetest.NewFakeReleasePackage(t.Context(), &computetest.FakeReleasePackageArgs{
		Form: computetest.FakeReleaseZip, Version: releaseKitFirst, Goos: "windows", Goarch: runtime.GOARCH, Program: program})
	if err != nil {
		t.Fatal(err)
	}
	release, err := computetest.NewFakeRelease(&computetest.FakeReleaseArgs{Version: releaseKitFirst, Pair: pair, Signed: time.Now().Add(-time.Hour).UTC().Truncate(time.Second),
		Files: map[string][]byte{"uninstall.ps1": script, inst19Zip(releaseKitFirst): data}})
	if err != nil {
		t.Fatal(err)
	}
	return kit.promote(t, release)
}

func inst19Zip(version string) string {
	return computetest.FakeReleaseArtifactName(version, computetest.FakeReleaseZip, "windows", runtime.GOARCH)
}

// The folders of a Windows account's PATH, ur's before the person's own, and PowerShell's and Linux's last.
func inst19Folders(on *userOffComputer, args *computer.Args) []string {
	return slices.Concat([]string{on.Programs(), "/Windows/System32", on.Home() + "/bin"}, args.Lends, []string{"/usr/bin", "/bin"})
}

// Where ur's zip is unpacked.
func (self *userOffComputer) Programs() string {
	return self.Home() + "/AppData/Local/Programs/URnetwork"
}

// Whether a file is PowerShell's own, which it writes whatever it runs: its caches and its pipe, or the record of what
// the stand-ins were asked. No other computer has them.
func (self *userOffComputer) shellKeeps(name string) bool {
	if !self.windows() {
		return false
	}
	return slices.ContainsFunc([]string{self.Home() + "/.cache", self.Home() + "/.local/share"}, func(folder string) bool {
		return name == folder || name == folder+"/powershell" || strings.HasPrefix(name, folder+"/powershell/")
	}) || strings.HasPrefix(name, "/tmp/CoreFxPipe_PSHost.") || name == inst19Log
}

// A value of the account's registry, as testdata/inst19/hive.ps1 keeps it.
type inst19Value struct {
	Kind string `json:"kind"`
	Data string `json:"data"`
}

// The account's registry: each key's values by the key's path below HKEY_CURRENT_USER.
func (self *userOffComputer) Hive(t testing.TB) map[string]map[string]inst19Value {
	t.Helper()
	data, err := self.ReadFile(self.Home() + "/NTUSER.DAT")
	if err != nil {
		t.Fatalf("%s: %v", self.Name, err)
	}
	hive := map[string]map[string]inst19Value{}
	if err := json.Unmarshal(data, &hive); err != nil {
		t.Fatalf("%s: its registry: %v\n%s", self.Name, err, data)
	}
	return hive
}

// Has the person, or another program of theirs, set one value of the account's registry.
func (self *userOffComputer) SetValue(t testing.TB, key string, name string, value inst19Value) {
	t.Helper()
	hive := map[string]map[string]inst19Value{}
	if self.Exists(self.Home() + "/NTUSER.DAT") {
		hive = self.Hive(t)
	}
	if hive[key] == nil {
		hive[key] = map[string]inst19Value{}
	}
	hive[key][name] = value
	data, err := json.Marshal(hive)
	if err == nil {
		err = self.WriteFile(self.Home()+"/NTUSER.DAT", data, 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Says where a browser's registration leads: the account's default value of its key.
func (self *userOffComputer) Register(t testing.TB, browser string, manifest string) {
	t.Helper()
	self.SetValue(t, inst19Key(browser), "", inst19Value{Kind: "String", Data: manifest})
}

// A Windows account of Dana's with PowerShell, another program's task, registration and ur.exe, and no ur yet.
func (self *userOffWorld) LayOutWindows(t testing.TB, power string, name string) *userOffComputer {
	t.Helper()
	program := func(script []byte) []byte { return append([]byte("#!"+power+" -NoProfile\n"), script...) }
	// ur gives a program of the system's few of its own variables, so this one says itself that its PowerShell asks nobody
	quiet := []string{"POWERSHELL_TELEMETRY_OPTOUT=1", "POWERSHELL_UPDATECHECK=Off", "DOTNET_EnableDiagnostics=0"}
	schtasks := []byte("#!/bin/sh\nexport " + strings.Join(quiet, " ") + "\nexec '" + power + "' -NoProfile /usr/lib/computer/schtasks.ps1 \"$@\"\n")
	on := self.LayOut(t, name, computetest.FakeInstallByScript, &computer.Args{Family: computer.Windows, Lends: []string{path.Dir(power)}, Programs: map[string][]byte{
		// ur asks for it by its name alone, which Windows completes
		"/Windows/System32/schtasks.exe": schtasks, "/Windows/System32/schtasks": schtasks, "/Windows/System32/reg": program(inst19Reg),
		"/usr/lib/computer/hive.ps1": inst19Hive, "/usr/lib/computer/schtasks.ps1": inst19Schtasks,
	}}, "claude")
	on.Env = append(append(on.Env, "SystemRoot=/Windows"), quiet...)
	for file, data := range map[string]string{
		on.Home() + "/.config/powershell/profile.ps1": string(inst19Profile),
		on.Home() + "/bin/ur.exe":                     "#!/bin/sh\necho 'ur, a tool of another vendor'\n",
		inst19OtherTask:                               `"C:\Example\sync.exe" --quiet`,
	} {
		if err := on.WriteFile(file, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	on.SetValue(t, "Environment", "Path", inst19Value{Kind: "ExpandString", Data: inst19Path})
	on.SetValue(t, "Environment", "TEMP", inst19Value{Kind: "ExpandString", Data: `%USERPROFILE%\AppData\Local\Temp`})
	on.Register(t, "Vivaldi", `C:\Example\network.ur.ur.json`)
	return on
}

// Installs ur as the zip's README.txt says, signs the account in and has Dana admit it, with ur in Claude Code.
func (self *userOffWorld) SetUpWindows(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	on.Do(ctx, t, 0, inst19Shell(fmt.Sprintf(inst19Unpack, computetest.FakeReleaseArtifactUrl+"/v"+self.release.Version+"/"+inst19Zip(self.release.Version)))...)
	first, rest, _ := strings.Cut(inst19Path, ";")
	on.SetValue(t, "Environment", "Path", inst19Value{Kind: "ExpandString", Data: first + ";" + inst19PathEntry + ";" + rest})
	on.Do(ctx, t, 0, "/bin/sh", "-c", `umask 077 && mkdir -p "$1"`, "folder", on.State()+"/native-host")
	on.SignIn(ctx, t)
	self.Admit(ctx, t, on)
	on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	on.Do(ctx, t, 0, on.urCommand("install", "--yes", "claude")...)
	hive := on.Hive(t)
	for _, browser := range inst19Browsers {
		if registered := hive[inst19Key(browser)][""]; registered.Kind != "String" || registered.Data != on.State()+`\native-host\network.ur.ur.chromium.json` {
			t.Fatalf("%s: ur install-daemon registered %+v for %s", on.Name, registered, browser)
		}
	}
	// what ur's checks for an update leave, where none has come yet
	for file, data := range map[string]string{path.Dir(on.State()) + "/update.json": "{}\n", path.Dir(on.State()) + "/update.lock": "", on.Home() + "/AppData/Local/ur/update/SHA256SUMS": "a download\n"} {
		if !on.Exists(file) {
			if err := on.WriteFile(file, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// What Task Scheduler, reg and ur were asked since from, in order. ur's daemon runs none of them.
func (self *userOffComputer) WindowsAsked(from int) []string {
	return self.Ran(from, func(exec *computer.Exec) bool {
		return slices.Contains([]string{"schtasks.exe", "schtasks", "reg", "ur.exe"}, path.Base(exec.Path))
	})
}

// The lines of windows.log so far, none before the first.
func (self *userOffComputer) WindowsLog(t testing.TB) []string {
	t.Helper()
	if !self.Exists(inst19Log) {
		return nil
	}
	data, err := self.ReadFile(inst19Log)
	if err != nil {
		t.Fatalf("%s: %v", self.Name, err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// What the script changed in the registry and told other windows since the log had from lines, in order.
func (self *userOffComputer) RegistryChanges(t testing.TB, from int) []string {
	t.Helper()
	return slices.DeleteFunc(self.WindowsLog(t)[from:], func(line string) bool {
		return !strings.HasPrefix(line, "registry write ") && !strings.HasPrefix(line, "registry remove ") && !strings.HasPrefix(line, "broadcast ")
	})
}

// How many bytes the files below a folder hold, as the script counts them.
func (self *userOffComputer) byteCount(t testing.TB, folder string) int64 {
	t.Helper()
	count := int64(0)
	if err := filepath.WalkDir(self.Host(folder), func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			count += info.Size()
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

var inst19Size = regexp.MustCompile(`\([1-9][0-9]* bytes\)`)

// Holds that a screen has each of lines, whole.
func requireInst19Lines(t testing.TB, on *userOffComputer, what string, screen string, lines ...string) {
	t.Helper()
	shown := strings.Split(screen, "\n")
	for _, line := range lines {
		if !slices.Contains(shown, line) {
			t.Errorf("%s: %s does not say %q:\n%s", on.Name, what, line, screen)
		}
	}
}

// Holds what the plan names of an account with ur in Claude Code: what goes, by path, what stays, and the data with its
// size.
func requireInst19Plan(t testing.TB, on *userOffComputer, plan string, program string, browsers ...string) {
	t.Helper()
	folder := path.Dir(on.State())
	lines := []string{program, "Keep " + on.Home() + "/bin/ur.exe. No verified URnetwork zip install here.",
		"Remove default's user harness entries and daemon " + inst19Task + ". Keep project files.",
		"Remove " + folder + `\update.json, its lock ` + folder + `\update.lock and ` + on.Home() + "/AppData/Local/ur/update. Keep instance data unless deletion is approved."}
	for _, file := range userOffClaudeFiles {
		lines = append(lines, "  Check harness file "+on.Home()+"/"+file)
	}
	for _, browser := range browsers {
		lines = append(lines, `  Remove the native host registration HKCU:\`+inst19Key(browser))
	}
	requireInst19Lines(t, on, "the plan", plan, lines...)
	if count := strings.Count(plan, "Remove the native host registration "); count != len(browsers) {
		t.Errorf("%s: the plan names %d registrations, want %d:\n%s", on.Name, count, len(browsers), plan)
	}
	at := strings.Index(plan, "\n"+on.State()+" (")
	if at < 0 || !inst19Size.MatchString(strings.SplitN(plan[at+1:], "\n", 2)[0]) {
		t.Errorf("%s: the plan does not name the data with its size:\n%s", on.Name, plan)
	}
	if !strings.Contains(plan, "  Check ur's skills for claude in "+on.Home()+"/.claude/skills: sidecar") {
		t.Errorf("%s: the plan does not name ur's skills:\n%s", on.Name, plan)
	}
}

// Holds that nothing since asked for an administrator's rights: no program ran as root or through sudo, and every change
// asked for was in the person's own folders and was the person's to make.
func requireInst19NoRights(t testing.TB, on *userOffComputer, execs int, writes int) {
	t.Helper()
	if ran := on.Ran(execs, func(exec *computer.Exec) bool { return exec.Root || path.Base(exec.Path) == "sudo" }); len(ran) != 0 || len(on.RootSteps()) != 0 {
		t.Errorf("%s: ran as an administrator: %q", on.Name, ran)
	}
	for _, write := range on.Writes()[writes:] {
		own := slices.ContainsFunc([]string{on.Home() + "/", "/run/user/1000/", "/tmp/"}, func(folder string) bool { return strings.HasPrefix(write.Path, folder) })
		if write.Root || write.Refused || !own {
			t.Errorf("%s: asked for %s %s, which is not the person's to change", on.Name, write.Kind, write.Path)
		}
	}
}

// Holds that ur's task and its daemon are gone, and the other program's task is there.
func requireInst19NoTask(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	on.RequireNoDaemon(ctx, t)
	if on.Exists(strings.TrimSuffix(inst19TaskProcess, ".pid")) || !on.Exists(inst19OtherTask) {
		t.Errorf("%s: ur's task is still there, or another program's is gone", on.Name)
	}
}

// Holds that the data stays, and that the summary names it with the size it has.
func requireInst19Data(t testing.TB, on *userOffComputer, summary string) {
	t.Helper()
	_, kept, _ := strings.Cut(summary, "\nKept:\n")
	requireInst19Lines(t, on, "what it kept", kept,
		fmt.Sprintf("  %s (%d bytes). Revoke this device from another device before deleting this folder.", on.State(), on.byteCount(t, on.State())))
}

// Holds that the account's registry is before but for the keys gone, and for the empty keys above them.
func requireInst19Hive(t testing.TB, on *userOffComputer, before map[string]map[string]inst19Value, gone ...string) {
	t.Helper()
	after := on.Hive(t)
	for key, values := range before {
		now, there := after[key]
		if slices.Contains(gone, key) {
			if there {
				t.Errorf("%s: %s is still there: %v", on.Name, key, now)
			}
			continue
		}
		for name, value := range values {
			if now[name] != value {
				t.Errorf("%s: %s [%s] is %+v, want %+v", on.Name, key, name, now[name], value)
			}
		}
	}
	for key, values := range after {
		if _, had := before[key]; !had && len(values) != 0 {
			t.Errorf("%s: %s is new: %v", on.Name, key, values)
		}
	}
}

// Dana takes ur off two Windows accounts by ur.io's script. On the first ur runs, and does its own part; on the second
// ur.exe was cut short, so the script goes by path, once she has seen its plan. A ur.exe that is not URnetwork's, or no
// longer what URnetwork signed, is named and left alone.
func TestE2eUserInst19(t *testing.T) {
	run := newUserVariantRun(t, "INST-19", "default")
	newCaseClose(t, "INST-19", nil)
	power := inst19PowerShell(t)
	kit := newReleaseKit(t, 119)
	release := inst19Release(t, kit)
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		world.WriteNote(ctx, tb, privacy)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		requireInst19Removed(ctx, tb, run, world, world.LayOutWindows(tb, power, "windows"))
		requireInst19CutShort(ctx, tb, run, world, world.LayOutWindows(tb, power, "windows with ur.exe cut short"))
		requireInst19NotOurs(ctx, tb, world.LayOutWindows(tb, power, "windows with another's ur.exe"))
		world.Finish(ctx, tb, privacy)
		run.Complete()
	})
}

// Steps 1 and 2: the one command on ur.io's page, y, and the return key to the question about the data. ur takes out its
// entries, its task and its registrations; the script removes the one ur leaves, the zip's files, their folder and the
// PATH entry, and leaves the account as it was before ur, beside the data.
func requireInst19Removed(ctx context.Context, t testing.TB, run *userVariantRun, world *userOffWorld, on *userOffComputer) {
	t.Helper()
	bare, bareHive := userOffTree(t, on), on.Hive(t)
	world.SetUpWindows(ctx, t, on)
	// Firefox's, as a release that had an id for its add-on would have left it
	firefox := on.State() + `\native-host\network.ur.ur.firefox.json`
	if err := on.WriteFile(strings.ReplaceAll(firefox, `\`, "/"), inst19Manifest(t, on.State()+`\native-host\ur-native-host.bat`), 0o644); err != nil {
		t.Fatal(err)
	}
	on.Register(t, "Mozilla", firefox)
	on.AwaitListed(ctx, t, true)
	on.CutUninstall(ctx, t, run, 0, 2)
	data, execs, writes, log := lookUserOffState(t, on), len(on.Execs()), len(on.Writes()), len(on.WindowsLog(t))

	screen := on.At(ctx, t, 0, inst19Shell("irm "+inst19Script+" | iex"), userOffAnswer{Asked: inst19RemoveQuestion, Typed: "y"}, userOffAnswer{Asked: inst19DataQuestion, Typed: ""})
	asked := on.WindowsAsked(execs)
	t.Logf("%s:\n%s\nasked: %q\nregistry: %q", on.Name, screen, asked, on.RegistryChanges(t, log))
	plan, rest, _ := strings.Cut(screen, inst19RemoveQuestion)
	program := "Remove the signed zip installation at " + on.Programs() + ", its Git helpers and its user PATH entry."
	requireInst19Plan(t, on, plan, program, append(slices.Clone(inst19Browsers), "Mozilla")...)

	// ur's own steps, and within its last one what it asks of Windows
	want := []string{"schtasks.exe /Query /FO CSV /NH", "ur.exe --version", "ur.exe --instance=default uninstall --all --yes", "ur.exe --instance=default uninstall-daemon",
		`schtasks /End /TN URnetwork\ur-default`, `schtasks /Delete /F /TN URnetwork\ur-default`}
	for _, browser := range inst19Browsers {
		want = append(want, `reg delete HKCU\`+inst19Key(browser)+" /f")
	}
	if !slices.Equal(asked, want) {
		t.Errorf("%s: what ran in order is\n%s\nwant\n%s", on.Name, strings.Join(asked, "\n"), strings.Join(want, "\n"))
	}
	// the script's own: the key ur left, and PATH in one write that keeps every other entry unexpanded, and then
	// WM_SETTINGCHANGE to every window
	if changes, want := on.RegistryChanges(t, log), []string{"registry remove " + inst19Key("Mozilla"), "registry write Environment [Path] ExpandString " + inst19Path, "broadcast 65535 26 0 Environment 2 5000"}; !slices.Equal(changes, want) {
		t.Errorf("%s: the script's changes in the registry are %q, want %q", on.Name, changes, want)
	}
	requireInst19NoRights(t, on, execs, writes)

	requireInst19NoTask(ctx, t, on)
	requireInst19Hive(t, on, bareHive)
	requireUserOffOwn(t, on, userOffClaudeFiles...)
	requireUserOffState(t, on, data, userOffDaemonChange, userOffWrittenChange, userOffRetiredChange, regexp.MustCompile(`^gone native-host/(ur-native-host\.bat|network\.ur\.ur\.chromium\.json)$`))
	after := userOffTree(t, on)
	for _, change := range userOffChanges(bare, after) {
		_, name, _ := strings.Cut(change, " ")
		inHome, _ := strings.CutPrefix(name, on.Home()+"/")
		switch {
		case on.shellKeeps(name), slices.Contains(userOffClaudeFiles, inHome), inHome == "NTUSER.DAT":
		case name == on.State() || name == path.Dir(on.State()) || name == path.Dir(path.Dir(on.State())):
		case inHome == "AppData/Local/ur":
			// the folder of ur's caches, empty as uninstall.sh leaves it too
		case strings.HasPrefix(after[name], "d") && !regexp.MustCompile(`(?i)\b(ur|sidecar|urnetwork)\b`).MatchString(name):
			// a folder other programs share, as AppData/Local/Programs
		default:
			t.Errorf("%s: once ur has gone, %s", on.Name, change)
		}
	}

	_, summary, _ := strings.Cut(rest, "\nRemoved:\n")
	summary, _, found := strings.Cut("\n"+summary, "\nRemoved the selected URnetwork installation.\n")
	gone, _, _ := strings.Cut(summary, "\nKept:\n")
	folder := path.Dir(on.State())
	removed := []string{"  ur's entries for default in your harness files", "  " + inst19Task, "  " + folder + `\update.json`, "  " + folder + `\update.lock`,
		"  " + on.Home() + "/AppData/Local/ur/update", "  " + on.Programs(), "  " + on.Programs() + " in your PATH"}
	for _, name := range []string{"ur.exe", "git-remote-ur.exe", "git-credential-ur.exe", "LICENSE", "NOTICE", "README.txt"} {
		removed = append(removed, "  "+on.Programs()+"/"+name)
	}
	for _, browser := range append(slices.Clone(inst19Browsers), "Mozilla") {
		removed = append(removed, `  HKCU:\`+inst19Key(browser))
	}
	requireInst19Lines(t, on, "what it removed", gone, removed...)
	if !found || !strings.Contains(gone, "  ur's skills for claude in "+on.Home()+"/.claude/skills: sidecar") {
		t.Errorf("%s: the summary does not name ur's skills, or does not end:\n%s", on.Name, rest)
	}
	requireInst19Data(t, on, summary)
	on.AwaitListed(ctx, t, false)
	on.AwaitShown(ctx, t, sdk.SidecarDeviceLive)
	on.Showed("uninstall.ps1", screen, program, on.State()+" (")
	if t.Failed() {
		t.FailNow()
	}
}

// Step 3: ur.exe is cut short, so no signature is left on it and it does not run. The saved copy's -DryRun names the
// task and the registrations and changes nothing; run again it ends the task, deletes it and removes the registrations of
// ur's launcher, and leaves the data, ur's entries in Claude Code and the files it cannot vouch for, each named.
func requireInst19CutShort(ctx context.Context, t testing.TB, run *userVariantRun, world *userOffWorld, on *userOffComputer) {
	t.Helper()
	world.SetUpWindows(ctx, t, on)
	on.AwaitListed(ctx, t, true)
	on.CutUninstall(ctx, t, run, 1, 2)
	// Brave's is another program's by now
	const others = `C:\Example\network.ur.ur.json`
	on.Register(t, "BraveSoftware\\Brave-Browser", others)
	browsers := []string{`Google\Chrome`, "Chromium", `Microsoft\Edge`}
	// a new file under the name, since the daemon runs the one that was there
	on.Do(ctx, t, 0, "/bin/sh", "-c", `cd "$1" && head -c "$(($(stat -c %s ur.exe) / 2))" ur.exe > cut && chmod 755 cut && mv cut ur.exe`, "cut", on.Programs())
	on.Do(ctx, t, 0, inst19Shell("Invoke-WebRequest "+inst19Script+" -OutFile uninstall.ps1")...)
	if saved, err := on.ReadFile(on.Home() + "/uninstall.ps1"); err != nil || string(saved) != string(world.release.Files["uninstall.ps1"]) {
		t.Fatalf("%s: the saved copy is not the release's uninstall.ps1: %v", on.Name, err)
	}

	program := "Keep " + on.Programs() + "/ur.exe. No verified URnetwork zip install here."
	execs, writes := len(on.Execs()), len(on.Writes())
	hive, log := on.Hive(t), len(on.WindowsLog(t))
	dry := requireUserOffDry(ctx, t, on, inst19Saved("-DryRun")...)
	requireInst19Plan(t, on, dry, program, browsers...)
	if asked, changes := on.WindowsAsked(execs), on.RegistryChanges(t, log); !slices.Equal(asked, []string{"schtasks.exe /Query /FO CSV /NH"}) || len(changes) != 0 {
		t.Errorf("%s: a dry run asked for %q and changed %q", on.Name, asked, changes)
	}

	execs = len(on.Execs())
	before := userOffTree(t, on)
	data := lookUserOffState(t, on)
	screen := on.At(ctx, t, 0, inst19Saved(), userOffAnswer{Asked: inst19RemoveQuestion, Typed: "y"})
	asked, changes := on.WindowsAsked(execs), on.RegistryChanges(t, log)
	t.Logf("%s:\n%s\nasked: %q\nregistry: %q", on.Name, screen, asked, changes)
	plan, rest, _ := strings.Cut(screen, inst19RemoveQuestion)
	if inst19Size.ReplaceAllString(strings.TrimSpace(plan), "") != inst19Size.ReplaceAllString(strings.TrimSpace(dry), "") {
		t.Errorf("%s: the dry run's plan was\n%s\nand the real run's\n%s", on.Name, dry, plan)
	}
	// no ur.exe ran, and the data stays, so there is no question about it
	if want := []string{"schtasks.exe /Query /FO CSV /NH", "schtasks.exe /End /TN " + inst19Task, "schtasks.exe /Delete /TN " + inst19Task + " /F"}; !slices.Equal(asked, want) {
		t.Errorf("%s: what ran in order is %q, want %q", on.Name, asked, want)
	}
	if strings.Contains(rest, "[y/N]") {
		t.Errorf("%s: the script asked about data that stays:\n%s", on.Name, screen)
	}
	keys, removals := []string{}, []string{}
	for _, browser := range browsers {
		keys = append(keys, inst19Key(browser))
		removals = append(removals, "registry remove "+inst19Key(browser))
	}
	slices.Sort(changes)
	slices.Sort(removals)
	if !slices.Equal(changes, removals) {
		t.Errorf("%s: the script's changes in the registry are %q, want %q", on.Name, changes, removals)
	}
	requireInst19NoRights(t, on, execs, writes)
	requireInst19NoTask(ctx, t, on)
	requireInst19Hive(t, on, hive, keys...)
	requireUserOffState(t, on, data, userOffDaemonChange, userOffWrittenChange)
	folder := path.Dir(on.State())
	ours := []string{folder + "/update.json", folder + "/update.lock", on.Home() + "/AppData/Local/ur/update", on.Home() + "/AppData/Local/ur/update/SHA256SUMS"}
	for _, file := range ours {
		if on.Exists(file) {
			t.Errorf("%s: %s is still there", on.Name, file)
		}
	}
	for _, change := range userOffChanges(before, userOffTree(t, on)) {
		if _, name, _ := strings.Cut(change, " "); !on.shellKeeps(name) && name != on.Home()+"/NTUSER.DAT" && !slices.Contains(ours, name) &&
			!strings.HasPrefix(name, on.Home()+"/AppData/Local/ur/update/") {
			t.Errorf("%s: without a ur that runs, %s", on.Name, change)
		}
	}

	_, summary, _ := strings.Cut(rest, "\nRemoved:\n")
	summary, _, found := strings.Cut("\n"+summary, "\nRemoved the selected URnetwork installation.\n")
	gone, kept, _ := strings.Cut(summary, "\nKept:\n")
	removed := []string{"  " + inst19Task, "  " + folder + `\update.json`, "  " + folder + `\update.lock`, "  " + on.Home() + "/AppData/Local/ur/update"}
	for _, browser := range browsers {
		removed = append(removed, `  HKCU:\`+inst19Key(browser))
	}
	requireInst19Lines(t, on, "what it removed", gone, removed...)
	if !found || strings.Contains(gone, on.Programs()) || strings.Contains(gone, "harness files") {
		t.Errorf("%s: the summary says that ur.exe or its entries went, or does not end:\n%s", on.Name, rest)
	}
	requireInst19Lines(t, on, "what it kept", kept,
		"  ur's entries for default in the listed harness files. Install ur again and run ur uninstall, or remove only the entries named ur.")
	requireInst19Data(t, on, summary)
	on.AwaitListed(ctx, t, false)
	on.AwaitShown(ctx, t, sdk.SidecarDeviceLive)
	on.Showed("uninstall.ps1 -DryRun", dry, program, on.State()+" (")
	on.Showed("uninstall.ps1", screen, program, on.State()+" (")
	if t.Failed() {
		t.FailNow()
	}
}

// Also: a ur.exe in ur's own place that another company signed, and one changed since URnetwork signed it. Each is named
// and left alone, with the PATH entry, whatever the person answers, and neither is run.
func requireInst19NotOurs(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	on.SetValue(t, "Environment", "Path", inst19Value{Kind: "ExpandString", Data: inst19PathEntry + ";" + inst19Path})
	program := []byte("#!/bin/sh\necho ran > \"$HOME/ran\"\n")
	changed := inst19Sign(program, inst19Signer)
	copy(changed, "#!/bin/sh\necho RAN")
	keep := "Keep " + on.Programs() + "/ur.exe. No verified URnetwork zip install here."
	for _, test := range []struct {
		name    string
		program []byte
		status  string
	}{
		{name: "another company's ur.exe", program: inst19Sign(program, inst19Other), status: "Valid"},
		{name: "a ur.exe changed since it was signed", program: changed, status: "HashMismatch"},
	} {
		if err := on.WriteFile(on.Programs()+"/ur.exe", test.program, 0o755); err != nil {
			t.Fatal(err)
		}
		execs, hive, log := len(on.Execs()), on.Hive(t), len(on.WindowsLog(t))
		screen := ""
		requireUserOffIdle(t, on, "uninstall.ps1 with "+test.name, func() {
			screen = on.At(ctx, t, 0, inst19Shell("irm "+inst19Script+" | iex"), userOffAnswer{Asked: inst19RemoveQuestion, Typed: "y"})
		})
		t.Logf("%s, %s:\n%s", on.Name, test.name, screen)
		requireInst19Lines(t, on, "the script", screen, keep)
		if asked := on.WindowsAsked(execs); !slices.Equal(asked, []string{"schtasks.exe /Query /FO CSV /NH"}) || strings.Contains(screen, "Removed") {
			t.Errorf("%s: with %s it ran %q, or says that something went:\n%s", on.Name, test.name, asked, screen)
		}
		if looked := on.WindowsLog(t)[log:]; !slices.Contains(looked, "authenticode "+on.Programs()+"/ur.exe "+test.status) || len(on.RegistryChanges(t, log)) != 0 {
			t.Errorf("%s: with %s the script asked Windows %q", on.Name, test.name, looked)
		}
		requireInst19Hive(t, on, hive)
		on.Showed("uninstall.ps1", screen, keep)
	}
	if t.Failed() {
		t.FailNow()
	}
}

// A native host's manifest as ur writes it on Windows, naming the launcher given.
func inst19Manifest(t testing.TB, launcher string) []byte {
	t.Helper()
	data, err := json.MarshalIndent(map[string]any{"name": "network.ur.ur", "description": "URnetwork: the sidecar daemon, for URnetwork's extension", "path": launcher,
		"type": "stdio", "allowed_extensions": []string{"sidecar@example.com"}}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(data, '\n')
}
