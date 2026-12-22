//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// INST-1: `ur install` finds the harnesses of a macOS and a Linux home by their programs, apps and configuration, reads
// only what the release's table names and runs none of them.
//
// A Windows home's stand-ins are .cmd files, which only a Windows `ur` takes for programs, and no Windows worker runs
// the stack. TestE2eUserInst1Windows says so. The rows of agy, gemini and copilot are a later release's:
// TestE2eUserInst1LaterRelease reads them with a test release's `ur`.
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
	laptop := self.With(append(home.Environ(), "XDG_STATE_HOME="+state, "CODEX_HOME=")...)
	laptop.Home, laptop.State, laptop.Project = home, filepath.Join(state, "ur", "s5"), filepath.Join(home.Home, "work")
	if err := os.MkdirAll(laptop.Project, 0o755); err != nil {
		t.Fatal(err)
	}
	return laptop
}

// Opens the checklist in a home, leaves it with Esc and answers its rows and all it showed. Nothing changed, no program
// ran, and only the files in read were opened, by their paths below the home's root.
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
		// a folder on the way to a command's own working folder is no reading of the person's files
		if info, statErr := os.Stat(path); err != nil || !slices.Contains(read, name) && (statErr != nil || !info.IsDir()) {
			t.Errorf("detection read %s", name)
		}
	}
	self.CheckNothingWritten(t, before)
	if ran, err := self.Home.Ran(); err != nil || len(ran) != 0 {
		t.Fatalf("detection ran %d programs: %v", len(ran), err)
	}
	return rows, frame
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

const (
	inst1Others = "Also found: opencode. ur install doesn't set them up. To use ur's models in them:\nur gateway config opencode\n"
	inst1Npmrc  = ".npmrc"
	// The file beside codex's program that states its version.
	inst1CodexManifest = "npm-prefix/lib/node_modules/@openai/codex/package.json"
)

func TestE2eUserInst1(t *testing.T) {
	world := newInst1World(t.Context(), t, "INST-1", &computetest.FakeHomeArgs{Harnesses: computetest.FakeHomeHarnesses(), CodexHome: "work/codex-home"})
	ctx, cancel := world.World.StepContext(t.Context(), world.Settings.CaseTimeout)
	defer cancel()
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
	macos, err := computetest.NewFakeHome(&computetest.FakeHomeArgs{Layout: computetest.FakeHomeMacos, Root: t.TempDir(), Harnesses: computetest.FakeHomeHarnesses(), CodexHome: "work/codex-home"})
	if err != nil {
		t.Fatal(err)
	}
	for what, computer := range map[string]*inst1Laptop{"the Linux home": laptop, "the macOS home": laptop.At(t, macos)} {
		below, err := filepath.Rel(computer.Home.Root, computer.Home.Home)
		if err != nil {
			t.Fatal(err)
		}
		rows, screen := computer.Find(ctx, t, filepath.Join(below, inst1Npmrc), filepath.Join(below, inst1CodexManifest))
		checkInst1Rows(t, what, rows, found...)
		if !strings.Contains(screen, "\n"+inst1Others) || strings.Contains(screen, "later") {
			t.Fatalf("%s shows %s", what, screen)
		}
	}

	// a harness that is an app alone is found by it, with the version its Info.plist states
	apps, err := computetest.NewFakeHome(&computetest.FakeHomeArgs{Layout: computetest.FakeHomeMacos, Root: t.TempDir(), Harnesses: []*computetest.FakeHomeHarness{
		{Name: inst1Codex, Form: computetest.FakeHomeApp, Version: "1.2027.0"}}})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := laptop.At(t, apps).Find(ctx, t, "Users/dana/Applications/ChatGPT.app/Contents/Info.plist")
	checkInst1Rows(t, "the home with an app", rows, inst1Row{Name: inst1Codex, Label: "Codex · ~/Applications/ChatGPT.app · 1.2027.0 · not set up", Checked: true})

	// step 3: Homebrew's codex, which is on PATH, before npm's
	twice, err := computetest.NewFakeHome(&computetest.FakeHomeArgs{Layout: computetest.FakeHomeMacos, Root: t.TempDir(), Harnesses: []*computetest.FakeHomeHarness{
		{Name: inst1Codex, Form: computetest.FakeHomeNpm, Version: "0.150.0"}, {Name: inst1Codex, Form: computetest.FakeHomeHomebrew, Version: "0.151.0"}}})
	if err != nil {
		t.Fatal(err)
	}
	brewed := filepath.Join(twice.HomebrewPrefix(), "bin", inst1Codex)
	rows, _ = laptop.At(t, twice).With("PATH="+filepath.Dir(brewed)).Find(ctx, t, filepath.Join("Users/dana", inst1Npmrc), "opt/homebrew/Cellar/codex/0.151.0/package.json")
	checkInst1Rows(t, "the home with two installs", rows,
		inst1Row{Name: inst1Codex, Label: "Codex · " + brewed + ", also at ~/npm-prefix/bin/codex · 0.151.0 · not set up", Checked: true})

	// step 4, and also: a program that is a link to a file that's gone. Both are offered from the configuration, unchecked
	for form, label := range map[computetest.FakeHomeForm]string{
		computetest.FakeHomeConfigOnly: "Claude Code · config only: no claude found · not set up",
		computetest.FakeHomeDangling:   "Claude Code · config only: ~/.local/bin/claude links to a file that is gone · not set up",
	} {
		home, err := computetest.NewFakeHome(&computetest.FakeHomeArgs{Layout: computetest.FakeHomeLinux, Root: t.TempDir(),
			Harnesses: []*computetest.FakeHomeHarness{{Name: inst1Claude, Form: form, Version: "2.1.40"}}})
		if err != nil {
			t.Fatal(err)
		}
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
	if folder := laptop.Path("work/codex-home"); seals[inst1Codex].Locations.ConfigDirectory != folder ||
		!slices.Equal(laptop.SealedFiles(t, seals[inst1Codex]), []string{"work/codex-home/config.toml", "work/codex-home/hooks.json"}) {
		t.Fatalf("codex's seal does not name %s: %+v", folder, seals[inst1Codex])
	}
	if held := laptop.Read(t, "work/codex-home/config.toml"); !strings.Contains(held, "[mcp_servers.ur]") {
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
	script := world.NewScript(t, inst1Claude)
	laptop.Session(ctx, t, inst1Claude, script)
	world.AwaitRun(ctx, t, inst1Claude, script)
	disturbed()
	world.Finish(ctx, t)
}

// The rows of the harnesses a later release sets up: agy and gemini, each found by its own marker in the one ~/.gemini
// and by no program, so neither is checked. No network is needed to find them.
func TestE2eUserInst1LaterRelease(t *testing.T) {
	binary := inst1ReleaseUr(t, "agy's and gemini's rows need the ur of a later release", &computetest.FakeReleaseUrArgs{
		Harnesses: []string{inst1Claude, inst1Codex, inst1Grok, "agy", "gemini", "copilot"}})
	home, err := computetest.NewFakeHome(&computetest.FakeHomeArgs{Layout: computetest.FakeHomeMacos, Root: t.TempDir(), Harnesses: computetest.FakeHomeHarnesses()})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bare := &inst1Laptop{settings: DefaultInst1Settings(), userVariantNative: &userVariantNative{Name: userVariantLaptop, s5NativeUr: &s5NativeUr{
		binary: binary, dir: dir, env: []string{"UR_INSTANCE=s5", "XDG_RUNTIME_DIR=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir}}}}
	ctx, cancel := context.WithTimeout(t.Context(), bare.settings.CaseTimeout)
	defer cancel()
	rows, screen := bare.At(t, home).Find(ctx, t, filepath.Join("Users/dana", inst1Npmrc), filepath.Join("Users/dana", inst1CodexManifest))
	checkInst1Rows(t, "a later release", rows,
		inst1Row{Name: inst1Claude, Label: "Claude Code · ~/.local/bin/claude · 2.1.40 · not set up", Checked: true},
		inst1Row{Name: inst1Codex, Label: "Codex · ~/npm-prefix/bin/codex · 0.150.0 · not set up", Checked: true},
		inst1Row{Name: inst1Grok, Label: "Grok Build (formerly Cursor) · ~/.local/bin/grok · not set up", Checked: true},
		inst1Row{Name: "agy", Label: "Antigravity · config only: no agy found · not set up"},
		inst1Row{Name: "gemini", Label: "Gemini CLI · config only: no gemini found · not set up"})
	if !strings.Contains(screen, "\n"+inst1Others) || strings.Contains(screen, "later") {
		t.Fatalf("a later release shows %s", screen)
	}
}

// A Windows home's harnesses.
func TestE2eUserInst1Windows(t *testing.T) {
	t.Skip("a Windows home is read by a Windows ur alone, and no Windows worker runs the stack")
}
