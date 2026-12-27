//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The scripted editor of OPEN-3, OPEN-4 and OPEN-7: the person's own editor at a terminal. It is this test binary
// under an editor's name, so a run of it is a real process on the terminal ur gave it, started through the person's
// $VISUAL, $EDITOR or PATH as any editor is. It draws which file it has and takes its edits from the terminal, one
// line each, so a case decides when the editor writes and when it leaves, and waits for no clock.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The names the scripted editor runs under.
const (
	// The two a person names in $VISUAL and $EDITOR.
	userOpenVisual = "open-visual"
	userOpenEditor = "open-editor"
	// The two a Debian system sets as its default, looked up on PATH.
	userOpenSensible = "sensible-editor"
	userOpenDefault  = "editor"
	// The one an old fallback would start, which ur never does.
	userOpenVi = "vi"
	// An editor that returns at once, as a graphical one does that was not told to wait for its window.
	userOpenHasty = "open-hasty"
	// The option with which the editor replaces the file by a renamed one, as many editors save.
	userOpenRename = "--rename"
)

// The hasty editor notes its run as the others do. It is a script, since "at once" is under a second and this test
// binary may take longer than that to start.
const userOpenHastyScript = `#!/bin/sh
printf '{"Name":"` + userOpenHasty + `","Path":"%s"}\n' "$1" >> "${0%/*}/../runs"
`

// One run of the scripted editor, as it found its file and its terminal.
type userOpenRun struct {
	Name string
	// What the person's command holds between the editor's name and the file.
	Options []string
	Path    string
	File    fs.FileMode
	Folder  fs.FileMode
	Before  []byte
	// Whether the terminal takes whole lines, which the console's own screen turns off.
	Cooked bool
}

// The person's editors in a directory of their own, and the runs they had.
type userOpenEditors struct {
	bin  string
	runs string
}

// A test binary started under an editor's name is that editor, before the testing package reads a flag.
func init() {
	name := filepath.Base(os.Args[0])
	switch name {
	case userOpenVisual, userOpenEditor, userOpenSensible, userOpenDefault, userOpenVi:
	default:
		return
	}
	if err := runUserOpenEditor(name, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Notes the run, then draws the file's name and takes one command a line until the person quits:
//
//	line <number> <text>   replaces a line's text and keeps its ending
//	add <text>             adds a last line with the file's own ending
//	save                   writes the file
//	fail                   leaves with an error
//	quit                   leaves
//
// A terminal that goes away ends it with what was saved so far, as a hangup ends any editor.
func runUserOpenEditor(name string, args []string) error {
	if len(args) == 0 {
		return errors.New("name a file")
	}
	program, err := exec.LookPath(os.Args[0])
	if err != nil {
		return err
	}
	path, options := args[len(args)-1], args[:len(args)-1]
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	file, err := os.Lstat(path)
	if err != nil {
		return err
	}
	folder, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return err
	}
	run := &userOpenRun{Name: name, Options: options, Path: path, File: file.Mode(), Folder: folder.Mode(), Before: content}
	if terminal, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), unix.TCGETS); err == nil {
		run.Cooked = terminal.Lflag&unix.ICANON != 0
	}
	if err := noteUserOpenRun(filepath.Join(filepath.Dir(program), "..", "runs"), run); err != nil {
		return err
	}
	lines, commands := userOpenLines(string(content)), bufio.NewScanner(os.Stdin)
	for count := 0; ; count++ {
		fmt.Printf("\x1b[2J\x1b[1;1H%s\x1b[2;1H%s", userOpenHas(name, path), userOpenDid(count))
		fmt.Print("\x1b[3;1H")
		if !commands.Scan() {
			return errors.Join(errors.New("the terminal went away"), commands.Err())
		}
		verb, rest, _ := strings.Cut(commands.Text(), " ")
		switch verb {
		case "line":
			number, text, _ := strings.Cut(rest, " ")
			index, err := strconv.Atoi(number)
			if err != nil || index < 1 || len(lines) < index {
				return fmt.Errorf("the file has no line %q", number)
			}
			lines[index-1] = text + userOpenEnding(lines[index-1])
		case "add":
			lines = userOpenAdd(lines, rest)
		case "save":
			if err := writeUserOpenFile(path, strings.Join(lines, ""), file.Mode().Perm(), slices.Contains(options, userOpenRename)); err != nil {
				return err
			}
		case "fail":
			return errors.New("told to fail")
		case "quit":
			return nil
		default:
			return fmt.Errorf("no command %q", verb)
		}
	}
}

// One line of JSON for each run, whole before the editor draws anything.
func noteUserOpenRun(runs string, run *userOpenRun) error {
	line, err := json.Marshal(run)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(runs, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(line, '\n'))
	return errors.Join(err, file.Close())
}

// Writes the file at its own path or, as many editors do, puts a new one in its place.
func writeUserOpenFile(path, text string, mode fs.FileMode, rename bool) error {
	if !rename {
		return os.WriteFile(path, []byte(text), mode)
	}
	beside := path + "~"
	if err := os.WriteFile(beside, []byte(text), mode); err != nil {
		return err
	}
	return os.Rename(beside, path)
}

// What the editor shows of its file, and of the commands it has carried out.
func userOpenHas(name, path string) string { return name + " has " + path }

// What the editor says after that many commands.
func userOpenDid(count int) string { return "carried out " + strconv.Itoa(count) + " commands" }

// The text's lines with their endings, which together are the text byte for byte. A text that ends in a line break
// has no empty line after it.
func userOpenLines(text string) []string {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// The line's own ending, empty for a last line without one.
func userOpenEnding(line string) string {
	if strings.HasSuffix(line, "\r\n") {
		return "\r\n"
	}
	if strings.HasSuffix(line, "\n") {
		return "\n"
	}
	return ""
}

// Adds a last line that ends as the file's first does.
func userOpenAdd(lines []string, text string) []string {
	ending := "\n"
	if len(lines) != 0 && userOpenEnding(lines[0]) != "" {
		ending = userOpenEnding(lines[0])
	}
	lines = slices.Clone(lines)
	if last := len(lines) - 1; 0 <= last && userOpenEnding(lines[last]) == "" {
		lines[last] += ending
	}
	return append(lines, text+ending)
}

// Puts the named editors in a directory that holds nothing else, so a PATH of it alone has no other editor.
func newUserOpenEditors(t testing.TB, names ...string) *userOpenEditors {
	t.Helper()
	root := t.TempDir()
	editors := &userOpenEditors{bin: filepath.Join(root, "bin"), runs: filepath.Join(root, "runs")}
	if err := os.Mkdir(editors.bin, 0o700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name == userOpenHasty {
			err = os.WriteFile(editors.path(name), []byte(userOpenHastyScript), 0o700)
		} else {
			err = os.Symlink(self, editors.path(name))
		}
		if err != nil {
			t.Fatalf("install the editor %s: %v", name, err)
		}
	}
	return editors
}

// Where the editor of that name stands.
func (self *userOpenEditors) path(name string) string { return filepath.Join(self.bin, name) }

// env with the given editor variables in place of the person's own, and with a PATH that holds these editors alone.
func (self *userOpenEditors) environ(env []string, variables ...string) []string {
	env = slices.DeleteFunc(slices.Clone(env), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return name == "VISUAL" || name == "EDITOR" || name == "PATH"
	})
	return append(append(env, "PATH="+self.bin), variables...)
}

// Every run so far, the oldest first.
func (self *userOpenEditors) all(t testing.TB) []*userOpenRun {
	t.Helper()
	data, err := os.ReadFile(self.runs)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	runs := []*userOpenRun{}
	for line := range bytes.Lines(data) {
		run := &userOpenRun{}
		if err := json.Unmarshal(line, run); err != nil {
			t.Fatalf("read an editor's run %q: %v", line, err)
		}
		runs = append(runs, run)
	}
	return runs
}

// The one run past the first `before`, which is of the named editor.
func (self *userOpenEditors) run(t testing.TB, before int, name string) *userOpenRun {
	t.Helper()
	runs := self.all(t)
	if len(runs) != before+1 || runs[before].Name != name {
		names := []string{}
		for _, run := range runs {
			names = append(names, run.Name)
		}
		t.Fatalf("the editors ran as %v, want %s once after %d runs", names, name, before)
	}
	return runs[before]
}

// Waits for the named editor to take the window with a file, and answers its run.
func (self *userOpenEditors) await(ctx context.Context, t testing.TB, window *userPar12Console, before int, name string) *userOpenRun {
	t.Helper()
	window.awaitText(ctx, t, name+" with a file", name+" has ", userOpenDid(0))
	return self.run(t, before, name)
}

// Gives the editor in the window its commands one by one, and awaits each but the last, which ends the editor.
func (self *userOpenEditors) tell(ctx context.Context, t testing.TB, window *userPar12Console, commands ...string) {
	t.Helper()
	for i, command := range commands {
		window.press(t, command+"\n")
		if i < len(commands)-1 {
			window.awaitText(ctx, t, "the editor's "+command, userOpenDid(i+1))
		}
	}
}

// Waits until what the window painted since its last clearing holds every text. A command's plain output has no rows
// for awaitFrame to read.
func (self *userPar12Console) awaitText(ctx context.Context, t testing.TB, what string, texts ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userPar12ScreenWait)
	defer cancel()
	for {
		self.stateLock.Lock()
		frame, changed := self.frame, self.changed
		self.stateLock.Unlock()
		if !slices.ContainsFunc(texts, func(text string) bool { return !strings.Contains(frame, text) }) {
			open6Showed(open6Laptop, open6TerminalShown, frame)
			return frame
		}
		select {
		case <-changed:
		case <-self.drained:
			// what was painted last may have come with the close
			if frame = self.painted(); !slices.ContainsFunc(texts, func(text string) bool { return !strings.Contains(frame, text) }) {
				return frame
			}
			t.Fatalf("%s's window closed before it showed %s:\n%q", self.agent, what, frame)
		case <-ctx.Done():
			t.Fatalf("%s's window never showed %s: %v\n%q", self.agent, what, ctx.Err(), frame)
		}
	}
}

// The scripted editor is what the cases take it for: it keeps every byte it was not told to change, records what it
// was given, and leaves when told to.
func TestUserOpenEditor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	editors := newUserOpenEditors(t, userOpenVisual, userOpenHasty)
	for _, c := range []struct {
		options  []string
		before   string
		commands []string
		after    string
	}{
		{before: "one\ntwo\n", commands: []string{"add three", "save", "quit"}, after: "one\ntwo\nthree\n"},
		{before: "one\r\ntwo\nthree", commands: []string{"line 2 2", "add four", "save", "quit"}, after: "one\r\n2\nthree\r\nfour\r\n"},
		{options: []string{"--wait", userOpenRename}, before: "\ufeffone\r\n", commands: []string{"add two", "save", "quit"}, after: "\ufeffone\r\ntwo\r\n"},
		{before: "one\n", commands: []string{"add two", "quit"}, after: "one\n"},
	} {
		path, before := filepath.Join(t.TempDir(), "note.md"), len(editors.all(t))
		if err := os.WriteFile(path, []byte(c.before), 0o600); err != nil {
			t.Fatal(err)
		}
		window := startUserPar12Console(t, exec.CommandContext(ctx, editors.path(userOpenVisual), append(slices.Clone(c.options), path)...), "the editor")
		run := editors.await(ctx, t, window, before, userOpenVisual)
		if run.Path != path || string(run.Before) != c.before || run.File.Perm() != 0o600 || !run.Cooked || !slices.Equal(run.Options, c.options) {
			t.Fatalf("the editor noted %+v", run)
		}
		editors.tell(ctx, t, window, c.commands...)
		window.ended(ctx, t)
		if after, err := os.ReadFile(path); err != nil || string(after) != c.after {
			t.Fatalf("%v made %q of %q, want %q: %v", c.commands, after, c.before, c.after, err)
		}
	}
	before := len(editors.all(t))
	if err := exec.CommandContext(ctx, editors.path(userOpenHasty), "/synthetic/note.md").Run(); err != nil {
		t.Fatal(err)
	}
	if run := editors.run(t, before, userOpenHasty); run.Path != "/synthetic/note.md" {
		t.Fatalf("the hasty editor noted %+v", run)
	}
}

// Waits for the window's command to end by itself, and well.
func (self *userPar12Console) ended(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-self.drained:
	case <-ctx.Done():
		t.Fatalf("%s's window did not close: %v\n%q", self.agent, ctx.Err(), self.painted())
	}
	self.terminal.Close()
	if err := self.command.Wait(); err != nil {
		t.Fatalf("%s's window ended: %v\n%q", self.agent, err, self.painted())
	}
	open6Showed(open6Laptop, open6TerminalShown, self.painted())
}
