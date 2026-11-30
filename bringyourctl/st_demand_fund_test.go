package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/big"
	"strings"
	"testing"

	"github.com/docopt/docopt-go"
)

func parseStDemandArgs(args ...string) (docopt.Opts, error) {
	return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
}

// The command lines the staging kit's run.sh fixes, and nothing looser: --alpha_rao is
// required, and neither command takes the deposit's --convert.
func TestStDemandCommandLines(t *testing.T) {
	for _, test := range []struct {
		args    []string
		command string
		dryRun  bool
	}{
		{[]string{"st", "demand-fund", "--alpha_rao=1000"}, "demand-fund", false},
		{[]string{"st", "demand-fund", "--alpha_rao=1000", "--dry-run"}, "demand-fund", true},
		{[]string{"st", "demand-transfer-stake", "--alpha_rao=1000"}, "demand-transfer-stake", false},
		{[]string{"st", "demand-transfer-stake", "--alpha_rao=1000", "--dry-run"}, "demand-transfer-stake", true},
	} {
		opts, err := parseStDemandArgs(test.args...)
		if err != nil {
			t.Fatal(test.args, err)
		}
		st, _ := opts.Bool("st")
		chosen, _ := opts.Bool(test.command)
		deposit, _ := opts.Bool("deposit")
		status, _ := opts.Bool("demand-status")
		alphaRao, _ := opts.String("--alpha_rao")
		dryRun, _ := opts.Bool("--dry-run")
		if !st || !chosen || deposit || status || alphaRao != "1000" || dryRun != test.dryRun {
			t.Fatal(test.args, opts)
		}
	}
	if opts, err := parseStDemandArgs("st", "demand-status"); err != nil {
		t.Fatal(err)
	} else if status, _ := opts.Bool("demand-status"); !status {
		t.Fatal(opts)
	}
	for _, args := range [][]string{
		{"st", "demand-fund"},
		{"st", "demand-fund", "--dry-run"},
		{"st", "demand-transfer-stake"},
		{"st", "demand-transfer-stake", "--dry-run"},
		{"st", "demand-fund", "--alpha_rao=1000", "--convert"},
		{"st", "demand-transfer-stake", "--alpha_rao=1000", "--convert"},
	} {
		if _, err := parseStDemandArgs(args...); err == nil {
			t.Fatal("accepted", args)
		}
	}
}

// --alpha_rao is a positive whole number of rao, in decimal digits, below 2^64. Any
// other value stops the command with code 2 before it reads or sends anything; what
// the command refuses is code 1 with its reason.
func TestStDemandCommandAmounts(t *testing.T) {
	type call struct {
		alphaRao *big.Int
		dryRun   bool
	}
	var calls []call
	var refusal error
	run := func(_ context.Context, alphaRao *big.Int, dryRun bool, out io.Writer) error {
		calls = append(calls, call{alphaRao: alphaRao, dryRun: dryRun})
		return refusal
	}
	command := func(args ...string) (int, string) {
		opts, err := parseStDemandArgs(args...)
		if err != nil {
			t.Fatal(args, err)
		}
		var stdout, stderr bytes.Buffer
		return stDemandCommand("demand-fund", opts, run, &stdout, &stderr), stderr.String()
	}
	for _, bad := range []string{"0", "00", "-5", "+5", "1e9", "0x10", "1_000", "1.5", " 5", "18446744073709551616", "100000000000000000000000", ""} {
		if code, stderr := command("st", "demand-fund", "--alpha_rao="+bad); code != 2 || !strings.Contains(stderr, "bad --alpha_rao") {
			t.Fatalf("%q: code %d, %q", bad, code, stderr)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("%d calls", len(calls))
	}
	for _, good := range []struct {
		text   string
		dryRun bool
	}{{"1", true}, {"1000", false}, {"18446744073709551615", true}} {
		args := []string{"st", "demand-fund", "--alpha_rao=" + good.text}
		if good.dryRun {
			args = append(args, "--dry-run")
		}
		if code, stderr := command(args...); code != 0 || stderr != "" {
			t.Fatalf("%q: code %d, %q", good.text, code, stderr)
		}
		last := calls[len(calls)-1]
		if last.alphaRao.String() != good.text || last.dryRun != good.dryRun {
			t.Fatalf("%q: %+v", good.text, last)
		}
	}
	refusal = errors.New("st: the alpha wallet holds 1 rao on its deposit hotkey, below the 1000 rao to transfer; nothing is sent")
	if code, stderr := command("st", "demand-fund", "--alpha_rao=1000"); code != 1 || !strings.Contains(stderr, "st demand-fund: st: the alpha wallet holds 1 rao") {
		t.Fatalf("code %d, %q", code, stderr)
	}
}
