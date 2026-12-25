package main

import (
	"testing"

	"github.com/docopt/docopt-go"
)

// The payins commands parse: pause and resume alone, release with its week and
// coin, settle with its send and exactly one outcome.
func TestPayinsUsageParses(t *testing.T) {
	parse := func(args ...string) docopt.Opts {
		opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return opts
	}
	for _, command := range []string{"status", "approve-config", "pause", "resume"} {
		opts := parse("payins", command)
		if on, _ := opts.Bool("payins"); !on {
			t.Fatalf("payins %s did not parse as payins", command)
		}
		if on, _ := opts.Bool(command); !on {
			t.Fatalf("payins %s did not parse its command", command)
		}
	}
	opts := parse("payins", "release", "--week=2027-01-11", "--coin=btc")
	week, _ := opts.String("--week")
	coin, _ := opts.String("--coin")
	if release, _ := opts.Bool("release"); !release || week != "2027-01-11" || coin != "btc" {
		t.Fatalf("payins release: %v", opts)
	}
	if _, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, []string{"payins", "release", "--week=2027-01-11"}, "test"); err == nil {
		t.Fatal("payins release without --coin parsed")
	}
	opts = parse("payins", "settle", "--transfer=zec/2027-01-11/1799625660", "--sent=zec-tx-1")
	transfer, _ := opts.String("--transfer")
	sent, _ := opts.String("--sent")
	if settle, _ := opts.Bool("settle"); !settle || transfer != "zec/2027-01-11/1799625660" || sent != "zec-tx-1" {
		t.Fatalf("payins settle --sent: %v", opts)
	}
	opts = parse("payins", "settle", "--transfer=zec/2027-01-11/1799625660", "--not-sent")
	if notSent, _ := opts.Bool("--not-sent"); !notSent {
		t.Fatalf("payins settle --not-sent: %v", opts)
	}
	opts = parse("payins", "settle-swap", "--transfer=xmr/test", "--btc-tx=withdrawal", "--btc-amount=0.0119")
	if swap, _ := opts.Bool("settle-swap"); !swap || opts["--transfer"] != "xmr/test" || opts["--btc-tx"] != "withdrawal" || opts["--btc-amount"] != "0.0119" {
		t.Fatalf("payins settle-swap parsed as %v", opts)
	}
	for _, args := range [][]string{
		{"payins", "settle-swap", "--transfer=xmr/test", "--btc-tx=withdrawal"},
		{"payins", "settle-swap", "--transfer=xmr/test", "--btc-amount=0.0119"},
		{"payins", "settle", "--transfer=zec/2027-01-11/1799625660"},
		{"payins", "settle", "--transfer=zec/2027-01-11/1799625660", "--sent=zec-tx-1", "--not-sent"},
	} {
		if _, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test"); err == nil {
			t.Fatalf("%v parsed", args)
		}
	}
}
