package main

// Tests of the prober's wind-down on a signal (windDownContext).

import (
	"bufio"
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

// The child of TestWindDownOutlastsACopyOfSIGTERM: a prober that winds down
// for 3 s on a signal.
func TestWindDownChild(t *testing.T) {
	if os.Getenv("URNETWORK_EGRESS_PROBER_WIND_DOWN_CHILD") == "" {
		t.Skip("run by TestWindDownOutlastsACopyOfSIGTERM")
	}
	ctx, stop := windDownContext()
	defer stop()
	fmt.Fprintln(os.Stderr, "ready")
	<-ctx.Done()
	// the capture ends on a goroutine of its own once ctx is done, within
	// far less than this
	<-time.After(500 * time.Millisecond)
	fmt.Fprintln(os.Stderr, "winding down")
	<-time.After(3 * time.Second)
	fmt.Fprintln(os.Stderr, "wound down")
	os.Exit(0)
}

// A copy of the SIGTERM that began the prober's wind-down, as systemd's stop
// sends one to every process of the unit, does not cut the wind-down short,
// and a second Ctrl-C still force-quits it. The wind-down used to end all
// signal capture, so the copy ended the process.
func TestWindDownOutlastsACopyOfSIGTERM(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, second := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		child := exec.Command(executable, "-test.run=^TestWindDownChild$", "-test.count=1")
		child.Env = []string{
			"WARP_HOME=" + t.TempDir(),
			"WARP_ENV=local",
			"URNETWORK_EGRESS_PROBER_WIND_DOWN_CHILD=1",
		}
		stderr, err := child.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		// a program run in a shell's background ignores SIGINT and hands that on;
		// a signal caught here is the child's default, as at a terminal
		interrupts := make(chan os.Signal, 1)
		signal.Notify(interrupts, syscall.SIGINT)
		err = child.Start()
		signal.Stop(interrupts)
		if err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(stderr)
		readThrough := func(want string) {
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					child.Process.Kill()
					child.Wait()
					t.Fatalf("%v: the prober never said %q: %v", second, want, err)
				}
				if line == want {
					return
				}
			}
		}
		readThrough("ready\n")
		child.Process.Signal(syscall.SIGTERM)
		readThrough("winding down\n")
		child.Process.Signal(second)
		rest, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		err = child.Wait()
		status := child.ProcessState.Sys().(syscall.WaitStatus)
		switch second {
		case syscall.SIGTERM:
			if err != nil || !strings.Contains(string(rest), "wound down\n") {
				t.Fatalf("a copy of SIGTERM cut the wind-down short (%v): %q", err, rest)
			}
		default:
			if !status.Signaled() || status.Signal() != second || strings.Contains(string(rest), "wound down\n") {
				t.Fatalf("a second %v did not force-quit the wind-down (%v): %q", second, err, rest)
			}
		}
	}
}
