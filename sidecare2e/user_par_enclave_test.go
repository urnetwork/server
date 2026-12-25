//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// build1, the enclave in the person's own cloud, as PAR-3 and PAR-5 reach it. Its Sidecar, its daemon, its Harness in
// the enclave profile and the agents' container the Harness runs commands in are the product's. The runner has no
// cloud guest, so userParContainer answers what the guest's kernel does for that container: its root is a directory
// here, and each command is a real process group that a kill ends whole. The image's go, git and cat are commands the
// test can hold and let end.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/urnetwork/sidecar"
)

// The image's program of each name: it tells the test it runs, then prints what the test gives it and, for a program
// the runner has, runs that.
const userParProgram = `#!/bin/bash
name=${0##*/}
gate=$(dirname "$0")/../gates/$(printf '%s' "$name $*" | tr -c 'A-Za-z0-9.' '-')
status=0
if [[ -p $gate ]]; then
    exec 3< "$gate"
    echo held > "$gate.held"
    cat_program <&3
    exec 3<&-
    if [[ -f $gate.status ]]; then status=$(< "$gate.status"); fi
fi
real="$(dirname "$0")/../real/$name"
if [[ -x $real ]]; then exec "$real" "$@"; fi
exit "$status"
`

// See the file header. It implements the seam the enclave's own build fills with systemd-nspawn. Safe for concurrent
// use.
type userParContainer struct {
	// the agents' root directory, which holds the Go repo
	root  string
	bin   string
	gates string
	// Adjusts a command before it starts, for a case whose agents name the container's own folders in it; nil starts it
	// as it came.
	prepare func(cmd *exec.Cmd)

	stateLock sync.Mutex
	runs      []*userParRun
}

var _ sidecar.EnclaveContainerSystem = (*userParContainer)(nil)
var _ sidecar.EnclaveContainerFirewall = (*userParContainer)(nil)

// One command as the container ran it.
type userParRun struct {
	command string
	// the user id it entered the container as, "" for one that entered none
	user    string
	process int
	// closed once it and all it started are gone
	done chan struct{}
}

// A container's root, its programs and the gates that hold them, in folders of the test's.
func newUserParContainer(t testing.TB) *userParContainer {
	t.Helper()
	base := t.TempDir()
	container := &userParContainer{root: filepath.Join(base, "root"), bin: filepath.Join(base, "bin"), gates: filepath.Join(base, "gates")}
	realDir := filepath.Join(base, "real")
	for _, dir := range []string{container.root, container.bin, container.gates, realDir} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	catBinary, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	program := strings.ReplaceAll(userParProgram, "cat_program", catBinary)
	for _, name := range []string{"go", "git", "cat"} {
		if err := os.WriteFile(filepath.Join(container.bin, name), []byte(program), 0o755); err != nil {
			t.Fatal(err)
		}
		if name == "go" {
			// the runner has no Go toolchain, so what go prints is all the test's
			continue
		}
		binary, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(binary, filepath.Join(realDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, run := range container.started() {
			syscall.Kill(-run.process, syscall.SIGKILL)
		}
	})
	return container
}

// Starts the agents' container and gives it to settings' Harness, as the enclave's daemon does at boot.
func (self *userParContainer) serve(t testing.TB, settings *sidecar.SidecarSettings) {
	t.Helper()
	containerSettings := sidecar.DefaultEnclaveContainerSettings()
	// no user namespace here: the container's root is the runner's own user
	containerSettings.Agents.UidBase, containerSettings.Agents.UidCount = uint32(os.Getuid()), 1
	containerSettings.ExecSearchPath = self.bin + ":/usr/bin:/bin"
	container, err := sidecar.NewEnclaveContainer(&sidecar.EnclaveContainerArgs{
		Settings: containerSettings, Role: sidecar.EnclaveContainerRoleAgents, System: self, Firewall: self,
	})
	if err != nil {
		t.Fatalf("plan build1's container: %v", err)
	}
	if err := container.Start(t.Context()); err != nil {
		t.Fatalf("start build1's container: %v", err)
	}
	sidecar.ServeEnclaveContainerForTest(t, settings.Harness, container)
	t.Cleanup(func() {
		if err := container.Stop(context.Background()); err != nil {
			t.Errorf("stop build1's container: %v", err)
		}
	})
}

// Every command so far, in the order they started.
func (self *userParContainer) started() []*userParRun {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.runs)
}

// The commands that still run.
func (self *userParContainer) running() []string {
	commands := []string{}
	for _, run := range self.started() {
		select {
		case <-run.done:
		default:
			commands = append(commands, run.command)
		}
	}
	return commands
}

// The one run of command, which the container must have started.
func (self *userParContainer) run(t testing.TB, command string) *userParRun {
	t.Helper()
	runs := slices.DeleteFunc(self.started(), func(run *userParRun) bool { return run.command != command })
	if len(runs) != 1 {
		t.Fatalf("build1 ran %q %d times", command, len(runs))
	}
	return runs[0]
}

// Whether nothing of the command's process group is left.
func (self *userParRun) gone() bool {
	select {
	case <-self.done:
		return errors.Is(syscall.Kill(-self.process, 0), syscall.ESRCH)
	default:
		return false
	}
}

// Waits until the command ended.
func (self *userParRun) wait(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-self.done:
	case <-ctx.Done():
		t.Fatalf("wait for %q to end: %v", self.command, ctx.Err())
	}
}

// Clones a repo of the person's as root, a workspace its agents work in.
func (self *userParMachine) clone(ctx context.Context, t testing.TB, repoId sidecar.Id, root string) {
	t.Helper()
	awaitWorldRepoKeys(t, ctx, self.desk.world, self.desk.network, repoId)
	self.git.run("clone", "--quiet", "ur://"+self.git.label+"/id:"+repoId.String(), root)
}

// Any kernel will do.
func (self *userParContainer) CheckKernel() error { return nil }

// The root is there already.
func (self *userParContainer) PrepareRoot(context.Context, *sidecar.EnclaveContainerPlan) error {
	return nil
}

// The test's end removes the root.
func (self *userParContainer) ReleaseRoot(*sidecar.EnclaveContainerPlan) error { return nil }

// The container's first process: it runs until the daemon stops the container.
func (self *userParContainer) Start(context.Context, *sidecar.EnclaveContainerCommand) (sidecar.EnclaveContainerProcess, error) {
	process := &userParSupervisor{done: make(chan struct{})}
	process.end = sync.OnceFunc(func() { close(process.done) })
	return process, nil
}

// The test process leads the container.
func (self *userParContainer) Leader(*sidecar.EnclaveContainerPlan) (int, error) {
	return os.Getpid(), nil
}

// The commands stay in the test's own cgroup.
func (self *userParContainer) PrepareExecCgroup(*sidecar.EnclaveContainerPlan) error { return nil }

// The container has the test's own network.
func (self *userParContainer) ConfigureNetwork(context.Context, int, *sidecar.EnclaveContainerNetwork) error {
	return nil
}

// The one root, whichever container asks.
func (self *userParContainer) OpenRoot(int) (*os.File, error) { return os.Open(self.root) }

// A copy that no started process inherits.
func (self *userParContainer) Dup(file *os.File) (*os.File, error) {
	descriptor, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(descriptor)
	return os.NewFile(uintptr(descriptor), file.Name()), nil
}

// Nothing listens inside this container.
func (self *userParContainer) Listen(int, string, string) (net.Listener, error) {
	return nil, errors.New("nothing listens inside this container")
}

// The container has no pid namespace of its own.
func (self *userParContainer) NamespacePid(int, int) (int, bool) { return 0, false }

// Any container may use the network.
func (self *userParContainer) AdmitContainer(context.Context, *sidecar.EnclaveContainerNetwork) error {
	return nil
}

// Admitting a container left nothing to undo.
func (self *userParContainer) WithdrawContainer(context.Context, *sidecar.EnclaveContainerNetwork) error {
	return nil
}

// Runs the program nsenter would run in the container, in the directory it names beneath the container's root and a
// process group of its own.
func (self *userParContainer) Run(_ context.Context, command *sidecar.EnclaveContainerCommand) (sidecar.EnclaveContainerProcess, error) {
	program := slices.Index(command.Argv[2:], "--")
	if program < 0 || len(command.Argv) <= program+3 {
		return nil, fmt.Errorf("build1 got no program: %v", command.Argv)
	}
	entered, argv := command.Argv[2:program+2], command.Argv[program+3:]
	dir := self.root
	for _, argument := range entered {
		if name, found := strings.CutPrefix(argument, "--wdns="); found {
			dir = filepath.Join(self.root, name)
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, slices.Clone(command.Env)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = command.Stdin, command.Stdout, command.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if self.prepare != nil {
		self.prepare(cmd)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	run := &userParRun{command: argv[len(argv)-1], process: cmd.Process.Pid, done: make(chan struct{})}
	if slices.Contains(argv, "-n") {
		run.command = "syntax of " + run.command
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.runs = append(self.runs, run)
	return &userParProcess{cmd: cmd, run: run}, nil
}

// The container's supervisor.
type userParSupervisor struct {
	done chan struct{}
	end  func()
}

// The test process stands for the supervisor.
func (self *userParSupervisor) Pid() int { return os.Getpid() }

// Waits until the supervisor was ended.
func (self *userParSupervisor) Wait() (int, error) {
	<-self.done
	return 0, nil
}

// A signal changes nothing.
func (self *userParSupervisor) Signal(os.Signal) error { return nil }

// Ends the supervisor.
func (self *userParSupervisor) Terminate() error {
	self.end()
	return nil
}

// Ends the supervisor.
func (self *userParSupervisor) Kill() error {
	self.end()
	return nil
}

// One command, its kill reaching everything it started.
type userParProcess struct {
	cmd *exec.Cmd
	run *userParRun
}

// The command's own process.
func (self *userParProcess) Pid() int { return self.run.process }

// The exit code, once the command has ended.
func (self *userParProcess) Wait() (int, error) {
	err := self.cmd.Wait()
	close(self.run.done)
	var ended *exec.ExitError
	if err != nil && !errors.As(err, &ended) {
		return -1, err
	}
	return self.cmd.ProcessState.ExitCode(), nil
}

// Signals the command and all it started.
func (self *userParProcess) Signal(signal os.Signal) error {
	return syscall.Kill(-self.run.process, signal.(syscall.Signal))
}

// Asks the command and all it started to end.
func (self *userParProcess) Terminate() error { return self.Signal(syscall.SIGTERM) }

// Kills the command and all it started. One that has ended is no error.
func (self *userParProcess) Kill() error {
	if err := self.Signal(syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// One command of the image the test holds: it runs, and ends when the test lets it.
type userParGate struct {
	command string
	path    string
	writer  *os.File
	held    chan struct{}
	fault   error
	release func()
}

// Holds the next run of command, one of the image's programs with its arguments.
func (self *userParContainer) hold(t testing.TB, command string) *userParGate {
	t.Helper()
	name := []byte(command)
	for index, character := range name {
		if !(character == '.' || '0' <= character && character <= '9' || 'A' <= character && character <= 'Z' || 'a' <= character && character <= 'z') {
			name[index] = '-'
		}
	}
	gate := &userParGate{command: command, path: filepath.Join(self.gates, string(name)), held: make(chan struct{})}
	for _, path := range []string{gate.path, gate.path + ".held"} {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// open for reading too, so neither open waits for the command
	writer, err := os.OpenFile(gate.path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	told, err := os.OpenFile(gate.path+".held", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	gate.writer = writer
	go func() {
		if _, err := io.ReadFull(told, make([]byte, len("held\n"))); err != nil {
			gate.fault = err
		}
		close(gate.held)
	}()
	gate.release = sync.OnceFunc(func() {
		writer.Close()
		os.Remove(gate.path)
	})
	t.Cleanup(func() {
		gate.release()
		told.Close()
	})
	return gate
}

// Waits until the command runs and is held.
func (self *userParGate) await(ctx context.Context, t testing.TB) {
	t.Helper()
	select {
	case <-self.held:
		if self.fault != nil {
			t.Fatalf("hold %q: %v", self.command, self.fault)
		}
	case <-ctx.Done():
		t.Fatalf("wait for build1 to run %q: %v", self.command, ctx.Err())
	}
}

// Prints text as the held command's own output.
func (self *userParGate) print(t testing.TB, text string) {
	t.Helper()
	if _, err := self.writer.WriteString(text); err != nil {
		t.Fatalf("print from %q: %v", self.command, err)
	}
}

// Lets the command end with status. The test must have awaited it, or what it printed could be lost.
func (self *userParGate) end(t testing.TB, status int) {
	t.Helper()
	if err := os.WriteFile(self.path+".status", []byte(fmt.Sprint(status)), 0o600); err != nil {
		t.Fatal(err)
	}
	self.release()
}
