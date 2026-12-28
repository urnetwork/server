package server

// Tests of the scrubbing parent (scrub_supervisor.go). Each runs this test
// binary as a child standing for a main, opted in to the scrubbing parent as
// every built main is (scrubSuperviseTestEnv), with the deployment key in its
// vault. A child runs one Test...Child function, which skips unless its
// parent test set the variable it reads.

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect/v2026"
)

// A child process standing for a main: this test binary running only
// childTest, with the vault's log.yml holding the synthetic key and env
// added, opted in to the scrubbing parent when supervised.
func testingScrubChild(t *testing.T, childTest string, supervised bool, env ...string) *exec.Cmd {
	t.Helper()
	return testingScrubChildWithLogYaml(t, childTest, supervised, testingLogVaultYaml(), env...)
}

// testingScrubChild with logYaml as the vault's log.yml, or no log.yml where
// logYaml is empty, as a deployment without a log key has none.
func testingScrubChildWithLogYaml(t *testing.T, childTest string, supervised bool, logYaml string, env ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	vaultHome := t.TempDir()
	if logYaml != "" {
		if err := os.WriteFile(vaultHome+"/log.yml", []byte(logYaml), 0600); err != nil {
			t.Fatal(err)
		}
	}
	child := exec.Command(executable, "-test.run=^"+childTest+"$", "-test.count=1")
	child.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		// a test binary reads a vault only below its temp directory
		"TMPDIR=" + os.TempDir(),
		"GOTMPDIR=" + os.Getenv("GOTMPDIR"),
		"HOME=" + t.TempDir(),
		"WARP_HOME=" + t.TempDir(),
		"WARP_VAULT_HOME=" + vaultHome,
	}, env...)
	if supervised {
		child.Env = append(child.Env, scrubSuperviseTestEnv+"=1")
	}
	// the generator this test binary's TestMain prepared, which a child would
	// otherwise build again (release_gate_generator_test.go)
	if record, ok := os.LookupEnv(releaseGateSuiteGeneratorEnvironment); ok {
		child.Env = append(child.Env, releaseGateSuiteGeneratorEnvironment+"="+record)
	}
	return child
}

// The child of TestScrubbingParentReportsAPanicScrubbed: a main that scrubs
// its logs and panics, in a goroutine or in main, with an error naming a
// network and an address.
func TestScrubbingParentPanicChild(t *testing.T) {
	networkId := os.Getenv("URNETWORK_SCRUB_PARENT_PANIC_NETWORK_ID")
	if networkId == "" {
		t.Skip("run by TestScrubbingParentReportsAPanicScrubbed")
	}
	logs := ScrubCommandLogs()
	defer logs.Flush()
	failure := fmt.Errorf("synthetic failure for network %s from 203.0.113.9", networkId)
	if os.Getenv("URNETWORK_SCRUB_PARENT_PANIC_IN") == "main" {
		panic(failure)
	}
	go func() {
		panic(failure)
	}()
	time.Sleep(time.Minute)
}

// A panic that ends the process, in a goroutine or in main, is reported
// through the scrubber with its stack: its id hashed and its address
// scrubbed. A goroutine's panic used to be lost: the runtime stops every
// goroutine before it writes the report, the scrubber's reader among them, so
// the report stayed in the scrubber's pipe as the process ended, and the log
// had no line of it.
func TestScrubbingParentReportsAPanicScrubbed(t *testing.T) {
	for _, panicIn := range []string{"goroutine", "main"} {
		networkId := connect.NewId()
		child := testingScrubChild(t, "TestScrubbingParentPanicChild", true,
			"URNETWORK_SCRUB_PARENT_PANIC_NETWORK_ID="+networkId.String(),
			"URNETWORK_SCRUB_PARENT_PANIC_IN="+panicIn,
		)
		before := time.Now()
		output, err := child.CombinedOutput()
		after := time.Now()
		exitErr, ok := err.(*exec.ExitError)
		if !ok || exitErr.ExitCode() != 2 {
			t.Fatalf("%s: the child ended with %v, want the panic status 2: %q", panicIn, err, output)
		}
		if strings.Contains(string(output), networkId.String()) || strings.Contains(string(output), "203.0.113.9") {
			t.Fatalf("%s: the panic's id or address reached the descriptor: %q", panicIn, output)
		}
		tokens := testingLogTokens(connect.LogIdKindId, networkId[:], before, after)
		found := false
		for _, token := range tokens {
			if strings.Contains(string(output), "panic: synthetic failure for network "+token+" from [scrubbed]\n") {
				found = true
			}
		}
		if !found || !strings.Contains(string(output), "goroutine ") {
			t.Fatalf("%s: the panic was not reported with its token and stack (tokens %v): %q", panicIn, tokens, output)
		}
	}
}

// The child of TestScrubbingParentForwardsASignalAndTheExitCode: a main that
// says where it runs, waits for SIGTERM, and exits 7 when it comes.
func TestScrubbingParentSignalChild(t *testing.T) {
	networkId := os.Getenv("URNETWORK_SCRUB_PARENT_SIGNAL_NETWORK_ID")
	if networkId == "" {
		t.Skip("run by TestScrubbingParentForwardsASignalAndTheExitCode")
	}
	logs := ScrubCommandLogs()
	terminated := make(chan os.Signal, 1)
	signal.Notify(terminated, syscall.SIGTERM)
	fmt.Fprintf(os.Stderr, "ready pid %d parent %d\n", os.Getpid(), os.Getppid())
	<-terminated
	fmt.Fprintf(os.Stderr, "terminated network %s\n", networkId)
	logs.Exit(7)
}

// A main runs as the child of the scrubbing parent: a SIGTERM sent to the
// parent, as a container's stop sends it to its first process, reaches the
// main, whose exit code the parent exits with, and what the main writes as it
// stops is scrubbed.
func TestScrubbingParentForwardsASignalAndTheExitCode(t *testing.T) {
	networkId := connect.NewId()
	child := testingScrubChild(t, "TestScrubbingParentSignalChild", true,
		"URNETWORK_SCRUB_PARENT_SIGNAL_NETWORK_ID="+networkId.String(),
	)
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			child.Process.Kill()
			child.Wait()
		}
	}()
	// the lines before the main's own, such as the env package's at init
	reader := bufio.NewReader(stderr)
	ready := ""
	for !strings.HasPrefix(ready, "ready pid ") {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("the child never said it was ready: %v: %q", err, ready+line)
		}
		ready = line
	}
	var pid, parent int
	if _, err := fmt.Sscanf(ready, "ready pid %d parent %d\n", &pid, &parent); err != nil {
		t.Fatalf("the child's first line %q: %v", ready, err)
	}
	if parent != child.Process.Pid || pid == child.Process.Pid {
		t.Fatalf("the main ran as pid %d with parent %d, not as the child of the scrubbing parent %d", pid, parent, child.Process.Pid)
	}
	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	err = child.Wait()
	after := time.Now()
	output := ready + string(rest)
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 7 {
		t.Fatalf("the parent ended with %v, want the main's exit code 7: %q", err, output)
	}
	if strings.Contains(output, networkId.String()) {
		t.Fatalf("the main's id reached the descriptor: %q", output)
	}
	tokens := testingLogTokens(connect.LogIdKindId, networkId[:], before, after)
	if !containsAnyToken(output, tokens) || !strings.Contains(output, "terminated network h:") {
		t.Fatalf("the main's last line did not arrive scrubbed (tokens %v): %q", tokens, output)
	}
}

// The child of TestScrubbingParentReturnsTheChildsExitCode: a main that fails
// at once, saying where it runs.
func TestScrubbingParentExitChild(t *testing.T) {
	networkId := os.Getenv("URNETWORK_SCRUB_PARENT_EXIT_NETWORK_ID")
	if networkId == "" {
		t.Skip("run by TestScrubbingParentReturnsTheChildsExitCode")
	}
	logs := ScrubCommandLogs()
	fmt.Fprintf(os.Stderr, "failed for network %s from 203.0.113.9 as pid %d with parent %d\n", networkId, os.Getpid(), os.Getppid())
	logs.Exit(3)
}

// A main starts the scrubbing parent only with the deployment's log key. With
// no log.yml it scrubs in its own process, its identifiers dropped for
// markers, and stays the process its caller started: a container's first
// process, whose start a monitor older than the scrubbing parent joins with
// the main's own (monitor provider_connections_native.go). So services that
// roll out before their log key keep that monitor's censuses matching. With
// the key, the main runs as the scrubbing parent's child.
func TestScrubbingParentStartsOnlyWithALogKey(t *testing.T) {
	for _, withKey := range []bool{false, true} {
		networkId := connect.NewId()
		logYaml := ""
		if withKey {
			logYaml = testingLogVaultYaml()
		}
		child := testingScrubChildWithLogYaml(t, "TestScrubbingParentExitChild", true, logYaml,
			"URNETWORK_SCRUB_PARENT_EXIT_NETWORK_ID="+networkId.String(),
		)
		output, err := child.CombinedOutput()
		exitErr, ok := err.(*exec.ExitError)
		if !ok || exitErr.ExitCode() != 3 {
			t.Fatalf("key %t: the main ended with %v, want its exit code 3: %q", withKey, err, output)
		}
		if strings.Contains(string(output), networkId.String()) || strings.Contains(string(output), "203.0.113.9") {
			t.Fatalf("key %t: the main's id or address reached the descriptor: %q", withKey, output)
		}
		ranAsStarted := strings.Contains(string(output), fmt.Sprintf(" as pid %d with parent ", child.Process.Pid))
		ranAsChild := strings.Contains(string(output), fmt.Sprintf(" with parent %d\n", child.Process.Pid))
		if !withKey {
			if !ranAsStarted || ranAsChild {
				t.Fatalf("no key: the main did not run in the process its caller started (%d): %q", child.Process.Pid, output)
			}
			if !strings.Contains(string(output), "failed for network [id] from [scrubbed] as pid ") {
				t.Fatalf("no key: the main's id was not dropped for its marker: %q", output)
			}
		} else if ranAsStarted || !ranAsChild {
			t.Fatalf("key: the main did not run as the scrubbing parent's child (%d): %q", child.Process.Pid, output)
		}
	}
}

// The variable that tells a process it is the scrubbing parent's child, set by
// anything but its parent, does not turn its scrubbing off: a main started by
// hand with it, or with an environment copied from a child's (where the
// parent, a container's first process, is pid 1), scrubs its logs, in a child
// of its own or in its own process.
func TestScrubChildVariableFromElsewhereKeepsScrubbing(t *testing.T) {
	for _, supervised := range []bool{true, false} {
		networkId := connect.NewId()
		child := testingScrubChild(t, "TestScrubbingParentExitChild", supervised,
			"URNETWORK_SCRUB_PARENT_EXIT_NETWORK_ID="+networkId.String(),
			scrubChildEnv+"=1",
		)
		output, err := child.CombinedOutput()
		exitErr, ok := err.(*exec.ExitError)
		if !ok || exitErr.ExitCode() != 3 {
			t.Fatalf("supervised %t: the main ended with %v, want its exit code 3: %q", supervised, err, output)
		}
		if strings.Contains(string(output), networkId.String()) || strings.Contains(string(output), "203.0.113.9") {
			t.Fatalf("supervised %t: the main's id or address reached the descriptor: %q", supervised, output)
		}
	}
}

// A process that started with the child variable and does not believe it,
// its parent running this image as a scrubbing parent whose check failed
// would, says so before anything else it writes. A goroutine's panic right
// after, whose report scrubbing in the process loses, does not lose the notice
// too. The notice used to go through the scrubber's pipe, and end there with
// the process.
func TestScrubChildVariableNoticeOutlastsAnEarlyPanic(t *testing.T) {
	networkId := connect.NewId()
	child := testingScrubChild(t, "TestScrubbingParentPanicChild", true,
		"URNETWORK_SCRUB_PARENT_PANIC_NETWORK_ID="+networkId.String(),
		"URNETWORK_SCRUB_PARENT_PANIC_IN=goroutine",
		scrubChildEnv+"=1",
	)
	output, err := child.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("the main ended with %v, want the panic's exit code 2: %q", err, output)
	}
	if strings.Contains(string(output), networkId.String()) || strings.Contains(string(output), "203.0.113.9") {
		t.Fatalf("the panic's id or address reached the descriptor: %q", output)
	}
	if !strings.Contains(string(output), " does not name this process's parent and stderr: ") {
		t.Fatalf("the notice was lost with the panic: %q", output)
	}
}

// The scrubbing parent exits with its main's exit code, after forwarding the
// main's last line scrubbed.
func TestScrubbingParentReturnsTheChildsExitCode(t *testing.T) {
	networkId := connect.NewId()
	child := testingScrubChild(t, "TestScrubbingParentExitChild", true,
		"URNETWORK_SCRUB_PARENT_EXIT_NETWORK_ID="+networkId.String(),
	)
	output, err := child.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 3 {
		t.Fatalf("the parent ended with %v, want the main's exit code 3: %q", err, output)
	}
	if strings.Contains(string(output), networkId.String()) || strings.Contains(string(output), "203.0.113.9") {
		t.Fatalf("the main's id or address reached the descriptor: %q", output)
	}
	if !strings.Contains(string(output), fmt.Sprintf(" with parent %d\n", child.Process.Pid)) {
		t.Fatalf("the main did not run as the child of the scrubbing parent %d: %q", child.Process.Pid, output)
	}
}

// Reads a child's lines through its ready line, past the lines before it such
// as the env package's at init, and returns the line with the pids it names.
func testingScrubChildReady(t *testing.T, reader *bufio.Reader) (string, int, int) {
	t.Helper()
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("the child never said it was ready: %v: %q", err, line)
		}
		if strings.HasPrefix(line, "ready pid ") {
			var pid, parent int
			if _, err := fmt.Sscanf(line, "ready pid %d parent %d", &pid, &parent); err != nil {
				t.Fatalf("the child's ready line %q: %v", line, err)
			}
			return line, pid, parent
		}
	}
}

// The state of process pid as ps shows it (R, S, T for stopped, Z for a
// zombie), or "" when there is no such process.
func testingProcessState(pid int) string {
	if runtime.GOOS == "linux" {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return ""
		}
		// the state follows the command's name, in parentheses
		fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
		if len(fields) == 0 {
			return ""
		}
		return fields[0]
	}
	output, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	state := strings.TrimSpace(string(output))
	if err != nil || state == "" {
		return ""
	}
	return state[:1]
}

// Polls until done, or fails the test with what failure says.
func testingAwait(t *testing.T, done func() bool, failure func() string) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for !done() {
		select {
		case <-deadline:
			t.Fatal(failure())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Kills what a failed test's child left: the scrubbing parent's group and the
// main's.
func testingEndScrubChild(child *exec.Cmd, mainPid int) {
	if 0 < mainPid {
		syscall.Kill(-mainPid, syscall.SIGKILL)
		syscall.Kill(mainPid, syscall.SIGKILL)
	}
	if child.ProcessState == nil {
		syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
		child.Process.Kill()
		child.Wait()
	}
}

// The variable that tells a process it is the scrubbing parent's child does
// not turn its scrubbing off when it names the process's parent but not its
// stderr. Under an init, every main's parent is pid 1, so a value copied from
// any child there names it; here the test process stands for pid 1. A value
// of the parent's pid alone used to turn scrubbing off.
func TestScrubChildVariableWithAnotherStderrKeepsScrubbing(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	// the stderr of another child of this process
	var otherStderr unix.Stat_t
	if err := unix.Fstat(int(writer.Fd()), &otherStderr); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{
		strconv.Itoa(os.Getpid()),
		fmt.Sprintf("%d:%d:%d", os.Getpid(), uint64(otherStderr.Dev), uint64(otherStderr.Ino)),
	} {
		networkId := connect.NewId()
		child := testingScrubChild(t, "TestScrubbingParentExitChild", false,
			"URNETWORK_SCRUB_PARENT_EXIT_NETWORK_ID="+networkId.String(),
			scrubChildEnv+"="+value,
		)
		output, err := child.CombinedOutput()
		exitErr, ok := err.(*exec.ExitError)
		if !ok || exitErr.ExitCode() != 3 {
			t.Fatalf("%s: the main ended with %v, want its exit code 3: %q", value, err, output)
		}
		if strings.Contains(string(output), networkId.String()) || strings.Contains(string(output), "203.0.113.9") {
			t.Fatalf("%s: the main's id or address reached the descriptor: %q", value, output)
		}
	}
}

// ^Z stops the job. The terminal's SIGTSTP goes to the job's process group,
// which the main is not in; the scrubbing parent stops the main's group, then
// itself, which the shell waits on, and fg's SIGCONT resumes both. The parent
// used to catch SIGTSTP and run on with the main stopped, so the shell hung.
func TestScrubbingParentStopsTheJobOnSIGTSTP(t *testing.T) {
	networkId := connect.NewId()
	child := testingScrubChild(t, "TestScrubbingParentSignalChild", true,
		"URNETWORK_SCRUB_PARENT_SIGNAL_NETWORK_ID="+networkId.String(),
	)
	// a job of its own, as a shell with job control starts one
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	mainPid := 0
	defer func() {
		if t.Failed() {
			testingEndScrubChild(child, mainPid)
		}
	}()
	reader := bufio.NewReader(stderr)
	_, mainPid, _ = testingScrubChildReady(t, reader)
	output := make(chan string, 1)
	go func() {
		rest, _ := io.ReadAll(reader)
		output <- string(rest)
	}()

	if err := syscall.Kill(-child.Process.Pid, syscall.SIGTSTP); err != nil {
		t.Fatal(err)
	}
	testingAwait(t, func() bool {
		var status syscall.WaitStatus
		waited, err := syscall.Wait4(child.Process.Pid, &status, syscall.WUNTRACED|syscall.WNOHANG, nil)
		// stopped as a shell's waitpid sees it: off linux, Go's Stopped
		// leaves out a stop by SIGSTOP
		return err == nil && waited == child.Process.Pid && uint32(status)&0xff == 0x7f
	}, func() string {
		return fmt.Sprintf("^Z left the scrubbing parent running, the main in state %q", testingProcessState(mainPid))
	})
	testingAwait(t, func() bool {
		return testingProcessState(mainPid) == "T"
	}, func() string {
		return fmt.Sprintf("^Z stopped the scrubbing parent, not the main (state %q)", testingProcessState(mainPid))
	})
	if err := syscall.Kill(-child.Process.Pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	testingAwait(t, func() bool {
		state := testingProcessState(mainPid)
		return state != "T" && state != ""
	}, func() string {
		return fmt.Sprintf("fg did not resume the main (state %q)", testingProcessState(mainPid))
	})
	if err := child.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	rest := <-output
	err = child.Wait()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 7 {
		t.Fatalf("the parent ended with %v, want the main's exit code 7: %q", err, rest)
	}
}

// The child of the scrubbing parent's signal counting tests: a main that says
// where it runs and each SIGTERM and SIGHUP it gets, and exits 2 s after its
// first SIGTERM, far longer than a forwarded copy takes to arrive.
func TestScrubbingParentCountChild(t *testing.T) {
	if os.Getenv("URNETWORK_SCRUB_PARENT_COUNT") == "" {
		t.Skip("run by the scrubbing parent's signal counting tests")
	}
	logs := ScrubCommandLogs()
	received := make(chan os.Signal, 16)
	signal.Notify(received, syscall.SIGTERM, syscall.SIGHUP)
	fmt.Fprintf(os.Stderr, "ready pid %d parent %d\n", os.Getpid(), os.Getppid())
	var settled <-chan time.Time
	for {
		select {
		case sent := <-received:
			fmt.Fprintf(os.Stderr, "received %v\n", sent)
			if sent == syscall.SIGTERM && settled == nil {
				settled = time.After(2 * time.Second)
			}
		case <-settled:
			logs.Exit(0)
		}
	}
}

// A signal to the scrubbing parent's process group reaches the main once, as
// a supervisor's kill(-pgid) sends it (competition_preparation_adapter.go,
// competition_controller.go): the main runs in a group of its own, to which
// the parent forwards. In the parent's group, the main got the group's copy
// and the parent's.
func TestScrubbingParentDeliversAGroupSignalOnce(t *testing.T) {
	child := testingScrubChild(t, "TestScrubbingParentCountChild", true, "URNETWORK_SCRUB_PARENT_COUNT=1")
	// a group of its own, as the supervisors start one
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	mainPid := 0
	defer func() {
		if t.Failed() {
			testingEndScrubChild(child, mainPid)
		}
	}()
	reader := bufio.NewReader(stderr)
	ready, mainPid, _ := testingScrubChildReady(t, reader)
	if err := syscall.Kill(-child.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	output := ready + string(rest)
	if err := child.Wait(); err != nil {
		t.Fatalf("the parent ended with %v, want the main's exit code 0: %q", err, output)
	}
	if received := strings.Count(output, "received terminated\n"); received != 1 {
		t.Fatalf("the main got %d SIGTERMs for the one sent to the parent's group: %q", received, output)
	}
}

// Under systemd (INVOCATION_ID), whose stop sends SIGTERM to every process of
// the unit, the main gets the stop's SIGTERM and the parent's forwarded copy,
// and shuts down as it does on one: every main keeps SIGTERM caught until its
// shutdown has finished (scrub_supervisor.go). A SIGHUP to the parent alone,
// as kill -HUP $MAINPID sends it, reaches the main once.
func TestScrubbingParentDeliversASystemdStopSafely(t *testing.T) {
	child := testingScrubChild(t, "TestScrubbingParentCountChild", true,
		"URNETWORK_SCRUB_PARENT_COUNT=1",
		// a synthetic unit invocation
		"INVOCATION_ID=0123456789abcdef0123456789abcdef",
	)
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	// a child that never says what is awaited below fails the test
	if err := stderr.(*os.File).SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// the parent leaves alone a signal that was ignored when it started, as
	// SIGHUP is below nohup and tests/run-all.sh. A child starts with the
	// default action of each signal that this process catches
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGHUP)
	err = child.Start()
	signal.Stop(caught)
	if err != nil {
		t.Fatal(err)
	}
	mainPid := 0
	defer func() {
		if t.Failed() {
			testingEndScrubChild(child, mainPid)
		}
	}()
	reader := bufio.NewReader(stderr)
	output, mainPid, _ := testingScrubChildReady(t, reader)
	// waits for the main to say a line
	readThrough := func(want string) {
		for !strings.HasSuffix(output, want) {
			line, err := reader.ReadString('\n')
			output += line
			if err != nil {
				t.Fatalf("the main never said %q: %v: %q", want, err, output)
			}
		}
	}
	if err := syscall.Kill(child.Process.Pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	readThrough("received hangup\n")
	// systemd's stop, to each process of the unit: the main's copy taken
	// before the parent's arrives
	if err := syscall.Kill(mainPid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	readThrough("received terminated\n")
	if err := syscall.Kill(child.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	output += string(rest)
	if err := child.Wait(); err != nil {
		t.Fatalf("the parent ended with %v, want the main's exit code 0: %q", err, output)
	}
	hangups := strings.Count(output, "received hangup\n")
	terminations := strings.Count(output, "received terminated\n")
	if hangups != 1 || terminations < 1 || 2 < terminations {
		t.Fatalf("the main got %d SIGHUPs and %d SIGTERMs, want one SIGHUP and one or two SIGTERMs: %q", hangups, terminations, output)
	}
}

// Below a systemd unit, whose processes all inherit INVOCATION_ID, a SIGTERM
// sent to the scrubbing parent alone reaches the main, as a supervisor in the
// unit stops a main it started (sim-latency source_supervisor_process.go) so
// that the main runs its cleanup. The parent used to drop SIGTERM under
// systemd, and the main was killed later without its cleanup.
func TestScrubbingParentForwardsSIGTERMBelowASystemdUnit(t *testing.T) {
	child := testingScrubChild(t, "TestScrubbingParentCountChild", true,
		"URNETWORK_SCRUB_PARENT_COUNT=1",
		// a synthetic unit invocation
		"INVOCATION_ID=0123456789abcdef0123456789abcdef",
	)
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	mainPid := 0
	defer func() {
		if t.Failed() {
			testingEndScrubChild(child, mainPid)
		}
	}()
	reader := bufio.NewReader(stderr)
	output, mainPid, _ := testingScrubChildReady(t, reader)
	lines := make(chan string)
	go func() {
		defer close(lines)
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				lines <- line
			}
			if err != nil {
				return
			}
		}
	}()
	if err := syscall.Kill(child.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(20 * time.Second)
	for !strings.Contains(output, "received terminated\n") {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("the main ended without the SIGTERM: %q", output)
			}
			output += line
		case <-deadline:
			t.Fatalf("a SIGTERM to the parent below a systemd unit never reached the main: %q", output)
		}
	}
	for line := range lines {
		output += line
	}
	if err := child.Wait(); err != nil {
		t.Fatalf("the parent ended with %v, want the main's exit code 0: %q", err, output)
	}
	if terminations := strings.Count(output, "received terminated\n"); terminations != 1 {
		t.Fatalf("the main got %d SIGTERMs for the one sent to the parent: %q", terminations, output)
	}
}

// TestScrubbingParentReExecutesOnceAtMost's hook: in each process of the test,
// the check that the scrubbing parent started the process fails, and a chain
// of re-executions ends at its fifth process.
func init() {
	if os.Getenv("URNETWORK_SCRUB_TEST_CHILD_CHECK_FAILS") == "" {
		return
	}
	scrubbedByParent = false
	depth, _ := strconv.Atoi(os.Getenv("URNETWORK_SCRUB_TEST_REEXEC_DEPTH"))
	depth += 1
	if 4 < depth {
		fmt.Fprintf(os.Stderr, "a chain of %d processes\n", depth)
		os.Exit(99)
	}
	os.Setenv("URNETWORK_SCRUB_TEST_REEXEC_DEPTH", strconv.Itoa(depth))
}

// A process whose check that the scrubbing parent started it fails does not
// become a parent in turn: it scrubs in the process and says so, so the image
// is re-executed once at most, whatever the check finds. Each such process
// used to start a parent of its own, a chain without end where the check
// always failed.
func TestScrubbingParentReExecutesOnceAtMost(t *testing.T) {
	networkId := connect.NewId()
	child := testingScrubChild(t, "TestScrubbingParentExitChild", true,
		"URNETWORK_SCRUB_PARENT_EXIT_NETWORK_ID="+networkId.String(),
		"URNETWORK_SCRUB_TEST_CHILD_CHECK_FAILS=1",
	)
	output, err := child.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 3 {
		t.Fatalf("the parent ended with %v, want the main's exit code 3: %q", err, output)
	}
	if strings.Contains(string(output), networkId.String()) || strings.Contains(string(output), "203.0.113.9") {
		t.Fatalf("the main's id or address reached the descriptor: %q", output)
	}
	if !strings.Contains(string(output), fmt.Sprintf(" with parent %d\n", child.Process.Pid)) {
		t.Fatalf("the main did not run as the first parent's child %d: %q", child.Process.Pid, output)
	}
	if notices := strings.Count(string(output), " does not name this process's parent and stderr: "); notices != 1 {
		t.Fatalf("the main said %d times that it scrubs in the process, want once: %q", notices, output)
	}
}

// The child of TestScrubbingParentsDeathEndsTheMainsGroup: a main that starts
// a process of its own and waits.
func TestScrubbingParentDeathChild(t *testing.T) {
	if os.Getenv("URNETWORK_SCRUB_PARENT_DEATH") == "" {
		t.Skip("run by TestScrubbingParentsDeathEndsTheMainsGroup")
	}
	ScrubCommandLogs()
	sleeper := exec.Command("sleep", "300")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(os.Stderr, "ready pid %d parent %d sleeper %d\n", os.Getpid(), os.Getppid(), sleeper.Process.Pid)
	<-time.After(time.Minute)
}

// When the scrubbing parent dies first, as when a supervisor ends a main that
// did not stop with a SIGKILL to the parent's group
// (competition_preparation_adapter.go), the main and the processes it started
// end too: what they wrote would reach nothing that scrubs. In the parent's
// group they ended with it; in their own, the main ends its group.
func TestScrubbingParentsDeathEndsTheMainsGroup(t *testing.T) {
	child := testingScrubChild(t, "TestScrubbingParentDeathChild", true, "URNETWORK_SCRUB_PARENT_DEATH=1")
	// a group of its own, as the supervisors start one
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	mainPid, sleeperPid := 0, 0
	defer func() {
		if t.Failed() {
			testingEndScrubChild(child, mainPid)
			if 0 < sleeperPid {
				syscall.Kill(sleeperPid, syscall.SIGKILL)
			}
		}
	}()
	ready, mainPid, _ := testingScrubChildReady(t, bufio.NewReader(stderr))
	if _, err := fmt.Sscanf(ready, "ready pid %d parent %d sleeper %d", new(int), new(int), &sleeperPid); err != nil {
		t.Fatalf("the child's ready line %q: %v", ready, err)
	}
	if err := syscall.Kill(-child.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	child.Wait()
	alive := func(pid int) bool {
		state := testingProcessState(pid)
		return state != "" && state != "Z"
	}
	testingAwait(t, func() bool {
		return !alive(mainPid) && !alive(sleeperPid)
	}, func() string {
		return fmt.Sprintf("the main (state %q) or its process (state %q) outlived the scrubbing parent", testingProcessState(mainPid), testingProcessState(sleeperPid))
	})
}
