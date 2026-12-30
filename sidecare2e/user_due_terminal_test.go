//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Dana's terminal, open beside her app for as long as a run takes. It is the
// real ur binary on a pseudoterminal, so what she types goes through the same
// line editor and daemon socket as at her own desk.
package sidecare2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

// One ur command in a terminal and everything it has shown.
type due26Terminal struct {
	cmd      *exec.Cmd
	file     *os.File
	finished chan error
	quitting bool

	stateLock sync.Mutex
	output    bytes.Buffer
}

// Attaches ur harness to a named agent and waits until it takes a prompt.
func openDue26Terminal(ctx context.Context, t testing.TB, cli *userGatewayCli, name string) *due26Terminal {
	t.Helper()
	self := startDue26Terminal(ctx, t, cli, "harness", "--agent="+name)
	self.awaitText(ctx, t, "Type to prompt")
	return self
}

// Starts one ur command in a terminal of its own.
func startDue26Terminal(ctx context.Context, t testing.TB, cli *userGatewayCli, args ...string) *due26Terminal {
	t.Helper()
	cmd := cli.command(ctx, cli.executable, args...)
	file, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	self := &due26Terminal{cmd: cmd, file: file, finished: make(chan error, 1)}
	read := make(chan struct{})
	go func() {
		defer close(read)
		var buffer [4096]byte
		for {
			n, err := file.Read(buffer[:])
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.output.Write(buffer[:n])
			}()
			if err != nil {
				return
			}
		}
	}()
	go func() {
		<-read
		casePrinted(cmd, self.text())
		self.finished <- cmd.Wait()
	}()
	userVariantCleanup(t, func() {
		if !self.quitting {
			cmd.Process.Kill()
			<-self.finished
		}
		file.Close()
	})
	return self
}

// Everything shown so far.
func (self *due26Terminal) text() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.output.String()
}

// Waits until the terminal shows the text.
func (self *due26Terminal) awaitText(ctx context.Context, t testing.TB, text string) {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for !strings.Contains(self.text(), text) {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("the terminal never showed %q: %v (%s)", text, ctx.Err(), self.text())
		}
	}
}

// Types one line.
func (self *due26Terminal) enter(t testing.TB, line string) {
	t.Helper()
	if _, err := self.file.WriteString(line + "\n"); err != nil {
		t.Fatalf("type in the terminal: %v", err)
	}
}

// Leaves the run open and the terminal closed, as /quit does.
func (self *due26Terminal) quit(ctx context.Context, t testing.TB) {
	t.Helper()
	self.enter(t, "/quit")
	select {
	case err := <-self.finished:
		self.quitting = true
		if err != nil {
			t.Fatalf("the terminal ended with %v (%s)", err, self.text())
		}
	case <-ctx.Done():
		t.Fatalf("the terminal did not quit: %v (%s)", ctx.Err(), self.text())
	}
}
