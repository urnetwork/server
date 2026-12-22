//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What ATTACH-8 needs of the recorded harness beside
// user_fl_harness_process_test.go: `ur hook --wait`, which a harness runs as a
// child of its own to hear of a task while its session is idle (section 7.12).
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	// The flag of a monitor, which stays for one line a task. Without it the
	// waiter is a shell command that ends with the first task.
	userAttachFollow = "--follow"

	// Longer than a task takes from the phone to the waiter, or a waiter to see
	// that its session is over.
	userAttachWatchBound = 30 * time.Second
)

// One waiter, a child of the harness.
type userAttachWatch struct {
	follow bool
	lines  chan string
	// How the command ended, after its last line.
	ended     chan error
	complaint bytes.Buffer
}

// Starts the waiter by the installed hook's own command, with the call's text
// after its flags.
func (self *userFlHarness) watch(ctx context.Context, call *userFlHarnessCall) error {
	if self.watching != nil || len(self.hooks["Stop"]) == 0 {
		return errors.New("a waiter runs already, or no hook is installed")
	}
	flags := []string{"--wait", "--session", self.sessionId}
	watch := &userAttachWatch{follow: call.Text == userAttachFollow, lines: make(chan string, 16), ended: make(chan error, 1)}
	if watch.follow {
		flags = append(flags, userAttachFollow)
	} else if call.Text != "" {
		return fmt.Errorf("the waiter has no form %q", call.Text)
	}
	command := exec.CommandContext(ctx, "/bin/sh", "-c", self.hooks["Stop"][0]+" "+strings.Join(flags, " "))
	command.Dir, command.Env, command.Stderr = self.project, append(slices.Clone(os.Environ()), "CLAUDE_PROJECT_DIR="+self.project), &watch.complaint
	printed, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return fmt.Errorf("start ur's waiter: %w", err)
	}
	go func() {
		reader := bufio.NewReader(printed)
		var readErr error
		for readErr == nil {
			var line string
			if line, readErr = reader.ReadString('\n'); line != "" {
				watch.lines <- strings.TrimSuffix(line, "\n")
			}
		}
		close(watch.lines)
		if errors.Is(readErr, io.EOF) {
			readErr = nil
		}
		watch.ended <- errors.Join(readErr, command.Wait())
	}()
	self.watching = watch
	return nil
}

// The next task the waiter tells of, which opens a turn of the idle session. A
// monitor's line is a reply of the daemon's. A shell command ends with the
// text, and has to end well.
func (self *userFlHarness) takeWatched(ctx context.Context, reply *userFlHarnessReply) error {
	watch := self.watching
	if watch == nil {
		return errors.New("no waiter runs")
	}
	ctx, cancel := context.WithTimeout(ctx, userAttachWatchBound)
	defer cancel()
	told := []string{}
	for {
		line, open := "", false
		select {
		case line, open = <-watch.lines:
		case <-ctx.Done():
			return fmt.Errorf("the waiter told of no task: %w: %s", ctx.Err(), told)
		}
		if open {
			told = append(told, line)
		}
		if !open || watch.follow {
			break
		}
	}
	if watch.follow {
		var task struct {
			Session string `json:"session"`
			Kind    string `json:"kind"`
			Text    string `json:"text"`
		}
		if len(told) == 0 || json.Unmarshal([]byte(told[0]), &task) != nil || task.Kind != "task" || task.Session != self.sessionId || task.Text == "" {
			return fmt.Errorf("the monitor's line is no task: %q: %s", told, watch.complaint.String())
		}
		reply.Task = task.Text
	} else {
		self.watching = nil
		if err := <-watch.ended; err != nil || len(told) == 0 {
			return fmt.Errorf("the waiting command ended %w after %q: %s", err, told, watch.complaint.String())
		}
		reply.Task = strings.Join(told, "\n")
	}
	self.stopActive = false
	if err := self.keep(userFlHarnessBlock{role: "user", kind: "message", text: reply.Task}); err != nil {
		return err
	}
	return self.ask(ctx, reply)
}

// The session is over, and a waiter it leaves behind has to end by itself with
// no further task.
func (self *userFlHarness) endWatch(ctx context.Context) error {
	watch := self.watching
	if watch == nil {
		return nil
	}
	self.watching = nil
	ctx, cancel := context.WithTimeout(ctx, userAttachWatchBound)
	defer cancel()
	for {
		select {
		case line, open := <-watch.lines:
			if open {
				return fmt.Errorf("the ended session's waiter told of %q", line)
			}
			err := <-watch.ended
			fmt.Fprintf(os.Stderr, "ur's waiter ended with the session: %v: %s\n", err, strings.TrimSpace(watch.complaint.String()))
			return nil
		case <-ctx.Done():
			return fmt.Errorf("ur's waiter outlived its session: %w", ctx.Err())
		}
	}
}
