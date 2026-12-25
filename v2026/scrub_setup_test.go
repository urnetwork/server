package server

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// The child of TestScrubCommandLogsRefusesToStartWithoutTheScrubber: a main
// whose scrubber cannot be installed because every descriptor it could take
// is in use, and which then logs an id.
func TestScrubCommandLogsSetupFailureChild(t *testing.T) {
	networkId := os.Getenv("URNETWORK_SCRUB_SETUP_CHILD_NETWORK_ID")
	if networkId == "" {
		t.Skip("run by TestScrubCommandLogsRefusesToStartWithoutTheScrubber")
	}
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	limit.Cur = 64
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	// raw descriptors, which the runtime's poller never sees
	for {
		if _, err := syscall.Open(os.DevNull, syscall.O_RDONLY, 0); err != nil {
			break
		}
	}
	logs := ScrubCommandLogs()
	defer logs.Flush()
	os.Stderr.WriteString("synthetic network " + networkId + " started\n")
}

// A process whose scrubber cannot be installed refuses to start: it exits 1
// with the reason, before anything it would log is written (owner,
// 2026-12-08: "Refuse to start"). It used to go on with its descriptors
// unscrubbed, and the id it logged reached them as written. A process that
// cannot start the scrubbing parent's child (scrub_supervisor.go) scrubs in
// place, and refuses the same way when it cannot.
func TestScrubCommandLogsRefusesToStartWithoutTheScrubber(t *testing.T) {
	for _, supervised := range []bool{false, true} {
		networkId := connect.NewId()
		child := testingScrubChild(t, "TestScrubCommandLogsSetupFailureChild", supervised, "URNETWORK_SCRUB_SETUP_CHILD_NETWORK_ID="+networkId.String())
		output, err := child.CombinedOutput()
		if strings.Contains(string(output), networkId.String()) {
			t.Fatalf("supervised %t: the id reached the descriptor unscrubbed: %q", supervised, output)
		}
		exitErr, ok := err.(*exec.ExitError)
		if !ok || exitErr.ExitCode() != 1 {
			t.Fatalf("supervised %t: the child ended with %v, want a refusal with status 1: %q", supervised, err, output)
		}
		if !strings.Contains(string(output), "[scrub]cannot scrub this process's logs (dup fd 2: too many open files): refusing to start, so that nothing is logged unscrubbed\n") {
			t.Fatalf("supervised %t: the child did not say why it refused to start: %q", supervised, output)
		}
		if strings.Contains(string(output), " started") {
			t.Fatalf("supervised %t: the child went on after the refusal: %q", supervised, output)
		}
	}
}
