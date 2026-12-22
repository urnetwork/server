//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-1: `ur install` finds the harnesses of a macOS, a Linux and a Windows home by their programs, apps and
// configuration, reads only what the release's table names and runs none of them.
//
// Every home is read by the worker's Linux `ur`. The Windows home's is a test release's that takes itself to be on
// Windows, so it looks in Windows' places for programs with Windows' extensions. The rows of agy, gemini and copilot
// are a later release's, so a test release's `ur` reads them.
package sidecare2e

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Records every file and folder opened below a folder.
type inst1Watch struct {
	file    int
	folders map[int32]string
}

// Watches every folder below root, from now on.
func newInst1Watch(t testing.TB, root string) *inst1Watch {
	t.Helper()
	file, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(file) })
	self := &inst1Watch{file: file, folders: map[int32]string{}}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		folder, err := unix.InotifyAddWatch(file, path, unix.IN_OPEN|unix.IN_ONLYDIR)
		self.folders[int32(folder)] = path
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// the walk's own opens
	self.Opened(t)
	return self
}

// What was opened since the last answer, by path.
func (self *inst1Watch) Opened(t testing.TB) []string {
	t.Helper()
	opened := map[string]bool{}
	buffer := make([]byte, 64*1024)
	for {
		n, err := unix.Read(self.file, buffer)
		if errors.Is(err, unix.EAGAIN) {
			return slices.Sorted(maps.Keys(opened))
		}
		if err != nil || n == 0 {
			t.Fatalf("read the watch: %d, %v", n, err)
		}
		for data := buffer[:n]; unix.SizeofInotifyEvent <= len(data); {
			folder, mask := int32(binary.NativeEndian.Uint32(data)), binary.NativeEndian.Uint32(data[4:])
			end := unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(data[12:]))
			name := strings.TrimRight(string(data[unix.SizeofInotifyEvent:end]), "\x00")
			if mask&unix.IN_Q_OVERFLOW != 0 {
				t.Fatal("more was opened than the watch keeps")
			}
			opened[filepath.Join(self.folders[folder], name)] = true
			data = data[end:]
		}
	}
}

// The laptop with another home on its disk, and nothing set up in it.
func (self *inst1Laptop) At(t testing.TB, home *computetest.FakeHome) *inst1Laptop {
	t.Helper()
	state := t.TempDir()
	// the laptop's own CODEX_HOME is not this home's, and a Linux `ur` asks HOME where a Windows home is too
	laptop := self.With(append([]string{"XDG_STATE_HOME=" + state, "CODEX_HOME=", "HOME=" + home.Home}, home.Environ()...)...)
	laptop.Home, laptop.State, laptop.Project = home, filepath.Join(state, "ur", "s5"), filepath.Join(home.Home, "work")
	if home.Layout == computetest.FakeHomeWindows {
		laptop.State = filepath.Join(home.Home, "AppData", "Local", "URnetwork", "ur", "s5")
	}
	if err := os.MkdirAll(laptop.Project, 0o755); err != nil {
		t.Fatal(err)
	}
	return laptop
}

// Opens the checklist in a home, leaves it with Esc and answers its rows and all it showed. Nothing changed, no program
// ran, and only the files in read were opened, by their paths below the home's root. No folder was listed, but one on
// the way to where Dana stands may be opened.
func (self *inst1Laptop) Find(ctx context.Context, t testing.TB, read ...string) ([]inst1Row, string) {
	t.Helper()
	before, watch := self.Files(t), newInst1Watch(t, self.Home.Root)
	terminal := self.Terminal(ctx, t, "install")
	rows := terminal.AwaitRows("a row", func(rows []inst1Row, frames int) bool { return 0 < len(rows) })
	frame, _ := terminal.frame()
	terminal.Press(inst1KeyEscape)
	terminal.Exit(0)
	opened := watch.Opened(t)
	for _, name := range read {
		if !slices.Contains(opened, filepath.Join(self.Home.Root, name)) {
			t.Errorf("the watch did not see %s read", name)
		}
	}
	for _, path := range opened {
		name, err := filepath.Rel(self.Home.Root, path)
		if err != nil || !slices.Contains(read, name) && !strings.HasPrefix(self.Project+"/", path+"/") {
			t.Errorf("detection read %s", name)
		}
	}
	self.CheckNothingWritten(t, before)
	if ran, err := self.Home.Ran(); err != nil || len(ran) != 0 {
		t.Fatalf("detection ran %d programs: %v", len(ran), err)
	}
	return rows, frame
}

// A computer of Dana's with these harnesses, beside her laptop. A codexHome below the home is its CODEX_HOME.
func newInst1Home(t testing.TB, layout computetest.FakeHomeLayout, codexHome string, harnesses ...*computetest.FakeHomeHarness) *computetest.FakeHome {
	t.Helper()
	home, err := computetest.NewFakeHome(&computetest.FakeHomeArgs{Layout: layout, Root: t.TempDir(), Harnesses: harnesses, CodexHome: codexHome})
	if err != nil {
		t.Fatal(err)
	}
	return home
}

// Where the person's home is below the computer's root.
func inst1Below(t testing.TB, home *computetest.FakeHome, name string) string {
	t.Helper()
	below, err := filepath.Rel(home.Root, filepath.Join(home.Home, name))
	if err != nil {
		t.Fatal(err)
	}
	return below
}

// Fails unless the rows are these, each a label and whether it is checked.
func checkInst1Rows(t testing.TB, what string, rows []inst1Row, want ...inst1Row) {
	t.Helper()
	plain := []inst1Row{}
	for _, row := range rows {
		row.Current = false
		plain = append(plain, row)
	}
	if !slices.Equal(plain, want) {
		t.Fatalf("%s lists %+v, not %+v", what, plain, want)
	}
}

// What the homes hold beside the harnesses' programs, by their paths below the home, and the line the gateway's get.
const (
	inst1Others = "Also found: opencode. ur install doesn't set them up. To use ur's models in them:\nur gateway config opencode\n"
	inst1Npmrc  = ".npmrc"
	// Where CODEX_HOME puts Codex's settings.
	inst1CodexHome = "work/codex-home"
	// The files beside npm's codex and copilot that state their versions.
	inst1CodexManifest   = "npm-prefix/lib/node_modules/@openai/codex/package.json"
	inst1CopilotManifest = "npm-prefix/lib/node_modules/@github/copilot/package.json"
)

// INST-1: `ur install` offers each harness of a home by what its files tell, runs none, reads only the table's places
// and sends nothing; what Dana keeps is set up where the harness reads it.
func TestE2eUserInst1(t *testing.T) {
	harnesses := []string{inst1Claude, inst1Codex, inst1Grok, "agy", "gemini", "copilot"}
	later := inst1ReleaseUr(t, "agy's and gemini's rows need the ur of a later release", &computetest.FakeReleaseUrArgs{Harnesses: harnesses})
	onWindows := inst1ReleaseUr(t, "a Windows home needs a ur that looks in Windows' places", &computetest.FakeReleaseUrArgs{Harnesses: harnesses, Goos: "windows"})
	runInst1(t, "INST-1", &computetest.FakeHomeArgs{Harnesses: computetest.FakeHomeHarnesses(), CodexHome: inst1CodexHome}, nativeInst1Ur(t), func(ctx context.Context, t testing.TB, world *inst1World) {
		laptop := world.Laptop
		// with its daemon down, whatever the laptop sends is `ur install`'s
		laptop.Stop()
		sent := len(world.Ingress.Calls(userVariantLaptop, "", ""))
		found := []inst1Row{
			{Name: inst1Claude, Label: "Claude Code · ~/.local/bin/claude · 2.1.40 · not set up", Checked: true},
			{Name: inst1Codex, Label: "Codex · ~/npm-prefix/bin/codex · 0.150.0 · not set up", Checked: true},
			{Name: inst1Grok, Label: "Grok Build (formerly Cursor) · ~/.local/bin/grok · not set up", Checked: true},
		}

		// steps 1 and 2, in the laptop's own Linux home and in a macOS one. Grok's row states no version, since no file
		// beside its program does, and the later release's harness has no row
		macos := newInst1Home(t, computetest.FakeHomeMacos, inst1CodexHome, computetest.FakeHomeHarnesses()...)
		for what, computer := range map[string]*inst1Laptop{"the Linux home": laptop, "the macOS home": laptop.At(t, macos)} {
			rows, screen := computer.Find(ctx, t, inst1Below(t, computer.Home, inst1Npmrc), inst1Below(t, computer.Home, inst1CodexManifest))
			checkInst1Rows(t, what, rows, found...)
			if !strings.Contains(screen, "\n"+inst1Others) || strings.Contains(screen, "later") {
				t.Fatalf("%s shows %s", what, screen)
			}
		}

		// a later release sets up more, in a Windows home too, where an installer copies the program its others link and npm
		// keeps its shims in the prefix itself, so no file beside a program states a version. Agy and gemini are each found by
		// a marker of its own in the one ~/.gemini and by no program, so neither is checked, and a home with one's marker has
		// no row of the other's
		agy := inst1Row{Name: "agy", Label: "Antigravity · config only: no agy found · not set up"}
		gemini := inst1Row{Name: "gemini", Label: "Gemini CLI · config only: no gemini found · not set up"}
		copilot := inst1Row{Name: "copilot", Label: "Copilot CLI · ~/npm-prefix/bin/copilot · 1.4.2 · not set up", Checked: true}
		moreFound := append(slices.Clone(found), agy, gemini, copilot)
		windowsFound := []inst1Row{
			{Name: inst1Claude, Label: "Claude Code · ~/.local/bin/claude.cmd · not set up", Checked: true},
			{Name: inst1Codex, Label: "Codex · ~/AppData/Roaming/npm/codex.cmd · not set up", Checked: true},
			{Name: inst1Grok, Label: "Grok Build (formerly Cursor) · ~/.local/bin/grok.cmd, also at ~/.grok/bin/grok.cmd · not set up", Checked: true},
			agy, gemini,
			{Name: copilot.Name, Label: "Copilot CLI · ~/AppData/Roaming/npm/copilot.cmd · not set up", Checked: true},
		}
		manifests := []string{inst1Npmrc, inst1CodexManifest, inst1CopilotManifest}
		for _, test := range []struct {
			layout computetest.FakeHomeLayout
			binary string
			read   []string
			found  []inst1Row
		}{
			{layout: computetest.FakeHomeLinux, binary: later, read: manifests, found: moreFound},
			{layout: computetest.FakeHomeMacos, binary: later, read: manifests, found: moreFound},
			{layout: computetest.FakeHomeWindows, binary: onWindows, found: windowsFound},
		} {
			home := newInst1Home(t, test.layout, inst1CodexHome, append(computetest.FakeHomeHarnesses(), &computetest.FakeHomeHarness{Name: copilot.Name, Form: computetest.FakeHomeNpm, Version: "1.4.2"})...)
			read := []string{}
			for _, name := range test.read {
				read = append(read, inst1Below(t, home, name))
			}
			rows, screen := laptop.At(t, home).Running(test.binary).Find(ctx, t, read...)
			checkInst1Rows(t, "a later release in a "+string(test.layout)+" home", rows, test.found...)
			if !strings.Contains(screen, "\n"+inst1Others) || strings.Contains(screen, "later") {
				t.Fatalf("a later release in a %s home shows %s", test.layout, screen)
			}
		}
		for _, row := range []inst1Row{agy, gemini} {
			home := newInst1Home(t, computetest.FakeHomeLinux, "", &computetest.FakeHomeHarness{Name: row.Name, Form: computetest.FakeHomeConfigOnly})
			rows, _ := laptop.At(t, home).Running(later).Find(ctx, t)
			checkInst1Rows(t, "the home with "+row.Name+"'s marker alone", rows, row)
		}

		// a harness that is an app alone is found by it, with the version its Info.plist states
		apps := newInst1Home(t, computetest.FakeHomeMacos, "", &computetest.FakeHomeHarness{Name: inst1Codex, Form: computetest.FakeHomeApp, Version: "1.2027.0"})
		rows, _ := laptop.At(t, apps).Find(ctx, t, "Users/dana/Applications/ChatGPT.app/Contents/Info.plist")
		checkInst1Rows(t, "the home with an app", rows, inst1Row{Name: inst1Codex, Label: "Codex · ~/Applications/ChatGPT.app · 1.2027.0 · not set up", Checked: true})

		// step 3: npm's codex and Homebrew's are one row, which names the one PATH comes to first, whichever it is, and
		// the one PATH has before one it lacks
		twice := newInst1Home(t, computetest.FakeHomeMacos, "", &computetest.FakeHomeHarness{Name: inst1Codex, Form: computetest.FakeHomeNpm, Version: "0.150.0"},
			&computetest.FakeHomeHarness{Name: inst1Codex, Form: computetest.FakeHomeHomebrew, Version: "0.151.0"})
		brew, npm := filepath.Join(twice.HomebrewPrefix(), "bin"), filepath.Join(twice.Home, "npm-prefix", "bin")
		brewed, installed := filepath.Join(brew, inst1Codex)+", also at ~/npm-prefix/bin/codex · 0.151.0", "~/npm-prefix/bin/codex, also at "+filepath.Join(brew, inst1Codex)+" · 0.150.0"
		const brewManifest = "opt/homebrew/Cellar/codex/0.151.0/package.json"
		for _, test := range []struct {
			path     []string
			label    string
			manifest string
		}{
			{path: []string{brew}, label: brewed, manifest: brewManifest},
			{path: []string{brew, npm}, label: brewed, manifest: brewManifest},
			{path: []string{npm, brew}, label: installed, manifest: inst1Below(t, twice, inst1CodexManifest)},
		} {
			rows, _ := laptop.At(t, twice).With("PATH="+strings.Join(test.path, ":")).Find(ctx, t, inst1Below(t, twice, inst1Npmrc), test.manifest)
			checkInst1Rows(t, "the home with two installs", rows, inst1Row{Name: inst1Codex, Label: "Codex · " + test.label + " · not set up", Checked: true})
		}

		// step 4, and also: a program that is a link to a file that's gone. Both are offered from the configuration, unchecked
		for form, label := range map[computetest.FakeHomeForm]string{
			computetest.FakeHomeConfigOnly: "Claude Code · config only: no claude found · not set up",
			computetest.FakeHomeDangling:   "Claude Code · config only: ~/.local/bin/claude links to a file that is gone · not set up",
		} {
			home := newInst1Home(t, computetest.FakeHomeLinux, "", &computetest.FakeHomeHarness{Name: inst1Claude, Form: form, Version: "2.1.40"})
			rows, _ := laptop.At(t, home).Find(ctx, t)
			checkInst1Rows(t, "the home with a claude "+string(form), rows, inst1Row{Name: inst1Claude, Label: label})
		}

		// step 5: claude and codex, codex's entries where CODEX_HOME says
		terminal := laptop.Terminal(ctx, t, "install")
		terminal.AwaitChecklist(inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeyDown, inst1Codex, inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeyDown, inst1Grok, inst1Claude, inst1Codex, inst1Grok)
		terminal.PressTo(inst1KeySpace, inst1Grok, inst1Claude, inst1Codex)
		terminal.Press(inst1KeyEnter)
		checkInst1Preview(t, terminal.Shown("Write these changes to 2 harnesses' files and seal them? [y/N] "), inst1Claude, inst1Codex)
		terminal.Answer("y")
		terminal.Exit(0)
		seals := laptop.CheckSealed(t, inst1Claude, inst1Codex)
		if folder := laptop.Path(inst1CodexHome); seals[inst1Codex].Locations.ConfigDirectory != folder ||
			!slices.Equal(laptop.SealedFiles(t, seals[inst1Codex]), []string{inst1CodexHome + "/config.toml", inst1CodexHome + "/hooks.json"}) {
			t.Fatalf("codex's seal does not name %s: %+v", folder, seals[inst1Codex])
		}
		if held := laptop.Read(t, inst1CodexHome+"/config.toml"); !strings.Contains(held, "[mcp_servers.ur]") {
			t.Fatalf("CODEX_HOME's config.toml holds no entry of ur's: %s", held)
		}
		if _, err := os.Lstat(laptop.Path(".codex")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("ur wrote a .codex folder beside CODEX_HOME: %v", err)
		}
		if now := len(world.Ingress.Calls(userVariantLaptop, "", "")); now != sent {
			t.Fatalf("ur install sent %d calls to the services:\n%s", now-sent, world.recentCalls(userVariantLaptop))
		}

		startCtx, stopStart := world.World.StepContext(t.Context(), world.Settings.OpenTimeout)
		defer stopStart()
		laptop.Start(t.Context(), t)
		laptop.AwaitStorage(startCtx, t, world.mode())
		disturbed := world.Disturb(t)
		script := world.NewScript(inst1Claude)
		laptop.Session(ctx, t, inst1Claude, script)
		world.AwaitRun(ctx, t, inst1Claude, script)
		disturbed()
	})
}
