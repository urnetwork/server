package main

import (
	"testing"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/model"
)

// The contract user cut command parses to the switches it changes: none shows
// them, and each option sets its own switch alone, to the value given. The
// values themselves are checked where they are stored
// (model.SetContractUserCut), so a wrong one arrives there as typed.
func TestContractUserCutCommandChangesTheNamedSwitchesAlone(t *testing.T) {
	for _, test := range []struct {
		args []string
		want model.ContractUserCutChange
	}{
		{args: []string{}},
		{args: []string{"--side-records=off"}, want: model.ContractUserCutChange{SideRecords: model.ContractUserCutOff}},
		{args: []string{"--unlink-at-close=on"}, want: model.ContractUserCutChange{UnlinkAtClose: model.ContractUserCutOn}},
		{args: []string{"--unlink-at-close=default"}, want: model.ContractUserCutChange{UnlinkAtClose: model.ContractUserCutDefault}},
		{args: []string{"--side-records=on", "--unlink-at-close=off"}, want: model.ContractUserCutChange{
			SideRecords: model.ContractUserCutOn, UnlinkAtClose: model.ContractUserCutOff,
		}},
		{args: []string{"--unlink-at-close=yes"}, want: model.ContractUserCutChange{UnlinkAtClose: "yes"}},
	} {
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"db", "contract-user-cut"}, test.args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", test.args, err)
		}
		if command, _ := opts.Bool("contract-user-cut"); !command {
			t.Fatalf("%v: not the contract user cut command", test.args)
		}
		if change := contractUserCutChange(opts); *change != test.want {
			t.Fatalf("%v: %+v, want %+v", test.args, *change, test.want)
		}
	}
	// a switch of another command is refused, not ignored. The parser's own
	// handler would print the usage and end the process.
	parser := &docopt.Parser{HelpHandler: docopt.NoHelpHandler}
	if _, err := parser.ParseArgs(bringyourctlUsage, []string{"db", "contract-user-cut", "--mode=on"}, "synthetic"); err == nil {
		t.Fatal("--mode was accepted")
	}
}
