package server

// The scrubbing parent's tests that need linux: /proc.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect/v2026"
)

// The scrubbing parent's child runs the image the parent runs, by its inode,
// not whatever its path names by then. A supervisor that verified an inode
// runs it as /proc/self/fd/3 (competition_preparation_adapter.go), and the
// path can be swapped after the check. The parent used to start its path
// (os.Executable) again, here a script in the verified image's place.
func TestScrubbingParentRunsItsOwnImage(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := dir + "/main.test"
	copyImage := func() error {
		source, err := os.Open(executable)
		if err != nil {
			return err
		}
		defer source.Close()
		destination, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(destination, source); err != nil {
			destination.Close()
			return err
		}
		return destination.Close()
	}
	if err := copyImage(); err != nil {
		t.Fatal(err)
	}
	verified, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer verified.Close()
	// another program where the verified one was
	if err := os.WriteFile(dir+"/swapped", []byte("#!/bin/sh\necho swapped image >&2\nexit 9\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+"/swapped", path); err != nil {
		t.Fatal(err)
	}
	networkId := connect.NewId()
	child := testingScrubChild(t, "TestScrubbingParentExitChild", true,
		"URNETWORK_SCRUB_PARENT_EXIT_NETWORK_ID="+networkId.String(),
	)
	child.Path = "/proc/self/fd/3"
	child.Args[0] = path
	child.ExtraFiles = []*os.File{verified}
	// the prepared generator's record names the image the child runs as
	// (release_gate_generator_test.go)
	if inherited, ok := os.LookupEnv(releaseGateSuiteGeneratorEnvironment); ok {
		var record releaseGateSuiteGeneratorRecord
		if err := json.Unmarshal([]byte(inherited), &record); err != nil {
			t.Fatal(err)
		}
		record.TestExecutable = path
		recordBytes, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		child.Env = append(child.Env, releaseGateSuiteGeneratorEnvironment+"="+string(recordBytes))
	}
	output, err := child.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 3 || strings.Contains(string(output), "swapped image") {
		t.Fatalf("the parent ended with %v, want the verified image's exit code 3: %q", err, output)
	}
	if !strings.Contains(string(output), fmt.Sprintf(" with parent %d\n", child.Process.Pid)) {
		t.Fatalf("the main did not run as the child of the scrubbing parent %d: %q", child.Process.Pid, output)
	}
}

// The child of TestScrubbingParentReapsOrphans: a main whose subprocess leaves
// an orphan, as a process group a main kills leaves its helpers, and that
// exits 5 on SIGTERM.
func TestScrubbingParentOrphanChild(t *testing.T) {
	if os.Getenv("URNETWORK_SCRUB_PARENT_ORPHAN") == "" {
		t.Skip("run by TestScrubbingParentReapsOrphans")
	}
	logs := ScrubCommandLogs()
	terminated := make(chan os.Signal, 1)
	signal.Notify(terminated, syscall.SIGTERM)
	if err := exec.Command("sh", "-c", "sleep 3 & exit 0").Run(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(os.Stderr, "ready pid %d parent %d\n", os.Getpid(), os.Getppid())
	<-terminated
	logs.Exit(5)
}

// As a container's first process, the scrubbing parent reaps each orphan
// that ends under it, so that none stays a zombie (the monitor's census reads
// every child of the first process), and still exits with the main's code.
// Here the parent is the first process of a PID namespace of its own, inside a
// user namespace that this process maps, so that the test needs no privilege,
// and no AppArmor profile on Ubuntu: only a host that refuses its user the
// namespaces skips it. The parent used to reap only the main.
func TestScrubbingParentReapsOrphans(t *testing.T) {
	child := testingScrubChild(t, "TestScrubbingParentOrphanChild", true, "URNETWORK_SCRUB_PARENT_ORPHAN=1")
	child.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: os.Geteuid(), HostID: os.Geteuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getegid(), HostID: os.Getegid(), Size: 1}},
	}
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skip("this host lets its user make no user and PID namespaces")
		}
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			// the namespace ends with its first process
			child.Process.Kill()
			child.Wait()
		}
	}()
	reader := bufio.NewReader(stderr)
	testingScrubChildReady(t, reader)
	output := make(chan string, 1)
	go func() {
		rest, _ := io.ReadAll(reader)
		output <- string(rest)
	}()
	// the states of the parent's children, by the pids this process sees
	children := func() []string {
		states := []string{}
		entries, _ := os.ReadDir("/proc")
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil {
				continue
			}
			raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if err != nil {
				continue
			}
			// the state and the parent follow the command's name
			fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
			if 2 <= len(fields) && fields[1] == strconv.Itoa(child.Process.Pid) {
				states = append(states, fields[0])
			}
		}
		return states
	}
	testingAwait(t, func() bool {
		return len(children()) == 2
	}, func() string {
		return fmt.Sprintf("the orphan never ran under the scrubbing parent: its children are %v", children())
	})
	testingAwait(t, func() bool {
		return len(children()) == 1
	}, func() string {
		return fmt.Sprintf("an orphan that ended stayed under the scrubbing parent: its children are %v", children())
	})
	if err := syscall.Kill(child.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	rest := <-output
	err = child.Wait()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 5 {
		t.Fatalf("the parent ended with %v, want the main's exit code 5: %q", err, rest)
	}
}

// A main started under an init such as tini, with a value of the child
// variable copied into its environment (naming pid 1, its parent there, but
// not its stderr), becomes the scrubbing parent as any main does: a
// goroutine's panic reaches the log with its stack, its id hashed and its
// address scrubbed, and the main's exit code 2 comes back. Here sh, another
// image, starts the main as the init would. Such a main used to scrub in the
// process, which lost the panic's report, and the notice before it.
func TestScrubChildVariableCopiedUnderAnInitKeepsTheCrashStack(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	// the stderr of a process elsewhere
	var otherStderr unix.Stat_t
	if err := unix.Fstat(int(writer.Fd()), &otherStderr); err != nil {
		t.Fatal(err)
	}
	networkId := connect.NewId()
	child := testingScrubChild(t, "TestScrubbingParentPanicChild", true,
		"URNETWORK_SCRUB_PARENT_PANIC_NETWORK_ID="+networkId.String(),
		"URNETWORK_SCRUB_PARENT_PANIC_IN=goroutine",
		fmt.Sprintf("%s=1:%d:%d", scrubChildEnv, uint64(otherStderr.Dev), uint64(otherStderr.Ino)),
	)
	// started by sh, not by this image, as an init starts a main
	child.Args = append([]string{"sh", "-c", `"$0" "$@"; exit $?`}, child.Args...)
	child.Path = "/bin/sh"
	before := time.Now()
	output, err := child.CombinedOutput()
	after := time.Now()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("the main ended with %v, want the panic's exit code 2: %q", err, output)
	}
	if strings.Contains(string(output), networkId.String()) || strings.Contains(string(output), "203.0.113.9") {
		t.Fatalf("the panic's id or address reached the descriptor: %q", output)
	}
	found := false
	for _, token := range testingLogTokens(connect.LogIdKindId, networkId[:], before, after) {
		if strings.Contains(string(output), "panic: synthetic failure for network "+token+" from [scrubbed]\n") {
			found = true
		}
	}
	if !found || !strings.Contains(string(output), "goroutine ") {
		t.Fatalf("the panic was not reported with its token and stack: %q", output)
	}
}
