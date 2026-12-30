package main

import (
	"maps"
	"strings"
	"testing"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/model"
)

// The contract horizon command parses to the control fields it sets: none
// shows the control, a mode, a rate and a horizon set those fields, --remove
// deletes it. A horizon past the 18 days the published texts give is refused
// by name unless --past-published says that they were changed first, and a
// later horizon takes that back. What the command writes, the taskworker
// narrows to the same horizon.
func TestContractHorizonCommandKeepsThePublishedHorizon(t *testing.T) {
	settings := model.DefaultContractHorizonSettings()
	parse := func(args []string) (map[string]string, bool, error) {
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"db", "contract-horizon"}, args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if command, _ := opts.Bool("contract-horizon"); !command {
			t.Fatalf("%v: not the contract horizon command", args)
		}
		return contractHorizonControlChange(opts, settings)
	}
	horizon := func(days string, pastPublished string) map[string]string {
		return map[string]string{
			model.ContractHorizonControlFieldHorizonDays:   days,
			model.ContractHorizonControlFieldPastPublished: pastPublished,
		}
	}
	for _, test := range []struct {
		args   []string
		fields map[string]string
		remove bool
	}{
		{args: []string{}, fields: map[string]string{}},
		{args: []string{"--mode=off"}, fields: map[string]string{model.ContractHorizonControlFieldMode: "off"}},
		{args: []string{"--max-rows-per-second=0"}, fields: map[string]string{model.ContractHorizonControlFieldMaxRowsPerSecond: "0"}},
		{args: []string{"--horizon-days=14"}, fields: horizon("14", "no")},
		{args: []string{"--horizon-days=16"}, fields: horizon("16", "no")},
		{args: []string{"--horizon-days=18"}, fields: horizon("18", "no")},
		{args: []string{"--horizon-days=19", "--past-published"}, fields: horizon("19", "yes")},
		{args: []string{"--horizon-days=91", "--past-published"}, fields: horizon("91", "yes")},
		{args: []string{"--final-usage=drop"}, fields: map[string]string{model.ContractHorizonControlFieldFinalUsage: "drop"}},
		{args: []string{"--final-usage=keep"}, fields: map[string]string{model.ContractHorizonControlFieldFinalUsage: "keep"}},
		{args: []string{"--remove"}, fields: map[string]string{}, remove: true},
	} {
		fields, remove, err := parse(test.args)
		if err != nil {
			t.Fatalf("%v: %v", test.args, err)
		}
		if !maps.Equal(fields, test.fields) || remove != test.remove {
			t.Fatalf("%v: fields %v remove %t, want %v %t", test.args, fields, remove, test.fields, test.remove)
		}
	}
	for _, args := range [][]string{
		{"--mode=ON"},
		{"--final-usage=never"},
		{"--remove", "--final-usage=keep"},
		{"--max-rows-per-second=-1"},
		{"--max-rows-per-second=5001"},
		{"--horizon-days=13"},
		{"--horizon-days=16.5"},
		{"--horizon-days=92", "--past-published"},
		{"--horizon-days=16", "--past-published"},
		{"--past-published"},
		{"--remove", "--horizon-days=16"},
	} {
		if fields, _, err := parse(args); err == nil {
			t.Fatalf("%v was accepted: %v", args, fields)
		}
	}
	for _, args := range [][]string{{"--horizon-days=19"}, {"--horizon-days=91"}} {
		if _, _, err := parse(args); err == nil || !strings.Contains(err.Error(), "published texts") || !strings.Contains(err.Error(), "--past-published") {
			t.Fatalf("%v is not refused for the published texts: %v", args, err)
		}
	}
}
