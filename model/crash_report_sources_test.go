package model

import (
	"encoding/json"
	"strings"
	"testing"
)

// A report of a named function's frames, as android, windows and linux send
// them (sdk crash_files.go).
func crashReportTestFunctionReport(platform string, source string) *CrashReport {
	return &CrashReport{
		ReportId:           crashReportTestId,
		Platform:           platform,
		Source:             source,
		Kind:               CrashReportKindCrash,
		AppVersion:         "2026.12.8",
		OsVersion:          "Android 15",
		CallStackPerThread: true,
		CallStacks: []*CrashReportCallStack{{
			ThreadAttributed: true,
			Frames: []*CrashReportFrame{
				{Function: "example.com/app.(*Client).run.func1", File: "transfer.go", Line: 1204},
				{Function: "com.example.Main$go$1.<init>", File: "Main.kt", Line: 42},
			},
		}},
	}
}

// Each platform's own sources are taken, and a named function alone says what
// happened. Only metrickit was, so a report of android, windows or linux was
// refused for good and the app forgot it.
func TestNormalizeCrashReportTakesEverySource(t *testing.T) {
	for _, taken := range []struct {
		platform string
		source   string
	}{
		{"android", "java"}, {"android", "go"}, {"android", "native"},
		{"windows", "go"}, {"windows", "native"},
		{"linux", "go"}, {"linux", "native"},
	} {
		normal, err := NormalizeCrashReport(crashReportTestFunctionReport(taken.platform, taken.source), DefaultCrashReportSettings())
		if err != nil {
			t.Fatalf("%s %s: %s", taken.platform, taken.source, err)
		}
		first, second := normal.CallStacks[0].Frames[0], normal.CallStacks[0].Frames[1]
		if normal.Source != taken.source || first.Function != "example.com/app.(*Client).run.func1" || first.File != "transfer.go" || first.Line != 1204 ||
			second.Function != "com.example.Main$go$1.<init>" || second.File != "Main.kt" || second.Line != 42 {
			t.Fatalf("%s %s: %+v %+v", taken.platform, taken.source, first, second)
		}
	}
}

// A function, a file or a line that is not one is blanked, never cut, and a
// report left with none says nothing.
func TestNormalizeCrashReportFunctionFrames(t *testing.T) {
	report := crashReportTestFunctionReport("linux", CrashReportSourceGo)
	report.CallStacks[0].Frames[0].File = "/home/jane/transfer.go"
	report.CallStacks[0].Frames[1].Line = -1
	report.CallStacks[0].Frames = append(report.CallStacks[0].Frames,
		&CrashReportFrame{Function: "open /home/jane: code=secret", File: "secret.go", Line: 7},
		&CrashReportFrame{Function: "/home/jane/transfer.go", File: "transfer.go", Line: 7},
		&CrashReportFrame{Function: strings.Repeat("f", 300)},
	)
	normal, err := NormalizeCrashReport(report, DefaultCrashReportSettings())
	if err != nil {
		t.Fatal(err)
	}
	content, err := json.Marshal(normal)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"jane", "secret", "fff"} {
		if strings.Contains(string(content), private) {
			t.Fatalf("kept %q: %s", private, content)
		}
	}
	frames := normal.CallStacks[0].Frames
	if frames[0].Function == "" || frames[0].File != "" || frames[0].Line != 0 || frames[1].File != "Main.kt" || frames[1].Line != 0 || frames[2].Line != 0 {
		t.Fatalf("the frames: %+v %+v %+v", frames[0], frames[1], frames[2])
	}

	report.CallStacks[0].Frames = report.CallStacks[0].Frames[2:]
	if _, err := NormalizeCrashReport(report, DefaultCrashReportSettings()); err == nil {
		t.Fatal("a report without a function was accepted")
	}
}
