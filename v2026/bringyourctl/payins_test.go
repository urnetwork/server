package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026/controller"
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
	for _, mode := range []string{"shadow", "live"} {
		opts := parse("payins", "events", mode, "--limit=20")
		events, _ := opts.Bool("events")
		live, _ := opts.Bool("live")
		if limit, err := opts.Int("--limit"); !events || live != (mode == "live") || err != nil || limit != 20 {
			t.Fatalf("payins events %s: %v", mode, opts)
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

// The approval names what it approves: the wallet the USDC goes to, the start,
// each coin's cap, and whether the key is there. A hash alone gave the approver
// nothing to compare.
func TestPayinsApprovalSaysWhatItApproves(t *testing.T) {
	approval := &controller.PayinSweepApproval{
		Hash: strings.Repeat("ab", 32), Start: time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC), Coins: []string{"btc", "sol"},
		WeeklyCapMicro: map[string]int64{"btc": 60_000_000}, Destination: "demand-usdc-wallet-example",
	}
	var out bytes.Buffer
	writePayinsApproval(&out, approval)
	for _, want := range []string{
		approval.Hash + "\n", "USDC goes to: demand-usdc-wallet-example\n", "since: 2027-01-04T00:00:00Z\n",
		"btc: at most $60 a week\n", "sol: at most twice the shadow week", "key: MISSING",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("the approval does not say %q:\n%s", want, out.String())
		}
	}
	approval.Key = true
	out.Reset()
	if writePayinsApproval(&out, approval); !strings.Contains(out.String(), "key: present\n") {
		t.Fatalf("with the key:\n%s", out.String())
	}
}
