//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The console of DUE-21 and DUE-22 as a person has it: the real `ur harness`
// on a terminal of its own, what it draws, and the keys typed into it.
package sidecare2e

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

const (
	dueConsoleClear = "\x1b[2J"
	dueConsoleEnter = "\r"
	dueConsoleLeave = "\x04"
)

// See the file header. Safe for concurrent use.
type dueConsole struct {
	command  *exec.Cmd
	terminal *os.File

	stateLock sync.Mutex
	output    []byte
	ended     bool
	changed   chan struct{}
}

// Open the console on one of the host's agents.
func (self *dueHostDesk) console(ctx context.Context, t testing.TB, agent string) *dueConsole {
	t.Helper()
	cli := *self.cli
	cli.env = slices.Clone(cli.env)
	for i, value := range cli.env {
		if value == "TERM=dumb" {
			cli.env[i] = "TERM=xterm-256color"
		}
	}
	console := &dueConsole{command: cli.command(ctx, cli.executable, "harness", "--agent="+agent), changed: make(chan struct{})}
	terminal, err := pty.StartWithSize(console.command, &pty.Winsize{Cols: 240, Rows: 48})
	if err != nil {
		t.Fatalf("open the console: %v", err)
	}
	console.terminal = terminal
	done := make(chan struct{})
	go func() {
		defer close(done)
		console.read()
	}()
	t.Cleanup(func() {
		terminal.Close()
		<-done
		if console.command.ProcessState == nil {
			console.command.Process.Kill()
			console.command.Wait()
		}
	})
	console.await(ctx, t, "the agent "+agent, func(shown string) bool { return strings.Contains(shown, agent) })
	return console
}

// Keep what the console draws until it leaves.
func (self *dueConsole) read() {
	buffer := make([]byte, 4096)
	for {
		n, err := self.terminal.Read(buffer)
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.output = append(self.output, buffer[:n]...)
			// Only the last whole screen and the one being drawn are read again.
			if last := strings.LastIndex(string(self.output), dueConsoleClear); last > 0 {
				if before := strings.LastIndex(string(self.output[:last]), dueConsoleClear); before > 0 {
					self.output = slices.Clone(self.output[before:])
				}
			}
			self.ended = err != nil
			close(self.changed)
			self.changed = make(chan struct{})
		}()
		if err != nil {
			return
		}
	}
}

// What the console shows, without its control sequences. A screen ends by
// placing the cursor. Until then the one before it is still shown.
func (self *dueConsole) shown() (string, bool, <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	drawn := self.output
	if last := strings.LastIndex(string(drawn), dueConsoleClear); last > 0 && drawn[len(drawn)-1] == 'H' {
		drawn = drawn[last:]
	}
	var text strings.Builder
	for i := 0; i < len(drawn); i++ {
		if drawn[i] != '\x1b' || i+1 >= len(drawn) || drawn[i+1] != '[' {
			text.WriteByte(drawn[i])
			continue
		}
		end := i + 2
		for end < len(drawn) && (drawn[end] < '@' || drawn[end] > '~') {
			end++
		}
		if end < len(drawn) && drawn[end] == 'H' {
			text.WriteByte('\n')
		}
		i = end
	}
	return text.String(), self.ended, self.changed
}

// Wait until the console shows what done looks for.
func (self *dueConsole) await(ctx context.Context, t testing.TB, what string, done func(shown string) bool) string {
	t.Helper()
	for {
		shown, ended, changed := self.shown()
		if done(shown) {
			return shown
		}
		if ended {
			t.Fatalf("the console left before it showed %s:\n%s", what, shown)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the console never showed %s: %v\n%s", what, ctx.Err(), shown)
		}
	}
}

// Press keys.
func (self *dueConsole) press(t testing.TB, keys string) {
	t.Helper()
	if _, err := self.terminal.WriteString(keys); err != nil {
		t.Fatalf("type in the console: %v", err)
	}
}

// Type text on the empty prompt, one key at a time, and answer how long each
// took to show.
func (self *dueConsole) echo(ctx context.Context, t testing.TB, text string) []time.Duration {
	t.Helper()
	var took []time.Duration
	for i := range len(text) {
		begun := time.Now()
		self.press(t, text[i:i+1])
		want := "> " + text[:i+1]
		self.await(ctx, t, "the keys "+want, func(shown string) bool { return strings.Contains(shown, want) })
		took = append(took, time.Since(begun))
	}
	return took
}

// Leave the console with its run open.
func (self *dueConsole) leave(t testing.TB) {
	t.Helper()
	self.press(t, dueConsoleLeave)
	if err := self.command.Wait(); err != nil {
		t.Fatalf("leave the console: %v", err)
	}
}
