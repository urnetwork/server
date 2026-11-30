// Tests for `sidecarctl dns ns stop` and `sidecarctl dns ns start` against a fake env: which root and NS they
// choose, what they write, the start's gate on every block behind the NS serving the restore serial, and the
// exit codes a runbook reads. The reported reader is dnsservice's (api_edges_test.go) and the store dnshost's.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/dnsservice"
)

// One write a fake env took.
type fakeDnsNsCall struct {
	root   string
	ns     string
	reason string
	start  bool
}

// An env a test sets up: dns.yml's roots and NS, the root's state, each NS's served serial or error, and what
// it was asked to write.
type fakeDnsNsEnv struct {
	roots      []string
	state      dnsservice.DnsRootState
	served     map[string]uint64
	servedErrs map[string]error
	writeErr   error
	calls      []fakeDnsNsCall
	openCount  int
	closeCount int
}

// An env serving dns.yml's one test root, every NS running and serving nothing yet.
func newFakeDnsNsEnv() *fakeDnsNsEnv {
	return &fakeDnsNsEnv{
		roots:      []string{dnsRestoreTestRoot},
		served:     map[string]uint64{},
		servedErrs: map[string]error{},
	}
}

// Settings that open the fake as an env named test.
func (self *fakeDnsNsEnv) settings() *dnsNsSettings {
	settings := defaultDnsNsSettings()
	settings.openEnv = func(ctx context.Context) (*dnsNsEnv, error) {
		self.openCount += 1
		return &dnsNsEnv{
			env:   "test",
			roots: self.roots,
			ns:    []string{"ns1", "ns2"},
			stop: func(ctx context.Context, root string, ns string, reason string) error {
				self.calls = append(self.calls, fakeDnsNsCall{root: root, ns: ns, reason: reason})
				return self.writeErr
			},
			start: func(ctx context.Context, root string, ns string) error {
				self.calls = append(self.calls, fakeDnsNsCall{root: root, ns: ns, start: true})
				return self.writeErr
			},
			rootState: func(ctx context.Context, root string) (*dnsservice.DnsRootState, error) {
				state := self.state
				return &state, nil
			},
			servedSerial: func(ctx context.Context, root string, ns string) (uint64, error) {
				if err := self.servedErrs[ns]; err != nil {
					return 0, err
				}
				return self.served[ns], nil
			},
			close: func() { self.closeCount += 1 },
		}, nil
	}
	return settings
}

// A command set holding both commands over the fake, so a test reads the exit code a runbook step reads.
func (self *fakeDnsNsEnv) commands() *sidecarctlCommandSet {
	settings := self.settings()
	commands := newSidecarctlCommandSet()
	commands.add(&sidecarctlCommand{words: "dns ns stop", usage: "<ns>", summary: "the command under test", run: func(args []string, out io.Writer) error {
		return runDnsNsStopWithSettings(args, settings, out)
	}})
	commands.add(&sidecarctlCommand{words: "dns ns start", usage: "<ns>", summary: "the command under test", run: func(args []string, out io.Writer) error {
		return runDnsNsStartWithSettings(args, settings, out)
	}})
	return commands
}

// Runs a command line over the fake: its exit code, stdout and stderr.
func (self *fakeDnsNsEnv) run(args ...string) (int, string, string) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	code := self.commands().run(args, stdout, stderr)
	return code, stdout.String(), stderr.String()
}

// stop marks the NS stopped as an operator's, or for the reason --reason gives, on dns.yml's one root or the one
// --root names, and says what comes next.
func TestDnsNsStopStopsAnNsDnsYmlLists(t *testing.T) {
	env := newFakeDnsNsEnv()
	code, stdout, stderr := env.run("dns", "ns", "stop", "ns2")
	if code != 0 {
		t.Fatalf("exited %d: %s", code, stderr)
	}
	if !slices.Equal(env.calls, []fakeDnsNsCall{{root: dnsRestoreTestRoot, ns: "ns2", reason: dnsNsStopReasonOperator}}) {
		t.Errorf("wrote %+v", env.calls)
	}
	if !strings.Contains(stdout, "ns2 is stopped for zone.example. in test") || !strings.Contains(stdout, "sidecarctl dns ns start ns2") {
		t.Errorf("printed %q", stdout)
	}
	env = newFakeDnsNsEnv()
	env.roots = []string{dnsRestoreTestRoot, "other.example."}
	if code, _, stderr := env.run("dns", "ns", "stop", "--root=Other.Example", "--reason=edge_lost", "ns1"); code != 0 {
		t.Fatalf("exited %d: %s", code, stderr)
	}
	if !slices.Equal(env.calls, []fakeDnsNsCall{{root: "other.example.", ns: "ns1", reason: "edge_lost"}}) {
		t.Errorf("wrote %+v", env.calls)
	}
	if env.openCount != 1 || env.closeCount != 1 {
		t.Errorf("opened %d and closed %d", env.openCount, env.closeCount)
	}
}

// start is gated: refused while a block behind the NS is silent or none reports there, while one serves below
// the restore serial, and while the root is restoring, each changing nothing; once every block serves at or
// above the restore serial it marks the NS running.
func TestDnsNsStartIsGatedOnEveryBlockServingTheRestoreSerial(t *testing.T) {
	restoreSerial := uint64(1<<24 + 40)
	cases := []struct {
		name       string
		served     uint64
		servedErr  error
		restoring  bool
		wantCode   int
		wantStderr string
	}{
		{name: "a silent block", servedErr: fmt.Errorf("%w: ns1's block edge-a/g2 is silent", dnsservice.ErrDnsNsSilent), wantCode: 1, wantStderr: "edge-a/g2 is silent"},
		{name: "below the restore serial", served: restoreSerial - 1, wantCode: 1, wantStderr: "below the restore serial"},
		{name: "restoring", served: restoreSerial, restoring: true, wantCode: 1, wantStderr: "the root is restoring"},
		{name: "at the restore serial", served: restoreSerial, wantCode: 0},
		{name: "above it", served: restoreSerial + 9, wantCode: 0},
	}
	for _, c := range cases {
		env := newFakeDnsNsEnv()
		env.state = dnsservice.DnsRootState{Root: dnsRestoreTestRoot, Serial: restoreSerial + 10, RestoreSerial: restoreSerial, Restoring: c.restoring}
		env.served["ns1"] = c.served
		env.servedErrs["ns1"] = c.servedErr
		code, stdout, stderr := env.run("dns", "ns", "start", "ns1")
		if code != c.wantCode || !strings.Contains(stderr, c.wantStderr) {
			t.Errorf("%s: exited %d with %q, want %d and %q", c.name, code, stderr, c.wantCode, c.wantStderr)
			continue
		}
		if c.wantCode != 0 {
			if len(env.calls) != 0 || stdout != "" {
				t.Errorf("%s: a refusal wrote %+v and printed %q", c.name, env.calls, stdout)
			}
			continue
		}
		if !slices.Equal(env.calls, []fakeDnsNsCall{{root: dnsRestoreTestRoot, ns: "ns1", start: true}}) || !strings.Contains(stdout, "ns1 runs for zone.example. in test") {
			t.Errorf("%s: wrote %+v and printed %q", c.name, env.calls, stdout)
		}
	}
}

// A line that names no NS, two, one dns.yml does not list, an empty reason or a flag the command does not take
// exits 2 with nothing written; a store that refuses exits 1 and prints nothing.
func TestDnsNsChangesNothingItCannotName(t *testing.T) {
	for _, c := range []struct {
		args     []string
		wantCode int
		want     string
	}{
		{args: []string{"dns", "ns", "stop"}, wantCode: 2, want: "want one NS label"},
		{args: []string{"dns", "ns", "start", "ns1", "ns2"}, wantCode: 2, want: "want one NS label"},
		{args: []string{"dns", "ns", "stop", "ns3"}, wantCode: 2, want: "is not an NS dns.yml lists"},
		{args: []string{"dns", "ns", "start", "ns3"}, wantCode: 2, want: "is not an NS dns.yml lists"},
		{args: []string{"dns", "ns", "stop", "--reason=", "ns1"}, wantCode: 2, want: "--reason names no reason"},
		{args: []string{"dns", "ns", "start", "--reason=lost", "ns1"}, wantCode: 2, want: "flag provided but not defined"},
		{args: []string{"dns", "ns", "stop", "--root=elsewhere.example", "ns1"}, wantCode: 2, want: "is not a root dns.yml serves"},
	} {
		env := newFakeDnsNsEnv()
		code, stdout, stderr := env.run(c.args...)
		if code != c.wantCode || !strings.Contains(stderr, c.want) || stdout != "" || len(env.calls) != 0 {
			t.Errorf("%q: exited %d with %q, printed %q, wrote %+v; want %d and %q", c.args, code, stderr, stdout, env.calls, c.wantCode, c.want)
		}
		if env.openCount != env.closeCount {
			t.Errorf("%q: opened %d and closed %d", c.args, env.openCount, env.closeCount)
		}
	}
	env := newFakeDnsNsEnv()
	env.writeErr = errors.New("dns tables are not linked in this binary")
	if code, stdout, stderr := env.run("dns", "ns", "stop", "ns1"); code != 1 || stdout != "" || !strings.Contains(stderr, "ns1 was not stopped for zone.example. in test: dns tables are not linked") {
		t.Errorf("a refusing store: exited %d with %q, printed %q", code, stderr, stdout)
	}
}
