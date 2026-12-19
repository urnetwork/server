package main

import (
	"maps"
	"testing"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026/model"
)

// The contract origin unlink command parses to the control fields it sets:
// none shows the control, a mode, a rate and an age set those fields, --remove
// deletes it; a mode other than off, dry_run or on, a rate that is not a
// number from zero to the code's ceiling, an age outside 14 to 91 whole days,
// and --remove with fields are refused.
func TestContractOriginUnlinkCommandParses(t *testing.T) {
	settings := model.DefaultContractOriginUnlinkSettings()
	for _, test := range []struct {
		args   []string
		fields map[string]string
		remove bool
	}{
		{args: []string{}, fields: map[string]string{}},
		{args: []string{"--mode=dry_run"}, fields: map[string]string{model.ContractOriginUnlinkControlFieldMode: "dry_run"}},
		{args: []string{"--mode=off"}, fields: map[string]string{model.ContractOriginUnlinkControlFieldMode: "off"}},
		{args: []string{"--mode=on", "--max-rows-per-second=200", "--age-days=14"}, fields: map[string]string{
			model.ContractOriginUnlinkControlFieldMode:             "on",
			model.ContractOriginUnlinkControlFieldMaxRowsPerSecond: "200",
			model.ContractOriginUnlinkControlFieldAgeDays:          "14",
		}},
		{args: []string{"--max-rows-per-second=0"}, fields: map[string]string{model.ContractOriginUnlinkControlFieldMaxRowsPerSecond: "0"}},
		{args: []string{"--age-days=91"}, fields: map[string]string{model.ContractOriginUnlinkControlFieldAgeDays: "91"}},
		{args: []string{"--remove"}, fields: map[string]string{}, remove: true},
	} {
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"db", "contract-origin-unlink"}, test.args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", test.args, err)
		}
		if command, _ := opts.Bool("contract-origin-unlink"); !command {
			t.Fatalf("%v: not the contract origin unlink command", test.args)
		}
		fields, remove, err := contractOriginUnlinkControlChange(opts, settings)
		if err != nil {
			t.Fatalf("%v: %v", test.args, err)
		}
		if !maps.Equal(fields, test.fields) || remove != test.remove {
			t.Fatalf("%v: fields %v remove %t, want %v %t", test.args, fields, remove, test.fields, test.remove)
		}
	}
	for _, args := range [][]string{
		{"--mode=dryrun"},
		{"--mode=ON"},
		{"--mode= on"},
		{"--max-rows-per-second=fast"},
		{"--max-rows-per-second=-1"},
		{"--max-rows-per-second=5001"},
		{"--age-days=13"},
		{"--age-days=92"},
		{"--age-days=14.5"},
		{"--remove", "--mode=off"},
	} {
		opts, err := docopt.ParseArgs(bringyourctlUsage, append([]string{"db", "contract-origin-unlink"}, args...), "synthetic")
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if _, _, err := contractOriginUnlinkControlChange(opts, settings); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
	// What the command writes, the taskworker narrows to the same control.
	control := model.NarrowContractOriginUnlinkControl(map[string]string{
		model.ContractOriginUnlinkControlFieldMode: "dry_run",
	}, settings)
	if control.Mode != model.ContractHorizonModeDryRun || control.MaxRowsPerSecond != settings.DefaultMaxRowsPerSecond {
		t.Fatalf("dry_run narrows to %+v", control)
	}
}
