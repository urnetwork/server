// `sidecarctl compute search-cap` with its env and ledger call replaced (BAL-M13-02): the command line it takes and what
// it hands the ledger, what it prints, and each line it refuses before an env is opened.
// cmd_compute_search_cap_server_test.go runs it against the private test stack's compute_account.

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"
)

// One override the command handed the ledger.
type computeSearchCapTestCall struct {
	networkId operator.Id
	override  *int64
}

// The command over a recording ledger call, opened only for env local, answering the cap in force after as 777.
func computeSearchCapTestCommands(calls *[]*computeSearchCapTestCall, opened *int) *sidecarctlCommandSet {
	settings := defaultComputeLedgerCommandSettings()
	settings.openEnv = func(ctx context.Context, env string) (operator.Env, error) {
		*opened += 1
		if env != "local" {
			return nil, errors.New("not this process's env")
		}
		return nil, nil
	}
	settings.setSearchCap = func(env operator.Env, ctx context.Context, ledger *model.ComputeLedgerSettings, networkId operator.Id, override *int64) (*sidecarcontroller.ComputeSearchCapChange, error) {
		*calls = append(*calls, &computeSearchCapTestCall{networkId: networkId, override: override})
		before := int64(300)
		return &sidecarcontroller.ComputeSearchCapChange{Before: &before, After: override, CapAfter: 777}, nil
	}
	commands := newSidecarctlCommandSet()
	registered, _ := sidecarctlCommands.find(strings.Fields("compute search-cap"))
	command := *registered
	command.run = func(args []string, out io.Writer) error {
		return runComputeSearchCapWithSettings(args, settings, out)
	}
	commands.add(&command)
	return commands
}

// A cap hands the ledger its network and count and prints the change, the cap in force and who and why; --clear hands
// it nil.
func TestSidecarctlSearchCapParses(t *testing.T) {
	calls := []*computeSearchCapTestCall{}
	opened := 0
	commands := computeSearchCapTestCommands(&calls, &opened)
	networkId := "0190a8c1-0000-7000-8000-000000000002"
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	code := commands.run([]string{"compute", "search-cap", "local", networkId, "450", "--by=operator.example", "--reason=reviewed payment history"}, stdout, stderr)
	if code != 0 || len(calls) != 1 || calls[0].override == nil || *calls[0].override != 450 || calls[0].networkId.String() != networkId {
		t.Fatalf("exit %d, calls %+v: %s", code, calls, stderr.String())
	}
	for _, want := range []string{": 450, was 300\n", "in force now: 777 searches a UTC day", "by operator.example: reviewed payment history\n"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("the output %q lacks %q", stdout.String(), want)
		}
	}
	stdout.Reset()
	code = commands.run([]string{"compute", "search-cap", "local", networkId, "--clear", "--by=operator.example", "--reason=review ended"}, stdout, stderr)
	if code != 0 || len(calls) != 2 || calls[1].override != nil || !strings.Contains(stdout.String(), ": none, was 300\n") {
		t.Fatalf("the clear: exit %d, %+v, %q", code, calls, stdout.String())
	}
}

// Each line refused before any env is opened, with the usage exit, 2.
func TestSidecarctlSearchCapRefusesBadLines(t *testing.T) {
	calls := []*computeSearchCapTestCall{}
	opened := 0
	commands := computeSearchCapTestCommands(&calls, &opened)
	networkId := "0190a8c1-0000-7000-8000-000000000002"
	for label, line := range map[string][]string{
		"no count or clear":   {"local", networkId, "--by=operator.example", "--reason=r"},
		"both":                {"local", networkId, "450", "--clear", "--by=operator.example", "--reason=r"},
		"a negative count":    {"local", networkId, "-5", "--by=operator.example", "--reason=r"},
		"not a count":         {"local", networkId, "many", "--by=operator.example", "--reason=r"},
		"no network":          {"local", "--clear", "--by=operator.example", "--reason=r"},
		"a network not an id": {"local", "network-a", "450", "--by=operator.example", "--reason=r"},
		"no by":               {"local", networkId, "450", "--reason=r"},
		"no reason":           {"local", networkId, "450", "--by=operator.example"},
		"an env not a name":   {"../etc", networkId, "450", "--by=operator.example", "--reason=r"},
	} {
		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		if code := commands.run(append([]string{"compute", "search-cap"}, line...), stdout, stderr); code != 2 {
			t.Errorf("%s: exit %d: %s", label, code, stderr.String())
		}
	}
	if opened != 0 || len(calls) != 0 {
		t.Errorf("a refused line opened an env %d times and called the ledger %d", opened, len(calls))
	}
	// another env than the process's: nothing written, the error exit
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	if code := commands.run([]string{"compute", "search-cap", "staging", networkId, "450", "--by=operator.example", "--reason=r"}, stdout, stderr); code != 1 || len(calls) != 0 {
		t.Errorf("another env: exit %d, %d calls", code, len(calls))
	}
}
