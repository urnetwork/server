//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An enclave's shell for DUE-18 to DUE-24. The container is the stand-in:
// a directory plays its root, and each command the Harness starts there is a
// real process with a real make, in a process group of its own. Which
// commands start, when, with which tokens and which are stopped stays the
// product's.
package sidecare2e

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// One thread of a build or a test. It tells the test that it began, holds
// until the test lets one worker of its gate go, and tells that it ended.
const dueShellWorker = `#!/bin/bash
root=$(cd "$(dirname "$0")/.." && pwd)
read -r _ _ _ _ group _ < /proc/$$/stat
echo "begin $1 $2 $group" > "$root/events"
read -r _ < "$root/gates/$1"
echo "end $1 $2 $group" > "$root/events"
`

// One worker as the test last heard from it.
type dueShellThread struct {
	gate  string
	name  string
	group int
}

// One command the Harness started.
type dueShellCommand struct {
	Line    string
	Dir     string
	Env     []string
	Started int
	// Set once the command is over.
	Ended  bool
	Killed bool
	group  int
}

// The enclave's root and everything that ran in it.
type dueHostShell struct {
	root   string
	events *os.File
	gates  map[string]*os.File
	// Count a worker that was over before its first line was read as begun.
	// Off, only its end counts.
	lateBegins bool
	// How long await waits before it logs once what the Harness waits for.
	// Zero logs nothing. The wait itself goes on either way.
	quiet time.Duration

	stateLock sync.Mutex
	commands  []*dueShellCommand
	threads   map[dueShellThread]bool
	gone      map[int]bool
	begun     map[string]int
	ended     map[string]int
	peak      int
	invalid   error
	changed   chan struct{}
}

var _ sidecar.HarnessContainer = (*dueHostShell)(nil)

// An empty root with one gate for each kind of worker.
func newDueHostShell(t *testing.T, gates ...string) *dueHostShell {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self := &dueHostShell{root: root, gates: map[string]*os.File{}, threads: map[dueShellThread]bool{}, gone: map[int]bool{},
		begun: map[string]int{}, ended: map[string]int{}, changed: make(chan struct{})}
	for _, directory := range []string{"bin", "gates"} {
		if err := os.Mkdir(filepath.Join(root, directory), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "work"), []byte(dueShellWorker), 0o755); err != nil {
		t.Fatal(err)
	}
	pipe := func(path string) *os.File {
		t.Helper()
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		// Open both ways, so neither side ever waits for the other to open.
		file, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		return file
	}
	for _, gate := range gates {
		self.gates[gate] = pipe(filepath.Join(root, "gates", gate))
	}
	self.events = pipe(filepath.Join(root, "events"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		lines := bufio.NewScanner(self.events)
		for lines.Scan() {
			self.heard(lines.Text())
		}
	}()
	t.Cleanup(func() {
		self.events.Close()
		<-done
	})
	return self
}

// Write one file of the workspace.
func (self *dueHostShell) file(t testing.TB, name, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(self.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// Take one worker's line.
func (self *dueHostShell) heard(line string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	fields := strings.Fields(line)
	if len(fields) != 4 {
		self.invalid = errors.Join(self.invalid, fmt.Errorf("a worker said %q", line))
		self.changedWithLock()
		return
	}
	group, err := strconv.Atoi(fields[3])
	if err != nil {
		self.invalid = errors.Join(self.invalid, err)
	}
	thread := dueShellThread{gate: fields[1], name: fields[2], group: group}
	switch {
	case fields[0] == "begin" && !self.gone[group]:
		self.begun[thread.name]++
		self.threads[thread] = true
		self.peak = max(self.peak, len(self.threads))
	case fields[0] == "begin" && self.lateBegins:
		// Let go at once, it was over before this line was read. It began,
		// but it runs no longer.
		self.begun[thread.name]++
	case fields[0] == "end":
		self.ended[thread.name]++
		delete(self.threads, thread)
	}
	self.changedWithLock()
}

// Wake whoever waits for the shell.
func (self *dueHostShell) changedWithLock() {
	close(self.changed)
	self.changed = make(chan struct{})
}

// Let count workers held at gate go on, now or when they get there.
func (self *dueHostShell) release(t testing.TB, gate string, count int) {
	t.Helper()
	if _, err := self.gates[gate].WriteString(strings.Repeat("\n", count)); err != nil {
		t.Fatal(err)
	}
}

// The container's root, for the host's jobserver.
func (self *dueHostShell) RootHandle() (*os.File, error) { return os.Open(self.root) }

// Start one command. The container's paths become the directory's, as a
// change of root would have it.
func (self *dueHostShell) Exec(ctx context.Context, spec *sidecar.EnclaveContainerExec) (sidecar.EnclaveContainerProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	command := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	command.Dir = filepath.Join(self.root, spec.Dir)
	command.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	for _, value := range spec.Env {
		command.Env = append(command.Env, strings.ReplaceAll(value, "fifo:/", "fifo:"+self.root+"/"))
	}
	command.Stdin, command.Stdout, command.Stderr = spec.Stdin, spec.Stdout, spec.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if err := command.Start(); err != nil {
		return nil, err
	}
	if slices.Contains(spec.Argv[1:], "-n") {
		// The shell only reads the command's syntax and runs nothing.
		return &dueShellProcess{shell: self, started: &dueShellCommand{group: command.Process.Pid}, command: command}, nil
	}
	started := &dueShellCommand{Line: spec.Argv[len(spec.Argv)-1], Dir: spec.Dir, Env: slices.Clone(spec.Env), Started: len(self.commands), group: command.Process.Pid}
	self.commands = append(self.commands, started)
	self.changedWithLock()
	return &dueShellProcess{shell: self, started: started, command: command}, nil
}

// One running command.
type dueShellProcess struct {
	shell   *dueHostShell
	started *dueShellCommand
	command *exec.Cmd
}

// The command's process, which leads its group.
func (self *dueShellProcess) Pid() int { return self.command.Process.Pid }

// The exit code once the command and its output are over.
func (self *dueShellProcess) Wait() (int, error) {
	err := self.command.Wait()
	func() {
		self.shell.stateLock.Lock()
		defer self.shell.stateLock.Unlock()
		self.started.Ended = true
		self.shell.gone[self.started.group] = true
		maps.DeleteFunc(self.shell.threads, func(thread dueShellThread, _ bool) bool { return thread.group == self.started.group })
		self.shell.changedWithLock()
	}()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.Exited() {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// Signal the command and everything it started.
func (self *dueShellProcess) Signal(signal os.Signal) error {
	number, ok := signal.(syscall.Signal)
	if !ok {
		return errors.New("not a signal of this system")
	}
	return syscall.Kill(-self.started.group, number)
}

// See sidecar.EnclaveContainerProcess.
func (self *dueShellProcess) Terminate() error { return self.Signal(syscall.SIGTERM) }

// End the command and everything it started.
func (self *dueShellProcess) Kill() error {
	func() {
		self.shell.stateLock.Lock()
		defer self.shell.stateLock.Unlock()
		self.started.Killed = !self.started.Ended
	}()
	if err := self.Signal(syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// What the shell has done so far.
type dueShellState struct {
	Commands []dueShellCommand
	// The workers running now, and the most there ever were at once.
	Threads []dueShellThread
	Peak    int
	Begun   map[string]int
	Ended   map[string]int
}

// The commands still running, oldest first.
func (self *dueShellState) running() []dueShellCommand {
	return slices.DeleteFunc(slices.Clone(self.Commands), func(command dueShellCommand) bool { return command.Ended })
}

// A copy of the shell's state, and what closes when it changes.
func (self *dueHostShell) state() (*dueShellState, <-chan struct{}, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	state := &dueShellState{Peak: self.peak, Begun: maps.Clone(self.begun), Ended: maps.Clone(self.ended), Threads: slices.Collect(maps.Keys(self.threads))}
	for _, command := range self.commands {
		state.Commands = append(state.Commands, *command)
	}
	return state, self.changed, self.invalid
}

// The goroutines inside the Harness now, equal ones counted together, so that
// a queue that stands still shows which of its calls holds it up.
func dueHarnessStacks() string {
	const width = 48 * 1024
	var all strings.Builder
	if err := pprof.Lookup("goroutine").WriteTo(&all, 1); err != nil {
		return err.Error()
	}
	kept := slices.DeleteFunc(strings.Split(all.String(), "\n\n"), func(stack string) bool {
		return !strings.Contains(stack, "urnetwork/sidecar.(*harness") && !strings.Contains(stack, "urnetwork/sidecar.(*Harness")
	})
	text := strings.Join(kept, "\n\n")
	return text[:min(len(text), width)]
}

// Wait until the shell's state is as wanted.
func (self *dueHostShell) await(ctx context.Context, t testing.TB, what string, want func(*dueShellState) bool) *dueShellState {
	t.Helper()
	var quiet <-chan time.Time
	if self.quiet > 0 {
		timer := time.NewTimer(self.quiet)
		defer timer.Stop()
		quiet = timer.C
	}
	for {
		state, changed, err := self.state()
		if err != nil {
			t.Fatal(err)
		}
		if want(state) {
			return state
		}
		select {
		case <-changed:
		case <-quiet:
			// The world is still whole here. After ctx ends nobody waits any more.
			t.Logf("the enclave is still without %s: %d commands started, %d running, %d threads. The Harness's goroutines:\n%s", what,
				len(state.Commands), len(state.running()), len(state.Threads), dueHarnessStacks())
		case <-ctx.Done():
			t.Fatalf("the enclave never had %s: %d commands started, %d running, %d threads: %v", what, len(state.Commands),
				len(state.running()), len(state.Threads), ctx.Err())
		}
	}
}

// What running commands take of their host.
type dueShellUse struct {
	Memory int64
	Cores  float64
}

// Have host's counters show what the commands running in the shell take, on
// top of the load the test set.
func (self *dueHostShell) measuredBy(host *dueHost, use func(line string) dueShellUse) {
	host.following(func(sample *sidecar.HarnessHostSample) {
		state, _, _ := self.state()
		for _, command := range state.running() {
			took := use(command.Line)
			sample.Available = max(0, sample.Available-took.Memory)
			sample.Load += took.Cores / float64(sample.Logical)
		}
		sample.Load = min(1, sample.Load)
	})
}

// Forget the most threads there were, before the next part of a test.
func (self *dueHostShell) resetPeak() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.peak = len(self.threads)
}
