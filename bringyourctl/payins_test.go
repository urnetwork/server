package main

import (
	"testing"

	"github.com/docopt/docopt-go"
)

// The payins commands parse, with release's week and coin.
func TestPayinsUsageParses(t *testing.T) {
	parse := func(args ...string) docopt.Opts {
		opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return opts
	}
	for _, command := range []string{"status", "approve-config"} {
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
}
