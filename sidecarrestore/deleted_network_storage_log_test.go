//go:build sidecar_pending

package sidecarrestore

// What the server logs of a deleted account's hosted storage says nothing of a legal hold (owner decisions 133, 184):
// whoever reads the log learns of the account that is held what they learn of one that is not. An account with no hold
// and one held from before its deletion go through the whole of it, to the hold's end, and the lines that name them are
// the same, in the same order; no line of the run speaks of a hold.
//
// The lines are read from a subprocess of this test binary (TestDeletedAccountsLogChild) with glog writing every line to
// stderr at verbosity 1, so the capture reads the real sink without changing this process's logging. It holds what
// evs's shred and gkm log too, as the job runs them.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
)

const (
	// set in the subprocess, which alone runs TestDeletedAccountsLogChild
	deletedStorageLogChildEnv = "URNETWORK_TEST_DELETED_STORAGE_LOG_CHILD"

	// the lines around the deletions in the subprocess's output, and the prefix of each name it reports after them
	deletedStorageLogStart = "synthetic-deleted-storage-log-start"
	deletedStorageLogEnd   = "synthetic-deleted-storage-log-end"
	deletedStorageLogName  = "synthetic-deleted-storage-log-name "
)

// The words a line about a hold has, in its text or in the name of the file that wrote it.
var deletedStorageLogHoldPattern = regexp.MustCompile(`(?i)(^|[^a-z])(held|hold|holds|legal|preserv[a-z]*)([^a-z]|$)`)

// The time and the process that glog puts before a line's file, after its severity.
var deletedStorageLogTimePattern = regexp.MustCompile(`^([IWEF])[0-9]{4} [0-9:.]+ +[0-9]+ `)

func TestDeletedAccountsLogSaysNothingOfALegalHold(t *testing.T) {
	if !server.SidecarMg5Linked() {
		t.Skip("holds are MG5's")
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(
		t.Context(),
		program,
		"-test.run=^TestDeletedAccountsLogChild$",
		"-test.count=1",
		// the subprocess ends by then, whatever becomes of this process
		"-test.timeout=5m",
		// exactly the flag server's init looks for, so it leaves glog's flags to these
		"-logtostderr",
		"-v=1",
	)
	// one attempt: a second one would log its own deletions
	command.Env = append(os.Environ(), deletedStorageLogChildEnv+"=1", "WARP_TEST_ENV_FAIL_FAST=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("the subprocess failed: %v\n%s", err, output)
	}
	start, end := []byte(deletedStorageLogStart+"\n"), []byte(deletedStorageLogEnd+"\n")
	if bytes.Count(output, start) != 1 || bytes.Count(output, end) != 1 || bytes.Index(output, end) < bytes.Index(output, start) {
		t.Fatalf("the subprocess did not run its deletions once:\n%s", output)
	}
	capture := string(output[bytes.Index(output, start)+len(start) : bytes.Index(output, end)])

	// by account, what each of its names stands for
	names := map[string][]string{}
	for _, line := range strings.Split(string(output[bytes.Index(output, end)+len(end):]), "\n") {
		if name, ok := strings.CutPrefix(line, deletedStorageLogName); ok {
			account, pair, _ := strings.Cut(name, " ")
			kind, value, _ := strings.Cut(pair, "=")
			names[account] = append(names[account], value, "<"+kind+">")
		}
	}
	linesOf := func(account string) []string {
		t.Helper()
		if len(names[account]) == 0 {
			t.Fatalf("the subprocess named no %s account:\n%s", account, output)
		}
		replacer := strings.NewReplacer(names[account]...)
		lines := []string{}
		for _, line := range strings.Split(capture, "\n") {
			if replaced := replacer.Replace(line); replaced != line {
				lines = append(lines, deletedStorageLogTimePattern.ReplaceAllString(replaced, "$1 "))
			}
		}
		return lines
	}
	free, held := linesOf("free"), linesOf("held")
	// the two lines the job ends its stages with, so a capture that missed them cannot pass for a silent one
	for _, text := range []string{"have run: its log goes next", "the hosted storage of the deleted network <network> is gone"} {
		if !strings.Contains(strings.Join(free, "\n"), text) {
			t.Fatalf("the account with no hold has no line with %q:\n%s", text, capture)
		}
	}
	connect.AssertEqual(t, held, free)
	for _, line := range strings.Split(capture, "\n") {
		if deletedStorageLogHoldPattern.MatchString(line) {
			t.Errorf("a line speaks of a hold: %s", line)
		}
	}
}

// Deletes the two accounts and runs their storage's deletion to its end, past the hold's, between the capture's lines.
func TestDeletedAccountsLogChild(t *testing.T) {
	if os.Getenv(deletedStorageLogChildEnv) == "" {
		t.Skip("subprocess-only log capture")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newTestDeletedWorld(t, t.Context())
		// the labels go into the networks' names, so they say nothing of the hold either
		free := self.account("first", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		held := self.account("second", protocol.EvsRepoState_EVS_REPO_ACTIVE)
		holdEnd := self.clock.Now().Add(30 * 24 * time.Hour).Truncate(time.Millisecond)
		holdKey := held.hold(holdEnd)

		glog.Flush()
		fmt.Fprintln(os.Stderr, deletedStorageLogStart)
		runAt := free.delete()
		if heldRunAt := held.delete(); runAt.Before(heldRunAt) {
			runAt = heldRunAt
		}
		self.clock.AdvanceTo(runAt)
		self.run()
		for _, wait := range []time.Duration{20 * time.Second, 10 * time.Minute, DefaultDeletedNetworkStorageJobSettings().RecheckInterval} {
			self.clock.Advance(wait)
			self.run()
		}
		// the hold kept something, so there was something to say
		free.assertGone()
		connect.AssertEqual(t, len(free.objects()) < len(held.objects()), true)
		self.clock.AdvanceTo(holdEnd.Add(2 * time.Hour))
		self.run()
		self.clock.Advance(10 * time.Minute)
		self.run()
		glog.Flush()
		fmt.Fprintln(os.Stderr, deletedStorageLogEnd)

		if err := self.first.Delete(self.ctx, holdKey); err != nil {
			t.Fatal(err)
		}
		held.assertGone()
		for label, account := range map[string]*testDeletedAccount{"free": free, "held": held} {
			name := func(kind string, value any) {
				fmt.Fprintf(os.Stderr, "%s%s %s=%v\n", deletedStorageLogName, label, kind, value)
			}
			// an id as the ids print, and as the object keys have it
			nameId := func(kind string, id sidecar.Id) {
				name(kind, id)
				name(kind+"-key", sidecar.EvsKeyId(id))
			}
			nameId("network", sidecar.Id(account.networkId))
			nameId("owner", sidecar.Id(account.ownerId))
			for index, repoId := range account.repoIds {
				nameId(fmt.Sprintf("repo%d", index), repoId)
			}
			for index, sidecarId := range account.sidecarIds {
				nameId(fmt.Sprintf("sidecar%d", index), sidecar.Id(sidecarId))
			}
		}
	})
}
