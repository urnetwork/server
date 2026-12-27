package sidecart3

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// D-TEST-2 on T3: every store fake sidecartest ships is held to its real store here, by a test of
// server's that runs its suite, or waits, reported missing, on the task whose store has not landed.
func TestEveryStoreSuiteRunsOnT3(t *testing.T) {
	RunSuites(t, Suites(), "..")
}

// RunSuites' check bites: a store fake no suite runs on fails it, and so do a suite with no T3 entry, an
// entry naming no test or a test that does not call its suite, and an entry saying two ways it runs.
func TestSuiteProblemsFailAFakeWithNoSuite(t *testing.T) {
	storeSuites := []*sidecartest.StoreSuite{
		{Name: "redissuite.Run", Fakes: []string{"FakeRedis"}},
		{Name: "RunSocketStoreSuite", Fakes: []string{"FakeSocketStore"}},
		{Name: "RunDnsStoreSuite", Fakes: []string{"FakeDnsStore"}},
	}
	storeFakes := []string{"FakeRedis", "FakeSocketStore", "FakeDnsStore", "FakeNewStore"}
	suites := []*Suite{
		{Name: "redissuite.Run", Package: "sidecarhost", Test: "TestRedisConformsOnTheTestStore"},
		{Name: "RunSocketStoreSuite", Package: "model", Test: "TestSocketStorePickIsOneScript"},
		{Name: "RunCertsStoreSuite", WaitsOn: "TLS-M5-16", Package: "model", Test: "TestNothing"},
	}
	problems := SuiteProblems(storeSuites, storeFakes, suites, "..")
	for _, want := range []string{
		"FakeNewStore stands for a store and no suite holds it to the real one (D-TEST-2)",
		"RunDnsStoreSuite runs on no real store at T3 and waits on no task (D-TEST-2)",
		"RunCertsStoreSuite is no suite sidecartest lists",
		"RunCertsStoreSuite says 2 ways it runs, not one",
		"TestSocketStorePickIsOneScript does not call sidecartest.RunSocketStoreSuite",
	} {
		if !slices.ContainsFunc(problems, func(problem string) bool { return strings.Contains(problem, want) }) {
			t.Errorf("no problem says %q: %q", want, problems)
		}
	}
	if problems := SuiteProblems(storeSuites[:1], storeFakes[:1], suites[:1], ".."); len(problems) != 0 {
		t.Errorf("a whole list has problems: %q", problems)
	}
	missing := SuiteProblems(storeSuites[:1], storeFakes[:1], []*Suite{{Name: "redissuite.Run", Package: "sidecarhost", Test: "TestNoSuchTest"}}, "..")
	if len(missing) != 1 || !strings.Contains(missing[0], "no test TestNoSuchTest in") {
		t.Errorf("a test that is not there: %q", missing)
	}
}

// sidecar-t3.sh's suites cadence runs each test Suites names, in its package, so no suite is listed as
// running on T3 while nothing runs it.
func TestSidecarT3RunsEverySuiteTest(t *testing.T) {
	script, err := os.ReadFile("../sidecar-t3.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, suite := range Suites() {
		if suite.Test == "" {
			continue
		}
		if !strings.Contains(string(script), suite.Test) {
			t.Errorf("sidecar-t3.sh does not run %s", suite)
		}
		pattern := "./" + suite.Package
		if suite.Package == "." {
			pattern = "go_t3 . "
		}
		if !strings.Contains(string(script), pattern) {
			t.Errorf("sidecar-t3.sh runs nothing in %s for %s", suite.Package, suite)
		}
	}
	// R-TEST-9: a failed attempt fails the run, and server's TestEnv reruns none
	if !strings.Contains(string(script), "export WARP_TEST_ENV_FAIL_FAST=1") {
		t.Error("sidecar-t3.sh leaves TestEnv's reruns on")
	}
	if !strings.Contains(string(script), "sidecar_testhooks,sidecar_pending") {
		t.Error("sidecar-t3.sh does not build with sidecar_testhooks and sidecar_pending")
	}
}

// No whole-suite script builds with sidecar_disruption or sidecar_filecluster_t3, so sidecar-t3.sh names each test of
// server's that needs one of them on a line that runs its package: one it leaves out is run by nothing.
func TestSidecarT3RunsEveryDisruptionAndLayoutTest(t *testing.T) {
	script, err := os.ReadFile("../sidecar-t3.sh")
	if err != nil {
		t.Fatal(err)
	}
	constraint := regexp.MustCompile(`(?m)^//go:build .*\b(sidecar_disruption|sidecar_filecluster_t3)\b`)
	declaration := regexp.MustCompile(`(?m)^func (Test\w+)\(`)
	testCount := 0
	err = filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != ".." && strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		text, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !constraint.Match(text) {
			return nil
		}
		directory, err := filepath.Rel("..", filepath.Dir(path))
		if err != nil {
			return err
		}
		runs := "go_t3 . "
		if directory != "." {
			runs = "go_t3 ./" + filepath.ToSlash(directory) + " "
		}
		for _, match := range declaration.FindAllStringSubmatch(string(text), -1) {
			testCount += 1
			name := regexp.MustCompile(`\b` + match[1] + `\b`)
			if !slices.ContainsFunc(strings.Split(string(script), "\n"), func(line string) bool {
				return strings.Contains(line, runs) && name.MatchString(line)
			}) {
				t.Errorf("sidecar-t3.sh does not run %s of %s", match[1], path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if testCount == 0 {
		t.Fatal("no test of server's builds with sidecar_disruption or sidecar_filecluster_t3")
	}
}

// nightly runs its phases in order, the storage losses last; nightly <phase> goes on from that phase, names the ones
// before it as not run and never says that every phase passed; and a phase it does not have runs nothing. The script
// runs here beside a go that writes down its arguments, stores that answer and a test-env.sh that attests nothing.
func TestSidecarT3GoesOnFromAPhase(t *testing.T) {
	directory := t.TempDir()
	script, err := os.ReadFile("../sidecar-t3.sh")
	if err != nil {
		t.Fatal(err)
	}
	callsPath := filepath.Join(directory, "calls")
	for name, text := range map[string]string{
		"sidecar-t3.sh": string(script),
		"test-env.sh":   "",
		"go":            "#!/bin/sh\nprintf '%s\\n' \"$*\" >>\"$T3_CALLS\"\n",
		"curl":          "#!/bin/sh\nexit 0\n",
		"nginx":         "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (calls string, output string, status int) {
		if err := os.WriteFile(callsPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(t.Context(), "bash", append([]string{filepath.Join(directory, "sidecar-t3.sh")}, args...)...)
		command.Env = append(os.Environ(), "T3_CALLS="+callsPath, "GO="+filepath.Join(directory, "go"),
			"PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"), "SIDECAR_LB_NGINX=")
		said, err := command.CombinedOutput()
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			t.Fatal(err)
		}
		text, err := os.ReadFile(callsPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(text), string(said), command.ProcessState.ExitCode()
	}

	// one test of each phase, in their order
	marks := []string{"TestEveryStoreSuiteRunsOnT3", "nightly-clauses", "TestFsKeysT3", "^TestScenario", "TestFs86CardCommitsAtTheTeamLimitOnTheLayouts",
		"TestT3AHostReturningHeals", "TestT3RedisRestartHealsByTheNextHeartbeat", "TestFileClusterSuitePassesOnT3", "TestFileClusterReseedStorageLossesOnT3"}
	inOrder := func(calls string, marks []string) {
		t.Helper()
		at := 0
		for _, mark := range marks {
			index := strings.Index(calls[at:], mark)
			if index < 0 {
				t.Fatalf("%s does not run in its place:\n%s", mark, calls)
			}
			at += index
		}
	}
	calls, output, status := run("nightly")
	if status != 0 || !strings.Contains(output, "cadence nightly: every phase ok") {
		t.Fatalf("nightly ended %d:\n%s", status, output)
	}
	inOrder(calls, marks)

	calls, output, status = run("nightly", "disruptions")
	if status != 0 || strings.Contains(output, "every phase ok") ||
		!strings.Contains(output, "not run: suites, since this run began at disruptions; rows, ") || !strings.Contains(output, "; cluster_faults, ") {
		t.Fatalf("nightly from disruptions ended %d:\n%s", status, output)
	}
	inOrder(calls, marks[6:])
	for _, mark := range marks[:6] {
		if strings.Contains(calls, mark) {
			t.Errorf("nightly from disruptions ran %s", mark)
		}
	}

	for _, args := range [][]string{{"nightly", "disruption"}, {"nightly", "suites rows"}, {"suites", "rows"}, {}} {
		if calls, output, status := run(args...); status != 64 || calls != "" {
			t.Errorf("%q ended %d after %q:\n%s", args, status, calls, output)
		}
	}
}

// With WARP_TEST_ENV_FAIL_FAST=1, as sidecar-t3.sh sets it, a failed TestEnv attempt is not retried.
func TestFailFastLeavesNoRerun(t *testing.T) {
	t.Setenv("WARP_TEST_ENV_FAIL_FAST", "1")
	if rerunCount := server.DefaultTestEnv().RerunCount; rerunCount != 0 {
		t.Errorf("TestEnv reruns a failed attempt %d times", rerunCount)
	}
}

// Each tag a call names moves to a tag of the run's own on the master, keys sharing a tag still share
// one, and an untagged key stays untagged, so the cluster refuses what the engine's keys would make it.
func TestCrossslotKeysSpreadOverTheMasters(t *testing.T) {
	masters := []*CrossslotMaster{
		{SlotRanges: [][2]int{{0, 5460}}},
		{SlotRanges: [][2]int{{5461, 10922}}},
		{SlotRanges: [][2]int{{10923, 16383}}},
	}
	keys := []string{"{scp_a}ver", "{scp_a}n", "{scp_b}ver", "plain"}
	for index, master := range masters {
		spread := CrossslotKeys(keys, master, "lint")
		if len(spread) != len(keys) {
			t.Fatalf("spread %q", spread)
		}
		if sidecar.RedisHashTag(spread[0]) != sidecar.RedisHashTag(spread[1]) {
			t.Errorf("master %d: keys that shared a tag part: %q", index, spread)
		}
		if sidecar.RedisHashTag(spread[0]) == sidecar.RedisHashTag(spread[2]) {
			t.Errorf("master %d: keys of two tags share one: %q", index, spread)
		}
		for _, key := range spread[:3] {
			if !master.holds(sidecartest.RedisClusterSlot(key)) {
				t.Errorf("master %d does not hold %q", index, key)
			}
		}
		if spread[3] != "lint:plain" || strings.Contains(spread[3], "{") {
			t.Errorf("an untagged key became %q", spread[3])
		}
		if sidecar.RedisKeysShareTag(spread[:2]) != true || sidecar.RedisKeysShareTag(spread[1:3]) != false {
			t.Errorf("master %d: the tag rule reads otherwise after the spread: %q", index, spread)
		}
	}
}

// Calls of each shape are kept once: the first script of a name, the first mget or del of a key count,
// and nothing of one key.
func TestCrossslotCallsKeepEachShapeOnce(t *testing.T) {
	calls := NewCrossslotCalls()
	script := &sidecar.RedisScript{Name: "toy", Source: "return 1"}
	calls.addScript(script, []string{"{a}x"}, []string{"1"})
	calls.addScript(script, []string{"{b}x"}, []string{"2"})
	calls.addKeys("mget", []string{"{a}x", "{a}y"})
	calls.addKeys("mget", []string{"{b}x", "{b}y"})
	calls.addKeys("mget", []string{"{a}x", "{a}y", "{a}z"})
	calls.addKeys("del", []string{"{a}x"})
	ops := []string{}
	for _, call := range calls.Calls() {
		ops = append(ops, call.Op+":"+strings.Join(call.Keys, ","))
	}
	want := []string{"script:toy:{a}x", "mget:{a}x,{a}y", "mget:{a}x,{a}y,{a}z"}
	if !slices.Equal(ops, want) {
		t.Errorf("kept %q, want %q", ops, want)
	}
}

// On the one Redis node test-env.sh attests, the runtime lint refuses to run rather than pass: one node
// accepts what 3 masters refuse (QD-028).
func TestRunCrossslotRefusesOneNode(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(tb testing.TB) {
		calls := NewCrossslotCalls()
		calls.addKeys("mget", []string{"{a}x", "{a}y"})
		recorder := record(t, func(tb testing.TB) {
			RunCrossslot(tb, calls, "refusal")
		})
		if !recorder.fatal || !strings.Contains(recorder.text(), "QD-028") {
			t.Errorf("the lint ran on one node: %s", recorder.text())
		}
	})
}

// The dial guard stays on under T3: a dial to an address test-env.sh did not attest is refused before
// any socket opens.
func TestADialOutsideTheAttestedListIsRefused(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(tb testing.TB) {
		conn, err := server.Testing_DialTestEnv(t.Context(), "redis", "tcp", "127.0.0.1:59999")
		if err == nil {
			conn.Close()
			t.Fatal("a dial outside the attested list went through")
		}
		if err := server.RequireAttestedLocalEndpoints(t.Context()); err != nil {
			t.Errorf("the attested endpoints are not in force: %v", err)
		}
	})
}
