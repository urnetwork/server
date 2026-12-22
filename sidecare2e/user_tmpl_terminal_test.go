//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The TMPL cases' person at a terminal: any `ur` on one of its own, the screen or the question it shows, and the keys
// they type.
package sidecare2e

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/creack/pty"

	"github.com/urnetwork/connect"
)

const (
	tmplKeyUp = "\x1b[A"
)

// How a takeover ends a screen: with the cursor's place.
var tmplTerminalWhole = regexp.MustCompile(`\x1b\[[0-9]+;[0-9]+H$`)

// One `ur` on a terminal of its own. Safe for concurrent use.
type tmplTerminal struct {
	*userParConsole
}

// Starts command, which reads and draws on its own terminal alone.
func openTmplTerminal(ctx context.Context, t testing.TB, command *exec.Cmd) *tmplTerminal {
	t.Helper()
	command.Env = slices.Clone(command.Env)
	for index, value := range command.Env {
		if value == "TERM=dumb" {
			command.Env[index] = "TERM=xterm-256color"
		}
	}
	console := &userParConsole{ctx: ctx, settings: defaultUserParDeskSettings(), monitor: connect.NewMonitor(), command: command}
	terminal, err := pty.StartWithSize(command, &pty.Winsize{Cols: 200, Rows: 48})
	if err != nil {
		t.Fatalf("open a terminal: %v", err)
	}
	console.terminal = terminal
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
		terminal.Close()
	})
	go console.read()
	return &tmplTerminal{userParConsole: console}
}

// What the terminal shows: the last screen drawn whole, or every line of a command that draws none.
func (self *tmplTerminal) shown() (string, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	screens := strings.Split(string(self.output), userParConsoleClear)
	last := screens[len(screens)-1]
	if 1 < len(screens) && !self.ended && !tmplTerminalWhole.MatchString(last) {
		last = screens[len(screens)-2]
	}
	return strings.ReplaceAll(userParConsoleText(last), "\r\n", "\n"), self.ended
}

// Waits, within the bound of one shown event, until the terminal shows every one of texts.
func (self *tmplTerminal) awaits(t testing.TB, what string, texts ...string) string {
	t.Helper()
	return self.awaitShown(t, what, func(shown string) bool {
		return !slices.ContainsFunc(texts, func(text string) bool { return !strings.Contains(shown, text) })
	})
}

// Waits until done holds for what the terminal shows.
func (self *tmplTerminal) awaitShown(t testing.TB, what string, done func(shown string) bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, self.settings.ShownTimeout)
	defer cancel()
	for {
		changed := self.monitor.NotifyChannel()
		shown, ended := self.shown()
		if done(shown) {
			return shown
		}
		if ended {
			t.Fatalf("ur ended before %s:\n%s", what, shown)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v; the terminal showed\n%s", what, ctx.Err(), shown)
		}
	}
}

// Waits for the command to end, and answers its exit code and everything it still shows.
func (self *tmplTerminal) end(t testing.TB) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, self.settings.ShownTimeout)
	defer cancel()
	for {
		changed := self.monitor.NotifyChannel()
		shown, ended := self.shown()
		if ended {
			err := self.command.Wait()
			if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) {
				t.Fatalf("wait for ur: %v", err)
			}
			return self.command.ProcessState.ExitCode(), shown
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("ur did not end: %v; the terminal showed\n%s", ctx.Err(), shown)
		}
	}
}
