package main

import (
	"testing"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect/v2026"
)

// Pure: the usage parses each form of `bringyourctl provider failed-exempt` and
// `bringyourctl provider slot-keep`, the options ask for the change they name,
// and half a change is refused.
func TestProviderIntentControlOpts(t *testing.T) {
	for _, command := range []string{"failed-exempt", "slot-keep"} {
		for _, c := range []struct {
			args          []string
			connectGroups string
			share         int
			off           bool
			change        bool
			refused       bool
		}{
			{args: nil},
			{args: []string{"--off"}, off: true, change: true},
			{args: []string{"--connect_groups=g1", "--share=20"}, connectGroups: "g1", share: 20, change: true},
			{args: []string{"--connect_groups=all", "--share=100"}, connectGroups: "all", share: 100, change: true},
			{args: []string{"--connect_groups=g1", "--share=20%"}, refused: true},
			{args: []string{"--connect_groups=g1"}, refused: true},
			{args: []string{"--share=20"}, refused: true},
		} {
			opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, append([]string{"provider", command}, c.args...), "test")
			if err != nil {
				if !c.refused {
					t.Errorf("%s %v: %s", command, c.args, err)
				}
				continue
			}
			connectGroups, share, off, change, err := parseProviderIntentControlOpts(opts)
			if (err != nil) != c.refused {
				t.Errorf("%s %v: %v", command, c.args, err)
				continue
			}
			if c.refused {
				continue
			}
			connect.AssertEqual(t, connectGroups, c.connectGroups)
			connect.AssertEqual(t, share, c.share)
			connect.AssertEqual(t, off, c.off)
			connect.AssertEqual(t, change, c.change)
		}
	}
}
