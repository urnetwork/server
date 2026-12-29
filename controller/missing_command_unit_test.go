package controller

// Pure tests of the missing commands' report: what it adds, and what it is refused for (SHL-11).

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/urnetwork/server/model"
)

const missingCommandTestCanary = "canary-4f1c-payroll.sh"

func missingCommandTestKnown(name string) bool {
	return name == "ffmpeg" || name == "jq" || strings.HasPrefix(name, "known-")
}

// A name off the list counts as other, also one that only looks like a known one, and the list can't lend "other" to a
// command of that name.
func TestMissingCommandCountsKeepKnownNamesAlone(t *testing.T) {
	settings := DefaultMissingCommandsSettings()
	report := &MissingCommandsArgs{
		Commands: []MissingCommandCount{
			{Name: "ffmpeg", Count: 3},
			{Name: missingCommandTestCanary, Count: 2},
			{Name: "FFMPEG", Count: 1},
			{Name: "ffmpeg ", Count: 1},
			{Name: "/usr/bin/ffmpeg", Count: 1},
			{Name: "jq", Count: 1},
			{Name: model.MissingCommandOther, Count: 1},
		},
		Other: 12,
	}
	for _, isKnown := range []func(string) bool{
		missingCommandTestKnown,
		func(name string) bool { return name == model.MissingCommandOther || missingCommandTestKnown(name) },
	} {
		nameCounts, err := missingCommandCounts(report, isKnown, settings)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[string]int64{"ffmpeg": 3, "jq": 1, model.MissingCommandOther: 18}; !maps.Equal(nameCounts, want) {
			t.Fatalf("the report adds %v, want %v", nameCounts, want)
		}
	}
	nameCounts, err := missingCommandCounts(&MissingCommandsArgs{}, missingCommandTestKnown, settings)
	if err != nil || len(nameCounts) != 0 {
		t.Fatalf("an empty report adds %v: %v", nameCounts, err)
	}
}

// One report adds at most MaxCount to a name and to other, however many unknown names it sends, and no count overflows.
func TestMissingCommandCountsAreCapped(t *testing.T) {
	settings := DefaultMissingCommandsSettings()
	if settings.MaxNameCount != 100 || settings.MaxCount != 1000 {
		t.Fatalf("the limits are %d names and %d times", settings.MaxNameCount, settings.MaxCount)
	}
	const most = int64(1<<63 - 1)
	report := &MissingCommandsArgs{
		Commands: []MissingCommandCount{{Name: "ffmpeg", Count: most}, {Name: "jq", Count: 1000}, {Name: "a", Count: most}, {Name: "b", Count: most}},
		Other:    most,
	}
	nameCounts, err := missingCommandCounts(report, missingCommandTestKnown, settings)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int64{"ffmpeg": 1000, "jq": 1000, model.MissingCommandOther: 1000}; !maps.Equal(nameCounts, want) {
		t.Fatalf("the report adds %v, want %v", nameCounts, want)
	}
}

// A malformed report is refused whole, with 400 and nothing of its body in the error.
func TestMissingCommandCountsRefuseAMalformedReport(t *testing.T) {
	settings := DefaultMissingCommandsSettings()
	names := func(count int) []MissingCommandCount {
		commands := []MissingCommandCount{}
		for i := range count {
			commands = append(commands, MissingCommandCount{Name: fmt.Sprintf("known-%d", i), Count: 1})
		}
		return commands
	}
	if nameCounts, err := missingCommandCounts(&MissingCommandsArgs{Commands: names(100)}, missingCommandTestKnown, settings); err != nil || len(nameCounts) != 100 {
		t.Fatalf("100 names add %d: %v", len(nameCounts), err)
	}
	for what, report := range map[string]*MissingCommandsArgs{
		"101 names":        {Commands: names(101)},
		"no name":          {Commands: []MissingCommandCount{{Name: "ffmpeg", Count: 1}, {Count: 1}}},
		"a zero count":     {Commands: []MissingCommandCount{{Name: "ffmpeg", Count: 1}, {Name: "jq"}}},
		"a negative count": {Commands: []MissingCommandCount{{Name: missingCommandTestCanary, Count: -1}}},
		"a name twice":     {Commands: []MissingCommandCount{{Name: missingCommandTestCanary, Count: 1}, {Name: missingCommandTestCanary, Count: 1}}},
		"a negative other": {Commands: names(1), Other: -1},
	} {
		nameCounts, err := missingCommandCounts(report, missingCommandTestKnown, settings)
		if nameCounts != nil || err == nil || !strings.HasPrefix(err.Error(), "400 ") || strings.Contains(err.Error(), missingCommandTestCanary) {
			t.Errorf("%s: adds %v, error %v", what, nameCounts, err)
		}
	}
}

// The body as a device sends it, and the bodies that aren't a report. The decoder's error, which the router may log,
// holds nothing of the body.
func TestMissingCommandsArgsDecodeAReportAlone(t *testing.T) {
	report := &MissingCommandsArgs{}
	if err := json.Unmarshal([]byte(`{"commands": [{"name": "ffmpeg", "count": 3}], "other": 12}`), report); err != nil {
		t.Fatal(err)
	}
	if len(report.Commands) != 1 || report.Commands[0] != (MissingCommandCount{Name: "ffmpeg", Count: 3}) || report.Other != 12 {
		t.Fatalf("read as %+v", report)
	}
	for _, body := range []string{
		`[]`,
		`"` + missingCommandTestCanary + `"`,
		`{"commands": "` + missingCommandTestCanary + `"}`,
		`{"commands": ["` + missingCommandTestCanary + `"]}`,
		`{"commands": [{"name": "` + missingCommandTestCanary + `", "count": "3"}]}`,
		`{"commands": [{"name": "ffmpeg", "count": 1.5}]}`,
		`{"commands": [{"name": "ffmpeg", "count": 99999999999999999999}]}`,
		// what a report must never carry
		`{"commands": [], "network_id": "` + missingCommandTestCanary + `"}`,
		`{"commands": [{"name": "ffmpeg", "count": 1, "args": "` + missingCommandTestCanary + `"}]}`,
	} {
		err := json.Unmarshal([]byte(body), &MissingCommandsArgs{})
		if err == nil || strings.Contains(err.Error(), "canary") {
			t.Errorf("%s: %v", body, err)
		}
	}
}
