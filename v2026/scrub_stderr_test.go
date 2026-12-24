package server

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// The child of TestScrubCommandStderrLeavesStdoutAsWritten: a main whose
// stdout is a data channel writes the same id to both descriptors.
func TestScrubCommandStderrChild(t *testing.T) {
	id := os.Getenv("URNETWORK_SCRUB_STDERR_CHILD_ID")
	if id == "" {
		t.Skip("run by TestScrubCommandStderrLeavesStdoutAsWritten")
	}
	logs := ScrubCommandStderr()
	defer logs.Exit(0)
	os.Stdout.WriteString("{\"result\":\"" + id + "\"}\n")
	os.Stderr.WriteString(fmt.Sprintf("prepared %s from 203.0.113.9 with parent %d\n", id, os.Getppid()))
}

// A command whose stdout is a supervisor's data channel scrubs only stderr:
// what it logs is hashed and scrubbed, and its result reaches the supervisor
// byte for byte, in place and as the scrubbing parent's child, whose stdout
// is its own (scrub_supervisor.go).
func TestScrubCommandStderrLeavesStdoutAsWritten(t *testing.T) {
	for _, supervised := range []bool{false, true} {
		id := connect.NewId()
		child := testingScrubChild(t, "TestScrubCommandStderrChild", supervised, "URNETWORK_SCRUB_STDERR_CHILD_ID="+id.String())
		var stdout, stderr strings.Builder
		child.Stdout = &stdout
		child.Stderr = &stderr
		before := time.Now()
		if err := child.Run(); err != nil {
			t.Fatalf("supervised %t: the child failed: %v: %q", supervised, err, stderr.String())
		}
		after := time.Now()
		if !strings.HasPrefix(stdout.String(), "{\"result\":\""+id.String()+"\"}\n") {
			t.Fatalf("supervised %t: the data channel was changed: %q", supervised, stdout.String())
		}
		if strings.Contains(stderr.String(), id.String()) || strings.Contains(stderr.String(), "203.0.113.9") {
			t.Fatalf("supervised %t: stderr was not scrubbed: %q", supervised, stderr.String())
		}
		tokens := testingLogTokens(connect.LogIdKindId, id[:], before, after)
		if !containsAnyToken(stderr.String(), tokens) {
			t.Fatalf("supervised %t: stderr lost the id's token (tokens %v): %q", supervised, tokens, stderr.String())
		}
		if childOfParent := strings.Contains(stderr.String(), fmt.Sprintf(" with parent %d\n", child.Process.Pid)); childOfParent != supervised {
			t.Fatalf("supervised %t: the main ran as the scrubbing parent's child: %t: %q", supervised, childOfParent, stderr.String())
		}
	}
}
