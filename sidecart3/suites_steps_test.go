//go:build sidecar_testhooks

// Whether sidecar-t3.sh runs every test that only T3's tags build. It reads server's sources, the script and the
// registries, and no store, so it runs with every unit run under sidecar_testhooks, which some rows need to register.

package sidecart3

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/fault"
)

// The tags no unit run builds with: the stores, the layouts, the disruptions, the leaks and the ledger's recovery.
func t3StepTags() []string {
	return []string{"sidecar_localstack", "sidecar_disruption", "sidecar_leaktest", "sidecar_filecluster_t3", "sidecar_ledger_diagnostics"}
}

// The two tags that no unit run builds with together: test.sh takes the pending groups without the hooks, and the unit
// run the hooks without the groups. sidecar-t3.sh builds every step with both.
func t3StepPair() []string {
	return []string{"sidecar_pending", "sidecar_testhooks"}
}

// One go_t3 line of sidecar-t3.sh.
type t3Step struct {
	// from server's root, "." or "./model"
	packagePath string
	tags        []string
	run         *regexp.Regexp
	// nil where the step skips none
	skip *regexp.Regexp
}

// Whether the step builds a file under expr and runs its test name.
func (self *t3Step) runs(packagePath string, expr constraint.Expr, name string) bool {
	return self.packagePath == packagePath && t3Builds(expr, self.tags) && self.run.MatchString(name) &&
		(self.skip == nil || !self.skip.MatchString(name))
}

// The script's steps. A go_t3 line this cannot read is an error, so none is left out unseen.
func t3Steps(script string) ([]*t3Step, error) {
	common := regexp.MustCompile(`(?m)^tags=(\S+)$`).FindStringSubmatch(script)
	if common == nil {
		return nil, fmt.Errorf("sidecar-t3.sh sets no tags")
	}
	call := regexp.MustCompile(`\bgo_t3 (\.\S*) .*-tags "([^"]+)" -run '([^']+)'(?: -skip '([^']+)')?$`)
	steps := []*t3Step{}
	for _, line := range strings.Split(script, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") || !strings.Contains(line, "go_t3 ") {
			continue
		}
		match := call.FindStringSubmatch(line)
		if match == nil {
			return nil, fmt.Errorf("sidecar-t3.sh has a step of another form: %s", line)
		}
		step := &t3Step{packagePath: match[1], tags: strings.Split(strings.ReplaceAll(match[2], "$tags", common[1]), ",")}
		var err error
		if step.run, err = regexp.Compile(match[3]); err != nil {
			return nil, err
		}
		if match[4] != "" {
			if step.skip, err = regexp.Compile(match[4]); err != nil {
				return nil, err
			}
		}
		steps = append(steps, step)
	}
	return steps, nil
}

func t3Builds(expr constraint.Expr, tags []string) bool {
	return expr.Eval(func(tag string) bool {
		return slices.Contains(tags, tag) || tag == runtime.GOOS || tag == runtime.GOARCH || tag == "unix" && runtime.GOOS != "windows"
	})
}

// The build line of a source file, nil when it has none.
func t3BuildLine(text string) (constraint.Expr, error) {
	for _, line := range strings.Split(text, "\n") {
		if constraint.IsGoBuild(line) {
			return constraint.Parse(line)
		}
		if strings.HasPrefix(line, "package ") {
			break
		}
	}
	return nil, nil
}

// Whether expr holds only with one of T3's tags, or only with both of the pair.
func t3NeedsStepTag(expr constraint.Expr) bool {
	// a tag it holds without is not one it needs, so a negated one is left out
	named := []string{}
	var visit func(expr constraint.Expr)
	visit = func(expr constraint.Expr) {
		switch expr := expr.(type) {
		case *constraint.AndExpr:
			visit(expr.X)
			visit(expr.Y)
		case *constraint.OrExpr:
			visit(expr.X)
			visit(expr.Y)
		case *constraint.TagExpr:
			if strings.HasPrefix(expr.Tag, "sidecar_") {
				named = append(named, expr.Tag)
			}
		}
	}
	visit(expr)
	if !t3Builds(expr, named) {
		return false
	}
	buildsWithout := func(left ...string) bool {
		return t3Builds(expr, slices.DeleteFunc(slices.Clone(named), func(tag string) bool { return slices.Contains(left, tag) }))
	}
	return !buildsWithout(t3StepTags()...) ||
		!slices.ContainsFunc(t3StepPair(), func(tag string) bool { return buildsWithout(tag) })
}

// The row and case of a test that is one RunRow with no settings of its own and nothing else, which TestT3Rows and
// server/controller's cases run the same way (sidecar-t3.sh's rows), or false.
func t3RowOfTest(function *ast.FuncDecl) (string, string, bool) {
	// the one call of a body, nil for any other body
	only := func(body *ast.BlockStmt) *ast.CallExpr {
		if body == nil || len(body.List) != 1 {
			return nil
		}
		statement, ok := body.List[0].(*ast.ExprStmt)
		if !ok {
			return nil
		}
		call, _ := statement.X.(*ast.CallExpr)
		return call
	}
	env := only(function.Body)
	if env == nil || len(env.Args) != 2 {
		return "", "", false
	}
	inner, ok := env.Args[1].(*ast.FuncLit)
	if !ok {
		return "", "", false
	}
	call := only(inner.Body)
	if call == nil || len(call.Args) != 4 {
		return "", "", false
	}
	called := ""
	switch callee := call.Fun.(type) {
	case *ast.Ident:
		called = callee.Name
	case *ast.SelectorExpr:
		called = callee.Sel.Name
	}
	settings, ok := call.Args[3].(*ast.Ident)
	if called != "RunRow" || !ok || settings.Name != "nil" {
		return "", "", false
	}
	texts := []string{}
	for _, arg := range call.Args[1:3] {
		literal, ok := arg.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return "", "", false
		}
		text, err := strconv.Unquote(literal.Value)
		if err != nil {
			return "", "", false
		}
		texts = append(texts, text)
	}
	return texts[0], texts[1], true
}

// The tests under root that only T3's tags, or the pair, build and that nothing in script runs, as "./model TestX", with how many
// such tests there are. Not counted: sidecare2e's, which its own schedule runs (scheduled-tests.txt), and the
// HelperProcess tests, which a test's own binary runs as its git hook, remote helper or lfs agent.
func t3TestsInNoStep(root string, script string) ([]string, int, error) {
	steps, err := t3Steps(script)
	if err != nil {
		return nil, 0, err
	}
	clauseTests := map[string]bool{}
	if strings.Contains(script, "nightly-clauses)") {
		for _, clause := range fault.RegisteredClauses() {
			for _, test := range fault.GateClauseTests(clause) {
				for _, name := range test.Names {
					clauseTests[test.Repo+" "+test.Package+" "+name] = true
				}
			}
		}
	}
	testName := regexp.MustCompile(`^Test([^a-z]|$)`)
	missing := []string{}
	count := 0
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root && strings.HasPrefix(entry.Name(), ".") || path == filepath.Join(root, "sidecare2e") {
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
		expr, err := t3BuildLine(string(text))
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if expr == nil || !t3NeedsStepTag(expr) {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, text, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		directory, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		packagePath := "."
		if directory != "." {
			packagePath = "./" + filepath.ToSlash(directory)
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Recv != nil || !testName.MatchString(function.Name.Name) ||
				function.Name.Name == "TestMain" || strings.HasSuffix(function.Name.Name, "HelperProcess") {
				continue
			}
			count += 1
			name := function.Name.Name
			if clauseTests["server "+packagePath+" "+name] {
				continue
			}
			if row, caseName, ok := t3RowOfTest(function); ok && fault.Lookup(row, caseName, fault.TierT3) != nil {
				continue
			}
			if !slices.ContainsFunc(steps, func(step *t3Step) bool { return step.runs(packagePath, expr, name) }) {
				missing = append(missing, packagePath+" "+name)
			}
		}
		return nil
	})
	return missing, count, err
}

// sidecar-t3.sh runs every test of server's that only T3's tags, or the pair, build: in a step of its own, as a registered clause's
// test or as the run of one row, which the rows are. Without its packages phase the check names that phase's tests, one
// of each package here, and none that another phase runs.
func TestSidecarT3RunsEveryLocalStackTest(t *testing.T) {
	data, err := os.ReadFile("../sidecar-t3.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	missing, count, err := t3TestsInNoStep("..", script)
	if err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		t.Fatal("no test of server's needs one of T3's tags")
	}
	for _, name := range missing {
		t.Errorf("sidecar-t3.sh does not run %s, and it is no registered clause's test and no row's run alone", name)
	}

	begin := strings.Index(script, "\npackages() {\n")
	if begin < 0 {
		t.Fatal("sidecar-t3.sh has no packages phase")
	}
	length := strings.Index(script[begin:], "\n}\n")
	if length < 0 {
		t.Fatal("sidecar-t3.sh's packages phase has no end")
	}
	without, _, err := t3TestsInNoStep("..", script[:begin]+script[begin+length:])
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"./computet3 TestSearchBookingRecoversAfterCommitWithRetainedRedisOnT3",
		"./tlsedgehost TestT3HostChargeGrantFollowsTheVisitorAndRevokes",
		". TestSiteCloseWithRestrictedUsersAcrossMetadataClusters",
		"./model TestConfigLogAdoptKillThenRetryOnMinio",
		"./gkm TestFsKeysT3AClaimAtAStaleTipIsRefused",
		"./api TestAdmissionSignersOnT3",
		"./evshost TestFs73OnT3",
		"./sidecarctl TestEvsDropReindexOnTheLocalStack",
		"./smtpedgehost TestScenarioS6ForwardingOnT3",
		"./sidecart3 TestT3WorldEvsBursts",
	} {
		if !slices.Contains(without, name) {
			t.Errorf("without the packages phase the check does not name %s", name)
		}
	}
	// a step's test, a clause's and a row's
	for _, name := range []string{"./gkm TestGkmStoreSuiteOnTheLocalStack", "./evshost TestFs1ConcurrentRetriesOnT3", "./evshost TestFs1OnT3"} {
		if slices.Contains(without, name) {
			t.Errorf("the check names %s, which another phase runs", name)
		}
	}
}

// The tests that plant a leak run in the leak leg's step and in no other: without sidecar_leaktest they skip themselves,
// and the run would name as not run what its leak leg ran, so that no nightly run could end with every phase ok.
func TestSidecarT3RunsTheLeaksUnderTheirTagAlone(t *testing.T) {
	script, err := os.ReadFile("../sidecar-t3.sh")
	if err != nil {
		t.Fatal(err)
	}
	steps, err := t3Steps(string(script))
	if err != nil {
		t.Fatal(err)
	}
	localStack, err := constraint.Parse("//go:build sidecar_localstack")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TestT3EveryStoreClassCatchesItsLeak", "TestT3EveryEdgeClassCatchesItsLeak"} {
		runs := slices.DeleteFunc(slices.Clone(steps), func(step *t3Step) bool { return !step.runs("./sidecart3", localStack, name) })
		if len(runs) != 1 || !slices.Contains(runs[0].tags, "sidecar_leaktest") {
			t.Errorf("%s runs in %d steps, not in the leak leg's alone", name, len(runs))
		}
	}
}
