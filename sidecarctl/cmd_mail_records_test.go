// Tests for `sidecarctl mail-records release` against a fake env: what it releases, and the exit codes a runbook reads.
// The release itself is model's (mail_dns_schedule_pending_test.go).

package main

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server/model"
)

// One release a fake env was asked for.
type fakeMailRecordsCall struct {
	root     string
	kind     string
	networks int
}

// A line that names a record and a count releases exactly those. Any other line, and a refusal of the env's, releases
// nothing and exits with the code a runbook step stops at.
func TestMailRecordsRelease(t *testing.T) {
	var calls []fakeMailRecordsCall
	var releaseErr error
	settings := defaultMailRecordsSettings()
	settings.openEnv = func(context.Context) (*mailRecordsEnv, error) {
		return &mailRecordsEnv{
			env: "test", roots: []string{dnsRestoreTestRoot},
			release: func(_ context.Context, root string, kind string, networks int) (int, error) {
				if releaseErr != nil {
					return 0, releaseErr
				}
				calls = append(calls, fakeMailRecordsCall{root: root, kind: kind, networks: networks})
				return networks - 1, nil
			},
		}, nil
	}
	commands := newSidecarctlCommandSet()
	commands.add(&sidecarctlCommand{words: "mail-records release", usage: "<record> <networks>", summary: "the command under test", run: func(args []string, out io.Writer) error {
		return runMailRecordsReleaseWithSettings(args, settings, out)
	}})
	run := func(line string) (int, string) {
		var out, errOut bytes.Buffer
		code := commands.run(strings.Fields("mail-records release "+line), &out, &errOut)
		return code, out.String() + errOut.String()
	}
	if code, text := run("_smtp._tls.TXT 60"); code != 0 || !strings.Contains(text, "repairs the 59 networks") {
		t.Fatalf("exit %d: %s", code, text)
	}
	if want := []fakeMailRecordsCall{{root: dnsRestoreTestRoot, kind: "_smtp._tls.TXT", networks: 60}}; !slices.Equal(calls, want) {
		t.Fatalf("released %+v", calls)
	}
	for _, line := range []string{"", "_smtp._tls.TXT", "_smtp._tls.TXT none", "_smtp._tls.TXT 0", "_smtp._tls.TXT -1", "sam.example.TXT 60", "_smtp._tls.TXT 60 more"} {
		if code, text := run(line); code != 2 {
			t.Errorf("%q exits %d: %s", line, code, text)
		}
	}
	releaseErr = model.ErrMailDnsRelease
	if code, text := run("_smtp._tls.TXT 60"); code != 1 || !strings.Contains(text, "was not released") {
		t.Errorf("a refusal exits %d: %s", code, text)
	}
	if len(calls) != 1 {
		t.Errorf("a refused line released %+v", calls[1:])
	}
}
