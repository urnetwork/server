package main

// Nightly T3 runs the same named clause tests as the milestone gates. Their packages supply the real
// dependencies, including API and model fixtures that a generic sidecart3 Net cannot supply.

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/sidecar/sidecartest/fault"
)

// Which clauses' tests a run takes, as i/n: every nth from the ith, so n runs with i from 1 to n hold each once, as
// sidecart3's SIDECAR_T3_ROWS_PART takes the rows. Unset takes them all.
const nightlyClausesPartVariable = "SIDECAR_T3_CLAUSES_PART"

// One clause's T3 test.
type nightlyClauseTest struct {
	clause *fault.ClauseRegistration
	test   *fault.GateTest
}

// The T3 tests of clauses that part takes, in the registry's order.
func nightlyClauseTests(clauses []*fault.ClauseRegistration, part string) ([]*nightlyClauseTest, error) {
	tests := []*nightlyClauseTest{}
	for _, clause := range clauses {
		for _, test := range fault.GateClauseTests(clause) {
			if test.Repo == "server" {
				tests = append(tests, &nightlyClauseTest{clause: clause, test: test})
			}
		}
	}
	if part == "" {
		return tests, nil
	}
	indexText, countText, _ := strings.Cut(part, "/")
	index, indexErr := strconv.Atoi(indexText)
	count, countErr := strconv.Atoi(countText)
	if indexErr != nil || countErr != nil || index < 1 || count < index || len(tests) < count {
		return nil, fmt.Errorf("%s=%q is no part i/n of %d clauses", nightlyClausesPartVariable, part, len(tests))
	}
	taken := []*nightlyClauseTest{}
	for i := index - 1; i < len(tests); i += count {
		taken = append(taken, tests[i])
	}
	return taken, nil
}

// Each clause must actually pass, including the Go process. In list mode only its declaration is checked. Every clause
// runs, whichever fails, so that one night names all that failed, and one that did not pass fails the run.
func runNightlyClauses(ctx context.Context, options *gateOptions, clauses []*fault.ClauseRegistration, out io.Writer, progress io.Writer) bool {
	timeout := options.settings.TestTimeout
	if value := gateLookup(options.environ, "TEST_TIMEOUT"); !options.list && value != "" {
		var err error
		timeout, err = time.ParseDuration(value)
		if err != nil || timeout <= 0 {
			fmt.Fprintf(progress, "nightly-clauses: invalid TEST_TIMEOUT %q\n", value)
			return false
		}
	}
	tests, err := nightlyClauseTests(clauses, gateLookup(options.environ, nightlyClausesPartVariable))
	if err != nil {
		fmt.Fprintf(progress, "nightly-clauses: %v\n", err)
		return false
	}
	if len(tests) == 0 {
		fmt.Fprintln(progress, "nightly-clauses: no registered T3 clause")
		return false
	}
	report := &gateReport{list: options.list}
	required := gatePass
	if options.list {
		required = gateListed
	}
	failedIds := []string{}
	for _, clauseTest := range tests {
		clause, test := clauseTest.clause, clauseTest.test
		entry := gateTest{Repo: test.Repo, Package: test.Package, Tags: test.Tags, Stores: test.Stores, Names: test.Names, Timeout: gateTimeout(timeout)}
		entry.requireStoreClock = fault.DefaultCatalog().Case(clause.Row, clause.Case).StoreClock
		if !options.list {
			fmt.Fprintf(progress, "nightly-clauses: running %s in %s\n", test.Names[0], test.Package)
		}
		startTime := time.Now()
		outcome, details := runGateTest(ctx, options, report, entry)
		fmt.Fprintf(out, "%s: %s\n", clause.Id(), outcome)
		for _, detail := range details {
			fmt.Fprintln(out, detail)
		}
		if !options.list {
			fmt.Fprintf(progress, "nightly-clauses: %s took %s\n", test.Names[0], time.Since(startTime).Round(time.Second))
		}
		if outcome != required {
			failedIds = append(failedIds, clause.Id())
		}
	}
	if 0 < len(failedIds) {
		fmt.Fprintf(progress, "nightly-clauses: %d of %d did not pass: %s\n", len(failedIds), len(tests), strings.Join(failedIds, "; "))
		return false
	}
	return true
}
