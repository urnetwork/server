//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The laptop's console as a person has it: the real `ur harness` on a terminal of its own, its last whole screen, and
// the keys she types.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/creack/pty"

	"github.com/urnetwork/connect"
)

const (
	userParConsoleClear = "\x1b[2J"
	userParKeyEnter     = "\r"
	userParKeyDown      = "\x1b[B"
	userParKeyEscape    = "\x1b"
	userParKeyDetach    = "\x04"
)

// See the file header. Safe for concurrent use.
type userParConsole struct {
	ctx      context.Context
	settings *userParDeskSettings
	command  *exec.Cmd
	terminal *os.File
	monitor  *connect.Monitor

	stateLock sync.Mutex
	output    []byte
	ended     bool
	fault     error
}

// Opens the console on one of the laptop's agents.
func (self *userParMachine) console(ctx context.Context, t testing.TB, agent *userParAgent) *userParConsole {
	t.Helper()
	cli := *self.cli
	cli.env = slices.Clone(cli.env)
	for index, value := range cli.env {
		if value == "TERM=dumb" {
			cli.env[index] = "TERM=xterm-256color"
		}
	}
	console := &userParConsole{ctx: ctx, settings: self.desk.settings, monitor: connect.NewMonitor(),
		command: cli.command(ctx, cli.executable, "harness", "--agent="+agent.Name())}
	terminal, err := pty.StartWithSize(console.command, &pty.Winsize{Cols: 240, Rows: 48})
	if err != nil {
		t.Fatalf("open the console: %v", err)
	}
	console.terminal = terminal
	go console.read()
	console.await(t, "the console to open", func(screen string) bool { return strings.Contains(screen, agent.Name()) })
	return console
}

// Keeps what the console draws until it leaves.
func (self *userParConsole) read() {
	var buffer [4096]byte
	for {
		n, err := self.terminal.Read(buffer[:])
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.output = append(self.output, buffer[:n]...)
			// only the last whole screen and the one being drawn are read again
			if first := strings.LastIndex(string(self.output), userParConsoleClear); 0 < first {
				if before := strings.LastIndex(string(self.output[:first]), userParConsoleClear); 0 < before {
					self.output = slices.Clone(self.output[before:])
				}
			}
			if err != nil {
				self.ended = true
				if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EIO) {
					self.fault = err
				}
			}
		}()
		self.monitor.NotifyAll()
		if err != nil {
			return
		}
	}
}

// How the console ends a screen: its footer's pills, one row on this terminal, then the cursor's place.
var userParConsoleWhole = regexp.MustCompile(`[\[<]Balance[\]>][^\x1b]*(?:\x1b\[[0-9;]*m[^\x1b]*)*\x1b\[[0-9]+;[0-9]+H$`)

// The last screen drawn whole, its rows on their own lines, or "" before the first.
func (self *userParConsole) screen() (string, bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	screens := strings.Split(string(self.output), userParConsoleClear)
	last := screens[len(screens)-1]
	if !userParConsoleWhole.MatchString(last) {
		if len(screens) < 2 {
			return "", self.ended, self.fault
		}
		last = screens[len(screens)-2]
	}
	return userParConsoleText(last), self.ended, self.fault
}

// A drawn screen without its control sequences, each cursor move a new line.
func userParConsoleText(drawn string) string {
	text := strings.Builder{}
	for index := 0; index < len(drawn); index++ {
		if drawn[index] != '\x1b' || len(drawn) <= index+1 || drawn[index+1] != '[' {
			text.WriteByte(drawn[index])
			continue
		}
		end := index + 2
		for end < len(drawn) && (drawn[end] < '@' || '~' < drawn[end]) {
			end++
		}
		if end < len(drawn) && drawn[end] == 'H' {
			text.WriteByte('\n')
		}
		index = end
	}
	return text.String()
}

// Waits, within the bound of one shown event, until done holds for the console's screen.
func (self *userParConsole) await(t testing.TB, what string, done func(screen string) bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, self.settings.ShownTimeout)
	defer cancel()
	for {
		changed := self.monitor.NotifyChannel()
		screen, ended, fault := self.screen()
		if screen != "" && done(screen) {
			return screen
		}
		if ended {
			t.Fatalf("the console left before %s: %v\n%s", what, fault, screen)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v; the console showed\n%s", what, ctx.Err(), screen)
		}
	}
}

// Waits until the console's Needs you counts count, its pill gone at 0.
func (self *userParConsole) awaitNeedsYou(t testing.TB, count int) string {
	t.Helper()
	return self.await(t, fmt.Sprintf("Needs you %d in the console", count), func(screen string) bool {
		if count == 0 {
			return !strings.Contains(screen, "[Needs you") && !strings.Contains(screen, "<Needs you")
		}
		return strings.Contains(screen, fmt.Sprintf("Needs you %d", count))
	})
}

// Types text, or the keys it holds.
func (self *userParConsole) keys(t testing.TB, text string) {
	t.Helper()
	if _, err := self.terminal.WriteString(text); err != nil {
		t.Fatalf("type in the console: %v", err)
	}
}

// Leaves the console with its run open, and waits for ur to end.
func (self *userParConsole) close(t testing.TB) {
	t.Helper()
	defer self.terminal.Close()
	self.keys(t, userParKeyDetach)
	if err := self.command.Wait(); err != nil {
		t.Fatalf("leave the console: %v", err)
	}
}
