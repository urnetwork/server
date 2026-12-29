package main

// Tests of a run's signal capture through its teardown (run.go).

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The child of TestRunTeardownOutlastsACopyOfSIGTERM: a run that a signal
// stops, whose teardown takes 3 s.
func TestRunTeardownChild(t *testing.T) {
	if os.Getenv("URNETWORK_SIM_LATENCY_TEARDOWN_CHILD") == "" {
		t.Skip("run by TestRunTeardownOutlastsACopyOfSIGTERM")
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()
	fmt.Fprintln(os.Stderr, "ready")
	<-ctx.Done()
	releaseRunSignals(stopSignals)
	fmt.Fprintln(os.Stderr, "tearing down")
	<-time.After(3 * time.Second)
	fmt.Fprintln(os.Stderr, "torn down")
	os.Exit(0)
}

// A copy of the SIGTERM that stopped a run, as systemd's stop sends one to
// every process of the unit, does not cut the run's teardown short, and a
// second Ctrl-C still ends a teardown at once. The teardown used to restore
// SIGTERM's default action first, so the copy ended the process mid-teardown.
func TestRunTeardownOutlastsACopyOfSIGTERM(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// a program that a script runs in its background has SIGINT ignored, and so would the children: a signal that this
	// program takes is one that they start with as the system has it
	taken := make(chan os.Signal, 1)
	signal.Notify(taken, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(taken)
	for _, second := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		child := exec.Command(executable, "-test.run=^TestRunTeardownChild$", "-test.count=1")
		child.Env = []string{
			"WARP_HOME=" + t.TempDir(),
			"WARP_ENV=local",
			"URNETWORK_SIM_LATENCY_TEARDOWN_CHILD=1",
		}
		stderr, err := child.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(stderr)
		readThrough := func(want string) {
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					child.Process.Kill()
					child.Wait()
					t.Fatalf("%v: the run never said %q: %v", second, want, err)
				}
				if line == want {
					return
				}
			}
		}
		readThrough("ready\n")
		child.Process.Signal(syscall.SIGTERM)
		readThrough("tearing down\n")
		child.Process.Signal(second)
		rest, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		err = child.Wait()
		status := child.ProcessState.Sys().(syscall.WaitStatus)
		switch second {
		case syscall.SIGTERM:
			if err != nil || !strings.Contains(string(rest), "torn down\n") {
				t.Fatalf("a copy of SIGTERM cut the teardown short (%v): %q", err, rest)
			}
		default:
			if !status.Signaled() || status.Signal() != second || strings.Contains(string(rest), "torn down\n") {
				t.Fatalf("a second %v did not end the teardown at once (%v): %q", second, err, rest)
			}
		}
	}
}
