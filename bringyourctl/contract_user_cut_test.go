package main

import (
	"testing"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/model"
)

// The contract user cut command parses to the switch it changes: none shows it,
// and the option sets it to the value given. The value itself is checked where
// it is stored (model.SetContractUserCut), so a wrong one arrives there as
// typed.
func TestContractUserCutCommandChangesTheNamedSwitch(t *testing.T) {
	for _, test := range []struct {
		args []string
		want model.ContractUserCutChange
	}{
		{args: []string{}},
		{args: []string{"--side-records=off"}, want: model.ContractUserCutChange{SideRecords: model.ContractUserCutOff}},
		{args: []string{"--side-records=default"}, want: model.ContractUserCutChange{SideRecords: model.ContractUserCutDefault}},
		{args: []string{"--side-records=yes"}, want: model.ContractUserCutChange{SideRecords: "yes"}},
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
