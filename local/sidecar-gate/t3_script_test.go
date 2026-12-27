package main

// server's sidecar-t3.sh itself, on a stand-in for the go command that says what it was asked and answers as the case
// has it: the steps a failure leaves unrun, KEEP_GOING, the last phase, the skips a passing step hides, the parts of
// the rows and clauses, and the pin it keeps. No store is started and nothing is built.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The go command of the fixture. FAKE_FAIL is a regular expression: a call whose arguments or part match it fails. A
// built test binary is this script again, by the name it was built under.
const t3ScriptFakeGo = `#!/usr/bin/env bash
part=${SIDECAR_T3_ROWS_PART:-${SIDECAR_T3_CLAUSES_PART:-}}
call="$* part=$part"
printf '%s\n' "$(basename "$0") $call" >>"$FAKE_CALLS"
fails() { [ -n "${FAKE_FAIL:-}" ] && printf '%s\n' "$call" | grep -qE -- "$FAKE_FAIL"; }
case "$1 ${2:-}" in
  "test -c")
    [ "$3" = -o ] || exit 2
    cp "$0" "$4"
    ;;
  "test "*)
    echo "I1222 07:23:40.330763     231 host.go:647] a block's own line"
    echo "=== RUN   TestDnsConformanceDelvValidatesAgainstTheKsk"
    case "$*" in
      *TestDnsConformance*)
        echo "    dns_conformance_test.go:159: not run, which is no pass: no delv here"
        echo "--- SKIP: TestDnsConformanceDelvValidatesAgainstTheKsk (0.00s)"
        ;;
    esac
    fails && { echo "--- FAIL: TestPlanted (0.01s)"; exit 3; }
    echo "--- PASS: TestPlanted (0.01s)"
    ;;
  "run "*)
    fails && { echo "FS-1 planted: fail"; exit 1; }
    echo "FS-1 planted: pass"
    ;;
  "-test.v "*)
    fails && { echo "--- FAIL: TestT3Rows (0.01s)"; exit 1; }
    echo "    net_test.go:574: FS-0 on T3: part $part"
    echo "--- PASS: TestT3Rows (0.01s)"
    ;;
esac
exit 0
`

// The script beside stand-ins for what it reads and runs.
type t3ScriptFixture struct {
	t    *testing.T
	root string
}

func newT3ScriptFixture(t *testing.T) *t3ScriptFixture {
	t.Helper()
	script, err := os.ReadFile("../../sidecar-t3.sh")
	if err != nil {
		t.Fatal(err)
	}
	self := &t3ScriptFixture{t: t, root: t.TempDir()}
	for name, content := range map[string]string{
		"server/sidecar-t3.sh": string(script),
		// the stores' preflight has tests of its own (test_harness_test.go)
		"server/test-env.sh":                 "true\n",
		"server/go.mod":                      "module example.com/server\n",
		"server/local/source-graph/lock.yml": "- path: connect\n  ref: 1111\n",
		"server/sidecart3/doc.go":            "package sidecart3\n",
		"bin/fakego":                         t3ScriptFakeGo,
		// every store's health answers but the 4-host layouts'
		"bin/curl": "#!/usr/bin/env bash\ncase \"$*\" in *:52101/*) exit 7 ;; esac\nexit 0\n",
	} {
		path := filepath.Join(self.root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return self
}

// Runs the script and gives its status, what it printed and the calls the stand-in took.
func (self *t3ScriptFixture) run(environ []string, args ...string) (int, string, []string) {
	self.t.Helper()
	calls := filepath.Join(self.root, "calls")
	if err := os.WriteFile(calls, nil, 0o600); err != nil {
		self.t.Fatal(err)
	}
	command := exec.CommandContext(self.t.Context(), "bash", append([]string{filepath.Join(self.root, "server", "sidecar-t3.sh")}, args...)...)
	command.Env = append([]string{
		"PATH=" + filepath.Join(self.root, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + self.root,
		"GO=fakego",
		"SIDECAR_LB_NGINX=true",
		"SIDECAR_T3_STATE_DIR=" + filepath.Join(self.root, "state"),
		"FAKE_CALLS=" + calls,
	}, environ...)
	output, err := command.CombinedOutput()
	status := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		status = exitErr.ExitCode()
	} else if err != nil {
		self.t.Fatal(err)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		self.t.Fatal(err)
	}
	return status, string(output), strings.Split(strings.TrimSpace(string(data)), "\n")
}

// How many calls hold every one of texts.
func countT3ScriptCalls(calls []string, texts ...string) int {
	count := 0
	for _, call := range calls {
		holds := true
		for _, text := range texts {
			holds = holds && strings.Contains(call, text)
		}
		if holds {
			count += 1
		}
	}
	return count
}

func requireT3ScriptOutput(t *testing.T, output string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(output, want) {
			t.Errorf("the run did not say %q:\n%s", want, output)
		}
	}
}

// A failed step ends the run with its status. With KEEP_GOING=1 every other step runs too, and the run still ends with
// the first failure's status and names it.
func TestT3ScriptFailsWithItsFirstFailure(t *testing.T) {
	fixture := newT3ScriptFixture(t)
	status, output, calls := fixture.run([]string{"FAKE_FAIL=TestRedisConformsOnTheTestStore"}, "nightly")
	if status != 3 || countT3ScriptCalls(calls) != 2 {
		t.Errorf("status %d after %d calls, want 3 after 2: %s", status, len(calls), output)
	}
	requireT3ScriptOutput(t, output, "./sidecarhost -tags", "failed with status 3; nothing is retried, so the run fails")

	status, output, calls = fixture.run([]string{"KEEP_GOING=1", "FAKE_FAIL=TestRedisConformsOnTheTestStore|nightly-clauses"}, "nightly")
	if status != 3 {
		t.Errorf("status %d, want the first failure's 3: %s", status, output)
	}
	for _, step := range []string{"TestFs38OnT3", "-run ^TestT3Rows$", "nightly-clauses", "TestEvsDropReindexOnTheLocalStack", "^TestScenario", "TestT3PostgresRestartMidRequest"} {
		if countT3ScriptCalls(calls, step) != 1 {
			t.Errorf("%s ran %d times past the failure", step, countT3ScriptCalls(calls, step))
		}
	}
	requireT3ScriptOutput(t, output, "phase suites: failed", "phase rows: ok", "phase clauses: failed", "phase scenarios: ok", "phase card_commits: passed what ran, and not all of it did", "cadence nightly: failed: ./sidecarhost -tags", "; sidecar-gate nightly-clauses;")
	// the cadence's own line: a phase that found no layouts does say that it passed what ran
	if strings.Contains(output, "every phase ok") || strings.Contains(output, "cadence nightly: passed") {
		t.Errorf("a failed run says it passed: %s", output)
	}
}

// A last phase ends the run after it, the ones it leaves out are named, and one that comes before the first is refused.
// sidecart3's TestSidecarT3GoesOnFromAPhase holds the first phase.
func TestT3ScriptEndsAtItsLastPhase(t *testing.T) {
	fixture := newT3ScriptFixture(t)
	status, output, calls := fixture.run(nil, "nightly", "rows", "clauses")
	if status != 0 || len(calls) != 3 || countT3ScriptCalls(calls[2:], "nightly-clauses") != 1 {
		t.Errorf("status %d, calls %q: %s", status, calls, output)
	}
	requireT3ScriptOutput(t, output, "passed what ran; not run: suites, since this run began at rows; packages, since this run ended at clauses; scenarios, since this run ended at clauses", "site_loss, since this run ended at clauses")
	for _, args := range [][]string{{"nightly", "clauses", "rows"}, {"nightly", "rows", "clause"}, {"nightly", "rows", "clauses", "scenarios"}} {
		if status, output, calls := fixture.run(nil, args...); status != 64 || countT3ScriptCalls(calls, "test") != 0 {
			t.Errorf("%q: status %d, calls %q: %s", args, status, calls, output)
		}
	}
}

// A test that skipped itself in a step that passed is named as not run, with its reason, and a block's own lines stay
// in the step's log.
func TestT3ScriptNamesWhatSkipped(t *testing.T) {
	_, output, _ := newT3ScriptFixture(t).run(nil, "nightly", "suites", "suites")
	requireT3ScriptOutput(t, output, "not run, which is no pass: ./cli/dns TestDnsConformanceDelvValidatesAgainstTheKsk: no delv here", "passed what ran; not run: ./cli/dns TestDnsConformanceDelv")
	if strings.Contains(output, "a block's own line") {
		t.Errorf("a block's own line was printed: %s", output)
	}
}

// The rows and the clauses in parts: each part runs once, a failed one hides none of the others and fails the run, and
// PARTS_RESUME=1 runs the ones that did not pass and no other.
func TestT3ScriptRunsEachPartOnce(t *testing.T) {
	fixture := newT3ScriptFixture(t)
	environ := []string{"ROWS_PARTS=5", "ROWS_JOBS=3", "CLAUSES_PARTS=4", "CLAUSES_JOBS=2", "KEEP_GOING=1"}
	status, output, calls := fixture.run(append(environ, "FAKE_FAIL=TestT3Rows.* part=2/5|nightly-clauses part=3/4"), "nightly", "rows", "clauses")
	if status != 1 {
		t.Errorf("status %d with two failed parts: %s", status, output)
	}
	for _, part := range []string{"1/5", "2/5", "3/5", "4/5", "5/5"} {
		if count := countT3ScriptCalls(calls, "sidecart3.test", "part="+part); count != 1 {
			t.Errorf("rows %s ran %d times: %q", part, count, calls)
		}
	}
	for _, part := range []string{"1/4", "2/4", "3/4", "4/4"} {
		if count := countT3ScriptCalls(calls, "nightly-clauses", "part="+part); count != 1 {
			t.Errorf("clauses %s ran %d times: %q", part, count, calls)
		}
	}
	requireT3ScriptOutput(t, output, "rows 2/5 failed with status 1", "clauses 3/4 failed with status 1", "FS-0 on T3: part 5/5")

	status, output, calls = fixture.run(append(environ, "PARTS_RESUME=1"), "nightly", "rows", "clauses")
	if status != 0 || countT3ScriptCalls(calls, "-test.run") != 1 || countT3ScriptCalls(calls, "part=2/5") != 1 ||
		countT3ScriptCalls(calls, "nightly-clauses") != 1 || countT3ScriptCalls(calls, "part=3/4") != 1 {
		t.Errorf("status %d, the resumed run's calls %q: %s", status, calls, output)
	}
	requireT3ScriptOutput(t, output, "rows 1/5 passed before on this build, so it is left out")
}

// suites runs the rows and clauses while connect's pin differs from the one they last passed whole at, by either
// cadence. A failure or one part alone keeps no pin.
func TestT3ScriptKeepsThePinItsRowsPassedAt(t *testing.T) {
	fixture := newT3ScriptFixture(t)
	for _, run := range []struct {
		environ []string
		args    []string
		// whether the rows run, then the clauses
		rows, clauses int
	}{
		{environ: []string{"SIDECAR_T3_ROWS_PART=1/2"}, args: []string{"nightly", "rows", "rows"}, rows: 1},
		{environ: []string{"KEEP_GOING=1", "FAKE_FAIL=nightly-clauses"}, args: []string{"suites"}, rows: 1, clauses: 1},
		{args: []string{"nightly", "clauses", "clauses"}, clauses: 1},
		{args: []string{"suites"}},
	} {
		_, output, calls := fixture.run(run.environ, run.args...)
		if rows, clauses := countT3ScriptCalls(calls, "-run ^TestT3Rows$ ./sidecart3"), countT3ScriptCalls(calls, "nightly-clauses"); rows != run.rows || clauses != run.clauses {
			t.Errorf("%q %q ran the rows %d times and the clauses %d, want %d and %d: %s", run.environ, run.args, rows, clauses, run.rows, run.clauses, output)
		}
	}
	lock := filepath.Join(fixture.root, "server", "local", "source-graph", "lock.yml")
	if err := os.WriteFile(lock, []byte("- path: connect\n  ref: 2222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, output, calls := fixture.run(nil, "suites"); countT3ScriptCalls(calls, "-run ^TestT3Rows$ ./sidecart3") != 1 || countT3ScriptCalls(calls, "nightly-clauses") != 1 {
		t.Errorf("a moved pin ran no rows: %s", output)
	}
}
