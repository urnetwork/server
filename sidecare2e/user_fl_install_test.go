//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What FL-7 to FL-9 share: Dana's terminal around the real ur, her fixture
// home with stand-in programs, and the reader line of each harness as its
// disclosure words it.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
)

// How long one command may take to answer, which a loaded host stretches.
const userFlCommandBound = 90 * time.Second

// One ur command on its own controlling terminal. A wait matches only what the
// command printed after the previous wait, so a question asked twice needs two
// answers.
type userFlTypedCommand struct {
	command string
	cmd     *exec.Cmd
	file    *os.File
	cancel  context.CancelFunc
	output  bytes.Buffer
	matched int
	ended   bool
}

// Runs ur at a terminal of its own, for a person to answer its questions.
func openUserFlCommand(t testing.TB, ctx context.Context, cli *userGatewayCli, args ...string) *userFlTypedCommand {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userFlCommandBound)
	cmd := cli.command(ctx, cli.executable, args...)
	file, err := pty.Start(cmd)
	if err != nil {
		cancel()
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	self := &userFlTypedCommand{command: "ur " + strings.Join(args, " "), cmd: cmd, file: file, cancel: cancel}
	t.Cleanup(self.kill)
	return self
}

// Everything the terminal showed, with its line endings as the program wrote them.
func (self *userFlTypedCommand) text() string {
	return strings.ReplaceAll(self.output.String(), "\r\n", "\n")
}

// Reads until prompt shows, and answers what came since the last wait, the prompt included.
func (self *userFlTypedCommand) await(t testing.TB, prompt string) string {
	t.Helper()
	buffer := make([]byte, 4096)
	for {
		if text := self.text(); strings.Contains(text[self.matched:], prompt) {
			from := self.matched
			self.matched += strings.Index(text[from:], prompt) + len(prompt)
			return text[from:self.matched]
		}
		n, err := self.file.Read(buffer)
		self.output.Write(buffer[:n])
		if err != nil {
			t.Fatalf("%s ended before %q: %v\n%s", self.command, prompt, err, self.text())
		}
	}
}

// Types a line at the terminal.
func (self *userFlTypedCommand) answer(t testing.TB, line string) {
	t.Helper()
	if _, err := self.file.WriteString(line + "\n"); err != nil {
		t.Fatalf("answer %s: %v", self.command, err)
	}
}

// Reads to the command's end. Answers what came since the last wait and how the command exited.
func (self *userFlTypedCommand) finish(t testing.TB) (string, error) {
	t.Helper()
	if _, err := io.Copy(&self.output, self.file); err != nil && !errors.Is(err, syscall.EIO) {
		t.Fatalf("read %s: %v", self.command, err)
	}
	self.ended = true
	casePrinted(self.cmd, self.text())
	err := self.cmd.Wait()
	self.cancel()
	self.file.Close()
	return self.text()[self.matched:], err
}

// Ends the command where it stands, as a closed window or a power cut does.
func (self *userFlTypedCommand) kill() {
	if self.ended {
		return
	}
	self.ended = true
	self.cancel()
	_ = self.cmd.Wait()
	self.file.Close()
}

// One command with standard output and error apart and no terminal to open, as a script runs it.
func runUserFlScript(ctx context.Context, cli *userGatewayCli, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, userFlCommandBound)
	defer cancel()
	cmd := cli.command(ctx, cli.executable, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	casePrinted(cmd, stdout.String()+stderr.String())
	return stdout.String(), stderr.String(), err
}

// The value a command of cli reads for name; the last one set wins, as in a shell.
func (self *userGatewayCli) variable(name string) string {
	for _, entry := range slices.Backward(self.env) {
		if value, found := strings.CutPrefix(entry, name+"="); found {
			return value
		}
	}
	return ""
}

// The instance's own folder, where an install keeps its seals.
func (self *userGatewayCli) stateDirectory() string {
	return filepath.Join(self.variable("XDG_STATE_HOME"), "ur", self.instance)
}

// The same daemon and account with another home and nothing installed in it.
func (self *userGatewayCli) freshHome(t testing.TB) *userGatewayCli {
	t.Helper()
	home, state, config := t.TempDir(), t.TempDir(), t.TempDir()
	return &userGatewayCli{executable: self.executable, home: home, instance: self.instance, env: append(slices.Clone(self.env),
		"HOME="+home, "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+config)}
}

// Dana's home before ur touches it: her programs, each leaving a mark if
// anything runs it, and her own settings beside where ur writes.
type userFlHome struct {
	*userGatewayCli
	marks       string
	preferences map[string]string
}

// A home where each harness has settings of Dana's own already, which an install must leave as they are.
func newUserFlHarnessHome(t testing.TB, cli *userGatewayCli, binaries ...string) *userFlHome {
	t.Helper()
	self := &userFlHome{userGatewayCli: cli, marks: t.TempDir(), preferences: map[string]string{
		".claude/settings.json":   `"cleanupPeriodDays": 45`,
		".codex/config.toml":      "model = \"danas-choice\"",
		".cursor/cli-config.json": `"vimMode": true`,
	}}
	contents := map[string]string{
		".claude/settings.json":   "{\n  \"cleanupPeriodDays\": 45\n}\n",
		".codex/config.toml":      "# Dana's preferences\nmodel = \"danas-choice\"\n",
		".cursor/cli-config.json": "{\n  \"vimMode\": true\n}\n",
	}
	for name, content := range contents {
		path := filepath.Join(self.home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	programs := filepath.Join(self.home, ".local", "bin")
	if err := os.MkdirAll(programs, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, binary := range binaries {
		script := fmt.Sprintf("#!/bin/sh\n: > %s\n", filepath.Join(self.marks, binary))
		if err := os.WriteFile(filepath.Join(programs, binary), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return self
}

// Every file of the home and of the instance's folder, which holds the seals.
func (self *userFlHome) files(t testing.TB) map[string]string {
	t.Helper()
	files := userFlTree(t, self.home)
	if _, err := os.Stat(self.variable("XDG_STATE_HOME")); err == nil {
		maps.Copy(files, userFlTree(t, self.variable("XDG_STATE_HOME")))
	}
	return files
}

// Holds that no file of the home was written, added or removed.
func (self *userFlHome) requireUnchanged(t testing.TB, before map[string]string, when string) {
	t.Helper()
	after := self.files(t)
	if reflect.DeepEqual(before, after) {
		return
	}
	for path, content := range after {
		if before[path] != content {
			t.Errorf("%s: %s was written", when, path)
		}
	}
	for path := range before {
		if _, kept := after[path]; !kept {
			t.Errorf("%s: %s was removed", when, path)
		}
	}
	t.FailNow()
}

// The harnesses whose installs are sealed, which must also be the only ones
// whose folders changed. Dana's own settings stay in every file, and nothing
// ran one of her programs.
func (self *userFlHome) requireInstalled(t testing.TB, before map[string]string, binaries ...string) {
	t.Helper()
	seals, unreadable, err := mcp.ReadHarnessSeals(self.stateDirectory(), sidecar.DefaultSidecarSettings().Ingest.HarnessConfigByteCount)
	if err != nil || unreadable != 0 {
		t.Fatalf("read the seals: %d unreadable, %v", unreadable, err)
	}
	sealed := []string{}
	for _, seal := range seals {
		sealed = append(sealed, seal.Harness)
	}
	slices.Sort(sealed)
	want := slices.Sorted(slices.Values(binaries))
	if !slices.Equal(sealed, want) {
		t.Fatalf("sealed %v, want %v", sealed, want)
	}
	// Codex and Grok both read the skills under .agents, so a change there
	// does not say which of them was installed.
	const shared = ".agents"
	folders := map[string][]string{"claude": {".claude", ".claude.json"}, "codex": {".codex", shared}, "grok": {".cursor", ".grok", shared}}
	after := userFlTree(t, self.home)
	written := map[string]bool{}
	for path, content := range after {
		if before[path] == content {
			continue
		}
		relative, err := filepath.Rel(self.home, path)
		if err != nil {
			t.Fatal(err)
		}
		top := strings.Split(relative, string(filepath.Separator))[0]
		owned := false
		for _, binary := range binaries {
			if slices.Contains(folders[binary], top) {
				owned = true
				if top != shared {
					written[binary] = true
				}
			}
		}
		if !owned {
			t.Errorf("installing %v wrote %s", binaries, relative)
		}
	}
	if len(written) != len(binaries) {
		t.Errorf("installing %v wrote only the files of %v", binaries, slices.Sorted(maps.Keys(written)))
	}
	for name, preference := range self.preferences {
		if !strings.Contains(after[filepath.Join(self.home, name)], preference) {
			t.Errorf("Dana's own setting left %s", name)
		}
	}
	if ran, err := os.ReadDir(self.marks); err != nil || len(ran) != 0 {
		t.Errorf("an install ran %d of Dana's programs: %v", len(ran), err)
	}
}

// What a harness's disclosure calls it, its company, and everyone that reads
// what it reads.
type userFlReader struct {
	harness string
	vendor  string
	readers string
}

// DESIGN-COMPUTE §47.7's line, filled from the disclosure alone.
func (self *userFlReader) line() string {
	subject := self.readers
	if self.readers != self.vendor {
		subject += ","
	}
	return subject + " reads what " + self.harness + " reads through ur: the files, mail and history it opens with ur's tools, under your " +
		self.vendor + " account's terms. " + self.harness + " also reads this computer's files without ur."
}

// Each harness's reader as the release's own disclosure texts name it, so the
// line ur prints and the text Dana accepts cannot name different companies.
func readUserFlReaders(t *testing.T) map[string]*userFlReader {
	t.Helper()
	sentence := regexp.MustCompile(`goes to (.+?), as your own use of (.+?) does\. (.+?)'s terms and your account's settings`)
	readers := map[string]*userFlReader{}
	for _, entry := range readSafetySettingsDisclosureFixture(t) {
		binary, found := strings.CutPrefix(entry.Id, "harness:")
		if !found {
			continue
		}
		words := sentence.FindAllStringSubmatch(strings.Join(entry.English().Exposed, "\n"), -1)
		if len(words) != 1 {
			t.Fatalf("%s names its readers %d times", entry.Id, len(words))
		}
		readers[binary] = &userFlReader{readers: words[0][1], harness: words[0][2], vendor: words[0][3]}
	}
	if want := []string{"agy", "claude", "codex", "copilot", "gemini", "grok"}; !slices.Equal(slices.Sorted(maps.Keys(readers)), want) {
		t.Fatalf("the disclosures name the readers of %v, want %v", slices.Sorted(maps.Keys(readers)), want)
	}
	return readers
}

// The checklist's rows by what each says after its number and box.
func userFlChecklistRows(t testing.TB, text string) map[string]int {
	t.Helper()
	rows := map[string]int{}
	for _, line := range strings.Split(text, "\n") {
		number, rest, found := strings.Cut(line, " [")
		row, err := strconv.Atoi(number)
		if err != nil || !found {
			continue
		}
		_, label, _ := strings.Cut(rest, "] ")
		rows[strings.Fields(label)[0]] = row
	}
	return rows
}
