package main

// M1's gate (TEST-M1-11): gates.yml is what sidecar's catalog and sweeps generate, the tool reads it whole,
// a row's commands run, an entry review runs no Gn-out rows, -list resolves without running, and M1's sweep
// lists on this tree.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/fault"
	"gopkg.in/yaml.v3"
)

// gates.yml is GateFile's output byte for byte, so catalog.yml stays the one source (C-18). With
// SIDECAR_REGENERATE_GATES=1 it writes the file instead.
func TestGatesYmlIsTheCatalogsGateMap(t *testing.T) {
	generated, err := fault.GateFile(fault.DefaultCatalog())
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("SIDECAR_REGENERATE_GATES") == "1" {
		if err := os.WriteFile("gates.yml", generated, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote gates.yml: %d bytes", len(generated))
		return
	}
	committed, err := os.ReadFile("gates.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(committed, generated) {
		committedLines := strings.Split(string(committed), "\n")
		generatedLines := strings.Split(string(generated), "\n")
		line := 0
		for line < len(committedLines) && line < len(generatedLines) && committedLines[line] == generatedLines[line] {
			line += 1
		}
		t.Fatalf("gates.yml is not what catalog.yml and the sweeps generate, from line %d; run SIDECAR_REGENERATE_GATES=1 go test ./local/sidecar-gate -run '^TestGatesYmlIsTheCatalogsGateMap$'", line+1)
	}
}

// Every field gates.yml holds is one the tool reads, so no row carries a value no report shows.
func TestGatesYmlHoldsOnlyWhatTheToolReads(t *testing.T) {
	data, err := os.ReadFile("gates.yml")
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	gates := &gatesFile{}
	if err := decoder.Decode(gates); err != nil {
		t.Fatal(err)
	}
	for _, gate := range fault.GateNames() {
		if _, ok := gates.Gates[gate]; !ok {
			t.Errorf("gates.yml has no gate %s", gate)
		}
	}
}

// A row's commands run beside its tests: exit 0 passes and anything else fails the row.
func TestGateRowRunsItsCommands(t *testing.T) {
	gates := `gates:
  M1:
    - item: "a check that passes"
      commands:
        - {repo: fixture, command: [./check.sh, pass]}
    - item: "a check that fails"
      commands:
        - {repo: fixture, command: [./check.sh, fail]}
      tests:
        - {repo: fixture, package: ./widget, names: [TestPasses]}
`
	options := writeGateFixture(t, gates, "ids: {}\n")
	if err := os.WriteFile(filepath.Join(options.root, "fixture", "check.sh"), []byte("#!/bin/sh\n[ \"$1\" = pass ]\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	report, err := runGate(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := gateOutcomes(report.rows)
	if outcomes["a check that passes"] != gatePass || outcomes["a check that fails"] != gateFail {
		t.Fatalf("outcomes %v", outcomes)
	}
}

// A flagged row requires evidence from every named store test. A sibling's log and a declaration in
// list mode supply no runtime evidence. The generated flags still agree with the catalog.
func TestAStoreClockRowSaysItsTimeWasTranslated(t *testing.T) {
	gates := `gates:
  M2:
    - row: FS-59
      tests:
        - {repo: fixture, package: ./widget, stores: true, names: [TestWithClock]}
      store_clock: true
    - row: FS-2
      tests:
        - {repo: fixture, package: ./widget, stores: true, names: [TestWithClock, TestWithoutClock]}
    - row: FS-60
      tests:
        - {repo: fixture, package: ./widget, stores: true, names: [TestWithClock, TestWithoutClock]}
      store_clock: true
`
	options := writeGateFixture(t, gates, "ids: {}\n")
	options.gate = "M2"
	content := "package widget\nimport \"testing\"\n" +
		"func TestWithClock(t *testing.T) { t.Log(\"" + fault.GateStoreClockWitness + "\", t.Name()); t.Log(\"" + fault.GateStoreClockWitness + " TestWithoutClock\") }\n" +
		"func TestWithoutClock(t *testing.T) {}\n"
	if err := os.WriteFile(filepath.Join(options.root, "fixture", "widget", "clock_test.go"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(options.root, "stores.sh")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\ncd \"$1\" || exit 1\nshift\nexec go test \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	options.environ = append(options.environ, gateStoreWrapperVariable+"="+wrapper)
	report, err := runGate(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range report.rows {
		details := strings.Join(result.details, "\n")
		said := strings.Contains(details, gateStoreClockDetail)
		switch result.label {
		case "FS-59":
			if !said || result.outcome != gatePass {
				t.Errorf("FS-59: %s, %q", result.outcome, result.details)
			}
		case "FS-2":
			if said || result.outcome != gatePass {
				t.Errorf("FS-2: %s, %q", result.outcome, result.details)
			}
		case "FS-60":
			if result.outcome != gateMissing || !strings.Contains(details, "TestWithoutClock: passed without") {
				t.Errorf("FS-60 lacked its own evidence: %s, %q", result.outcome, result.details)
			}
		}
	}
	options.list = true
	listed, err := runGate(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range listed.rows {
		if strings.Contains(strings.Join(result.details, "\n"), gateStoreClockDetail) {
			t.Errorf("list mode claimed a translation for %s", result.label)
		}
	}
	committed := &gatesFile{}
	data, err := os.ReadFile("gates.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, committed); err != nil {
		t.Fatal(err)
	}
	flagged := 0
	for _, row := range committed.Gates["M2"] {
		testCase := fault.DefaultCatalog().Case(row.Row, row.Case)
		if row.Row == "" || testCase == nil {
			continue
		}
		if row.StoreClock != testCase.StoreClock {
			t.Errorf("gates.yml's %s says store_clock %t", testCase, row.StoreClock)
		}
		if row.StoreClock {
			flagged += 1
		}
	}
	if flagged == 0 {
		t.Error("no M2 row of gates.yml is store_clock")
	}
}

// An entry review is no Gn-out: it runs its own rows and neither FS-55's every rows nor FS-54.
func TestAnEntryGateRunsNoGnOutRows(t *testing.T) {
	gates := strings.Replace(fixtureGates, "  every:", "  M2-in:\n    - row: FS-46\n      tests:\n        - {repo: fixture, package: ./widget, names: [TestPasses]}\n  every:", 1)
	options := writeGateFixture(t, gates, "ids: {}\n")
	options.gate = "M2-in"
	report, err := runGate(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	if outcomes := gateOutcomes(report.rows); len(outcomes) != 1 || outcomes["FS-46"] != gatePass {
		t.Fatalf("M2-in ran %v", outcomes)
	}
	if report.group != "" {
		t.Fatalf("an entry review registers group %q", report.group)
	}
}

// -list runs nothing: a declared test lists, one that fails lists too, since nothing ran, a removed one is
// missing, and a stores row lists with no wrapper.
func TestGateListResolvesWithoutRunning(t *testing.T) {
	options := writeGateFixture(t, fixtureGates, fixtureMatrix)
	options.list = true
	report, err := runGate(context.Background(), options)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"FS-901":                        gateListed,
		"FS-902":                        gateListed,
		"FS-903":                        gateMissing,
		"FS-904":                        gateMissing,
		"a run on the production hosts": gateOpen,
		"FS-905":                        gateListed,
		"FS-906":                        gateListed,
		"FS-907":                        gateListed,
	}
	got := gateOutcomes(report.rows)
	for label, outcome := range want {
		if got[label] != outcome {
			t.Errorf("%s: %s, want %s", label, got[label], outcome)
		}
	}
	if report.failed() {
		t.Error("a list run failed")
	}
	var out bytes.Buffer
	report.Write(&out)
	for _, text := range []string{"This is -list: nothing ran.", "- rows: 5 listed, 0 fail, 2 missing, 1 open"} {
		if !strings.Contains(out.String(), text) {
			t.Errorf("the report lacks %q:\n%s", text, out.String())
		}
	}
}

// A failing name says what failed it, a declared test a crash cut off fails where one that does not exist is
// missing, and a declared test its entry's tags leave out of the build says so.
func TestGateTestTellsACrashFromAMissingTest(t *testing.T) {
	options := writeGateFixture(t, fixtureGates, fixtureMatrix)
	widget := filepath.Join(options.root, "fixture", "widget")
	files := map[string]string{
		"crash_test.go": "package widget\n\nimport \"testing\"\n\n" +
			"func TestCrashes(t *testing.T) {\n\tpanic(\"a planted crash\")\n}\n\n" +
			"func TestAfterTheCrash(t *testing.T) {\n}\n",
		"tagged_test.go": "//go:build fixture_tagged\n\npackage widget\n\nimport \"testing\"\n\n" +
			"func TestTagged(t *testing.T) {\n}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(widget, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range []struct {
		names   []string
		outcome string
		details []string
	}{
		{[]string{"TestFails"}, gateFail, []string{"TestFails: fail: widget_test.go:", "a planted failure"}},
		{[]string{"TestCrashes", "TestAfterTheCrash"}, gateFail, []string{"TestCrashes: fail: panic: a planted crash", "TestAfterTheCrash: declared, and the run ended before it reported"}},
		{[]string{"TestPasses", "TestTagged", "TestDoesNotExist"}, gateMissing, []string{"TestPasses: pass", "TestTagged: declared, but not in this build", "TestDoesNotExist: no such test"}},
	} {
		outcome, details := runGateTest(context.Background(), options, &gateReport{}, gateTest{Repo: "fixture", Package: "./widget", Names: entry.names})
		joined := strings.Join(details, "\n")
		if outcome != entry.outcome {
			t.Errorf("%v: %s, want %s:\n%s", entry.names, outcome, entry.outcome, joined)
		}
		for _, want := range entry.details {
			if !strings.Contains(joined, want) {
				t.Errorf("%v: the details lack %q:\n%s", entry.names, want, joined)
			}
		}
	}
}

// An entry many rows name runs once a report, and one whose package declares none of its names reads missing
// without a run, so the trace's schedules that no thin test shows yet cost no build.
func TestGateRunsEachEntryOnceAReport(t *testing.T) {
	options := writeGateFixture(t, fixtureGates, fixtureMatrix)
	widget := filepath.Join(options.root, "fixture", "widget")
	runs := filepath.Join(t.TempDir(), "runs")
	options.environ = append(options.environ, "FIXTURE_RUNS="+runs)
	counted := "package widget\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\n" +
		"func TestCountsItsRuns(t *testing.T) {\n" +
		"\tfile, err := os.OpenFile(os.Getenv(\"FIXTURE_RUNS\"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)\n" +
		"\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\tdefer file.Close()\n\tfile.WriteString(\"run\\n\")\n}\n"
	if err := os.WriteFile(filepath.Join(widget, "count_test.go"), []byte(counted), 0o600); err != nil {
		t.Fatal(err)
	}
	countRuns := func() int {
		data, err := os.ReadFile(runs)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return bytes.Count(data, []byte("\n"))
	}
	entry := gateTest{Repo: "fixture", Package: "./widget", Names: []string{"TestCountsItsRuns"}}
	report := &gateReport{}
	for range 3 {
		if outcome, details := runGateTest(context.Background(), options, report, entry); outcome != gatePass {
			t.Fatalf("the counted entry: %s, %v", outcome, details)
		}
	}
	if count := countRuns(); count != 1 {
		t.Fatalf("one report ran the entry %d times", count)
	}
	if outcome, _ := runGateTest(context.Background(), options, &gateReport{}, entry); outcome != gatePass || countRuns() != 2 {
		t.Fatalf("a second report: %s after %d runs", outcome, countRuns())
	}

	// a package that no longer builds: an entry naming a declared test fails, and one naming none reads missing
	if err := os.WriteFile(filepath.Join(widget, "broken.go"), []byte("package widget\n\nfunc Broken() int {\n\treturn \"two\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outcome, details := runGateTest(context.Background(), options, report, gateTest{Repo: "fixture", Package: "./widget", Names: []string{"TestPasses"}})
	if outcome != gateFail || !strings.Contains(strings.Join(details, "\n"), "did not build or run") {
		t.Fatalf("a declared test in a broken package: %s, %v", outcome, details)
	}
	outcome, details = runGateTest(context.Background(), options, report, gateTest{Repo: "fixture", Package: "./widget", Names: []string{"TestFs901NotYetWritten"}})
	if outcome != gateMissing || !strings.Contains(strings.Join(details, "\n"), "TestFs901NotYetWritten: no such test") {
		t.Fatalf("an entry naming no declared test: %s, %v", outcome, details)
	}
	outcome, details = runGateTest(context.Background(), options, report, gateTest{Repo: "fixture", Package: "./absent", Names: []string{"TestPasses"}})
	if outcome != gateMissing || !strings.Contains(strings.Join(details, "\n"), "no such package here") {
		t.Fatalf("an entry in a package that is not there: %s, %v", outcome, details)
	}
}

// sidecar-gate -list M1 on this tree: the path from catalog.yml through gates.yml to the report runs, every
// row of M1's sweep names tests that are declared or explicitly pending, FS-55 rides along as every Gn-out's,
// and the report names the commit set it read.
func TestGateM1ListsOnThisTree(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "sidecar", "sidecartest", "fault", "catalog.yml")); err != nil {
		t.Skipf("not run: no sidecar checkout beside the server (%v)", err)
	}
	environ := slices.DeleteFunc(os.Environ(), func(variable string) bool {
		return strings.HasPrefix(variable, gateStoreWrapperVariable+"=")
	})
	report, err := runGate(context.Background(), &gateOptions{
		gate:           "M1",
		base:           "sidecar",
		root:           root,
		serverRelative: "server",
		gatesPath:      "gates.yml",
		matrixPath:     "ops-matrix.yml",
		repos:          gateRepos,
		environ:        environ,
		settings:       defaultGateSettings(),
		list:           true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Owner decision 821 places these two cases at M1. When sig-fs150 declares their tests, remove the entries.
	expectedMissing := map[string][]string{
		"FS-150 (hello)": {
			"sidecar/sidecartest/fault TestFs150Hello: no such test",
			"server/sidecart3 TestFs150HelloOnT3: no such test",
		},
		"FS-150 (tokens)": {
			"sidecar/sidecartest/fault TestFs150Tokens: no such test",
			"server/sidecart3 TestFs150TokensOnT3: no such test",
		},
	}
	labels := map[string]bool{}
	for _, result := range report.rows {
		labels[result.label] = true
		t.Logf("%s: %s", result.label, result.outcome)
		if details, pending := expectedMissing[result.label]; pending {
			if result.outcome != gateMissing || !slices.Equal(result.details, details) {
				t.Errorf("%s reads %s with %q, and owner decision 821 expects missing with %q until sig-fs150",
					result.label, result.outcome, result.details, details)
			}
			delete(expectedMissing, result.label)
			continue
		}
		switch result.outcome {
		case gateListed, gateOpen:
		default:
			t.Errorf("%s reads %s on this tree: %s", result.label, result.outcome, strings.Join(result.details, "; "))
		}
	}
	for label := range expectedMissing {
		t.Errorf("M1's report lacks %s, which owner decision 821 places there", label)
	}
	if !labels["FS-54"] || !labels["FS-55"] || len(report.rows) < 10 {
		t.Fatalf("M1's rows: %v", labels)
	}
	for _, repo := range []string{"sidecar", "server"} {
		head, err := exec.Command("git", "-C", filepath.Join(root, repo), "rev-parse", "HEAD").Output()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(report.commits, func(commit gateCommit) bool {
			return commit.repo == repo && commit.commit == strings.TrimSpace(string(head))
		}) {
			t.Errorf("the commit set lacks %s at %s: %+v", repo, head, report.commits)
		}
	}
}
