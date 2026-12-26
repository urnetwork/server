// The settlement v2 shadow close and break-glass epoch step parse with the
// real usage, make the process read only before anything is read, and refuse
// what they cannot attribute.
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"
)

func TestStV2ShadowCloseAndEpochStepParse(t *testing.T) {
	opts, err := docopt.ParseArgs(bringyourctlUsage, []string{"st", "v2-shadow-close"}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if selected, _ := opts.Bool("v2-shadow-close"); !selected {
		t.Fatalf("st v2-shadow-close parsed as %v", opts)
	}
	options := stV2ShadowOptions(opts)
	if options.Epoch != 0 || options.Block != 0 || options.FundingRao != nil || options.Budget != stV2ShadowDefaultBudget {
		t.Fatalf("defaults %+v", options)
	}

	opts, err = docopt.ParseArgs(bringyourctlUsage, []string{"st", "v2-shadow-close", "--epoch=10", "--block=9730000", "--funding_rao=1511727638541", "--budget=60m",
		"--max_time=90m", "--statement_timeout=2m", "--out=/tmp/shadow.json"}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	options = stV2ShadowOptions(opts)
	if options.Epoch != 10 || options.Block != 9730000 || options.FundingRao == nil || options.FundingRao.Dec() != "1511727638541" || options.Budget != time.Hour {
		t.Fatalf("options %+v", options)
	}
	if got := stV2DurationOption(opts, "--max_time", 0); got != 90*time.Minute {
		t.Fatalf("--max_time %s", got)
	}
	if got := stV2DurationOption(opts, "--statement_timeout", 0); got != 2*time.Minute {
		t.Fatalf("--statement_timeout %s", got)
	}
	if out, _ := opts.String("--out"); out != "/tmp/shadow.json" {
		t.Fatalf("--out %q", out)
	}

	opts, err = docopt.ParseArgs(bringyourctlUsage, []string{"st", "v2-epoch-step", "--epoch=10", "--by=owner", "--max_time=80m"}, "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if selected, _ := opts.Bool("v2-epoch-step"); !selected {
		t.Fatalf("st v2-epoch-step parsed as %v", opts)
	}
	if shadow, _ := opts.Bool("v2-shadow-close"); shadow {
		t.Fatal("st v2-epoch-step also selected the shadow close")
	}
	quiet := &docopt.Parser{HelpHandler: docopt.NoHelpHandler}
	if _, err := quiet.ParseArgs(bringyourctlUsage, []string{"st", "v2-epoch-step", "--epoch=10"}, "synthetic"); err == nil {
		t.Fatal("st v2-epoch-step parsed without --by")
	}

	for _, bad := range []docopt.Opts{{"--funding_rao": "1e6"}, {"--block": "-1"}, {"--epoch": "ten"}, {"--budget": "an hour"}} {
		reason := ""
		func() {
			defer func() { reason = fmt.Sprint(recover()) }()
			stV2ShadowOptions(bad)
		}()
		if !strings.HasPrefix(reason, "bad --") {
			t.Fatalf("options %v: %s", bad, reason)
		}
	}
}

// The break-glass step names who runs it before anything else.
func TestStV2EpochStepRefusesWithoutAnOperator(t *testing.T) {
	reason := ""
	func() {
		defer func() { reason = fmt.Sprint(recover()) }()
		stV2EpochStep(docopt.Opts{"--epoch": "10", "--by": ""})
	}()
	if reason != "--by must name the operator who runs the step" {
		t.Fatalf("an unnamed step: %s", reason)
	}
}

// The shadow close makes the process read only, with bounded sessions and a
// read-only ledger object store, as its first statement, before it parses an
// option or reads anything; and that is what stV2ShadowReadOnly does, read
// only on PostgreSQL first.
func TestStV2ShadowCloseIsReadOnlyFirst(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "st_ledger_v2_shadow.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	bodies := map[string]*ast.BlockStmt{}
	for _, decl := range file.Decls {
		if function, ok := decl.(*ast.FuncDecl); ok {
			bodies[function.Name.Name] = function.Body
		}
	}
	call := func(statement ast.Stmt) string {
		expression, ok := statement.(*ast.ExprStmt)
		if !ok {
			return ""
		}
		called, ok := expression.X.(*ast.CallExpr)
		if !ok {
			return ""
		}
		switch function := called.Fun.(type) {
		case *ast.Ident:
			return function.Name
		case *ast.SelectorExpr:
			if pkg, ok := function.X.(*ast.Ident); ok {
				return pkg.Name + "." + function.Sel.Name
			}
		}
		return ""
	}
	if first := call(bodies["stV2ShadowClose"].List[0]); first != "stV2ShadowReadOnly" {
		t.Fatalf("stV2ShadowClose begins with %q", first)
	}
	calls := []string{}
	for _, statement := range bodies["stV2ShadowReadOnly"].List {
		if branch, ok := statement.(*ast.IfStmt); ok {
			// if err := ...; err != nil { panic(err) }
			if assign, ok := branch.Init.(*ast.AssignStmt); ok && len(assign.Rhs) == 1 {
				statement = &ast.ExprStmt{X: assign.Rhs[0]}
			}
		}
		calls = append(calls, call(statement))
	}
	if want := "server.RequirePgReadOnly,server.SetPgReadOnlyBounds,server.SetPgDirectApplicationName,controller.UseStLedgerV2ReadOnlyObjectStore"; strings.Join(calls, ",") != want {
		t.Fatalf("stV2ShadowReadOnly calls %v, want %s", calls, want)
	}
}
