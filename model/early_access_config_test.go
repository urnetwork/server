package model

import (
	"strings"
	"testing"
)

// Only a program that the file sets to dry_run takes requests, and whatever is
// wrong in the file closes, never opens.
func TestEarlyAccessConfigFailsClosed(t *testing.T) {
	for _, c := range []struct {
		name string
		file string
		open bool
		// in the problem that is logged; empty for none
		problem string
	}{
		{name: "takes requests", file: "programs: {sidecar: {mode: dry_run}}", open: true},
		{name: "off", file: "programs: {sidecar: {mode: off}}"},
		{name: "empty", file: ""},
		{name: "no programs", file: "programs: {}"},
		{name: "another program", file: "programs: {other: {mode: dry_run}}"},
		{name: "no mode", file: "programs: {sidecar: {}}", problem: "mode"},
		{name: "nothing under it", file: "programs: {sidecar: }", problem: "mode"},
		{name: "a mode this server cannot do", file: "programs: {sidecar: {mode: on}}", problem: "mode"},
		{name: "a key it does not know", file: "programs: {sidecar: {mode: dry_run, daily_admit: 25}}", problem: "daily_admit"},
		{name: "no yaml", file: "programs: [", problem: EarlyAccessConfigFileName},
		{name: "a wrong neighbor", file: "programs: {sidecar: {mode: dry_run}, Other Program: {mode: dry_run}}", open: true, problem: "Other Program"},
	} {
		config, err := ParseEarlyAccessConfig([]byte(c.file))
		if config.Open(EarlyAccessProgramSidecar) != c.open {
			t.Errorf("%s: open = %t", c.name, !c.open)
		}
		if (err == nil) != (c.problem == "") || err != nil && !strings.Contains(err.Error(), c.problem) {
			t.Errorf("%s: problem = %v, want one of %q", c.name, err, c.problem)
		}
	}
	if (*EarlyAccessConfig)(nil).Open(EarlyAccessProgramSidecar) {
		t.Error("no file takes requests")
	}
}
