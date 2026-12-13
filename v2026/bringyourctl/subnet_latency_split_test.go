package main

import (
	"testing"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect/v2026"
)

// `bringyourctl provider subnet-latency-split`: the read-only listing of the
// providers at or over a multiple of their subnet's lowest latency.

var providerSubnetLatencySplitTestParser = &docopt.Parser{HelpHandler: docopt.NoHelpHandler}

// Pure: the usage parses with and without a ratio, and the default is 2.
func TestProviderSubnetLatencySplitUsageParses(t *testing.T) {
	opts, err := providerSubnetLatencySplitTestParser.ParseArgs(bringyourctlUsage, []string{"provider", "subnet-latency-split"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"provider", "subnet-latency-split"} {
		value, _ := opts.Bool(command)
		connect.AssertEqual(t, value, true)
	}
	ratio, _ := opts.String("--ratio")
	connect.AssertEqual(t, ratio, "2")

	opts, err = providerSubnetLatencySplitTestParser.ParseArgs(bringyourctlUsage, []string{"provider", "subnet-latency-split", "--ratio=1.5"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	ratio, _ = opts.String("--ratio")
	connect.AssertEqual(t, ratio, "1.5")
}
