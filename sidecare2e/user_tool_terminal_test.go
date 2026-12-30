//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A person's terminal for the commands that ask more than one question on
// /dev/tty, or hold it open while the person acts elsewhere, as a sign-in in
// their browser does.

package sidecare2e

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect"
)

// One command on a terminal of its own.
type userToolTerminal struct {
	t       testing.TB
	command *exec.Cmd
	file    *os.File
	monitor *connect.Monitor

	stateLock sync.Mutex
	shown     strings.Builder
	read      int
	ended     bool
}

// Starts command with its input, output and errors on the terminal.
func startUserToolTerminal(t testing.TB, command *exec.Cmd) *userToolTerminal {
	t.Helper()
	return startUserToolTerminalSized(t, command, nil)
}

// startUserToolTerminal with a window of size from the start, nil for one that has none.
func startUserToolTerminalSized(t testing.TB, command *exec.Cmd, size *pty.Winsize) *userToolTerminal {
	t.Helper()
	self := &userToolTerminal{t: t, command: command, monitor: connect.NewMonitor()}
	file, err := pty.StartWithSize(command, size)
	if err != nil {
		t.Fatalf("open the terminal: %v", err)
	}
	self.file = file
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
		file.Close()
	})
	go self.readAll()
	return self
}

// Keeps what the terminal shows until its last process has gone.
func (self *userToolTerminal) readAll() {
	buffer := make([]byte, 4096)
	for {
		count, err := self.file.Read(buffer)
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.shown.Write(buffer[:count])
			// a terminal whose last process has gone reads EIO
			self.ended = self.ended || err != nil
		}()
		self.monitor.NotifyAll()
		if err != nil {
			casePrinted(self.command, self.screen())
			return
		}
	}
}

// Everything shown so far, its lines ended as a file's are.
func (self *userToolTerminal) screen() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.ReplaceAll(self.shown.String(), "\r\n", "\n")
}

// Waits for text past what was read before and answers what stood ahead of it.
func (self *userToolTerminal) expect(text string) string {
	self.t.Helper()
	before, _ := self.expectAny(text)
	return before
}

// Waits for the first of texts past what was read before, and answers what
// stood ahead of it and which it was.
func (self *userToolTerminal) expectAny(texts ...string) (string, int) {
	self.t.Helper()
	for {
		notify := self.monitor.NotifyChannel()
		// read before the screen, so an end seen here has nothing left to show
		ended := self.isEnded()
		unread := self.screen()[self.read:]
		first, found := -1, 0
		for index, text := range texts {
			if at := strings.Index(unread, text); 0 <= at && (first < 0 || at < first) {
				first, found = at, index
			}
		}
		if 0 <= first {
			self.read += first + len(texts[found])
			return unread[:first], found
		}
		if ended {
			self.t.Fatalf("the terminal closed before it showed any of %q, after %q", texts, unread)
		}
		select {
		case <-notify:
		case <-self.t.Context().Done():
			self.t.Fatalf("the terminal never showed any of %q, only %q", texts, unread)
		}
	}
}

// Whether the command has ended.
func (self *userToolTerminal) isEnded() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.ended
}

// Types a line the terminal must not show, once it hides what is typed.
func (self *userToolTerminal) answerHidden(ctx context.Context, line string) {
	self.t.Helper()
	awaitPassiveVaultT3(self.t, ctx, "the terminal to hide what is typed", func(context.Context) (bool, error) {
		mode, err := unix.IoctlGetTermios(int(self.file.Fd()), unix.TCGETS)
		return err == nil && mode.Lflag&unix.ECHO == 0, err
	})
	self.answer(line)
}

// Types one line.
func (self *userToolTerminal) answer(line string) {
	self.t.Helper()
	if _, err := io.WriteString(self.file, line+"\n"); err != nil {
		self.t.Fatalf("answer the terminal: %v", err)
	}
}

// Presses keys, with no Enter of its own.
func (self *userToolTerminal) press(keys string) {
	self.t.Helper()
	if _, err := io.WriteString(self.file, keys); err != nil {
		self.t.Fatalf("press %q at the terminal: %v", keys, err)
	}
}

// Ends the command as a lost terminal does, in the middle of whatever it asks.
func (self *userToolTerminal) kill() {
	self.t.Helper()
	if err := self.command.Process.Kill(); err != nil {
		self.t.Fatalf("end the command: %v", err)
	}
	_ = self.command.Wait()
}

// Waits for the command to end and answers all its terminal showed.
func (self *userToolTerminal) wait() (string, error) {
	self.t.Helper()
	for !self.isEnded() {
		notify := self.monitor.NotifyChannel()
		if self.isEnded() {
			break
		}
		select {
		case <-notify:
		case <-self.t.Context().Done():
			self.t.Fatalf("the command never ended, after %q", self.screen())
		}
	}
	err := self.command.Wait()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || !exit.Exited()) {
		self.t.Fatalf("wait for the command: %v\n%s", err, self.screen())
	}
	return self.screen(), err
}
