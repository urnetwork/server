package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// How a main whose logs are shipped installs the services' scrubber.
type mainScrubInstall struct {
	// ScrubCommandLogs, or ScrubCommandStderr for a command whose stdout is a
	// data channel. Empty for cli/monitor, which passes SuperviseProcessLogs
	// to runMonitorProcess, whose first statement calls it.
	call string
	// the statements main runs before the call, none of which logs
	leading int
}

// The mains that install the scrubber, by directory. The services, and the
// commands that run beside them as units, whose journals are shipped.
func scrubbingMains() map[string]mainScrubInstall {
	return map[string]mainScrubInstall{
		"cli/all":                        {call: "ScrubCommandLogs"},
		"cli/api":                        {call: "ScrubCommandLogs"},
		"cli/competitionprepare":         {call: "ScrubCommandStderr"},
		"cli/competitionqualify":         {call: "ScrubCommandStderr"},
		"cli/competitionworker":          {call: "ScrubCommandLogs"},
		"cli/compute":                    {call: "ScrubCommandLogs"},
		"cli/connect":                    {call: "ScrubCommandLogs"},
		"cli/dns":                        {call: "ScrubCommandLogs"},
		"cli/dnssigner":                  {call: "ScrubCommandLogs"},
		"cli/evs":                        {call: "ScrubCommandLogs"},
		"cli/gkm":                        {call: "ScrubCommandLogs"},
		"cli/mxedge":                     {call: "ScrubCommandLogs"},
		"cli/searchsigner":               {call: "ScrubCommandLogs"},
		"cli/smtpedge":                   {call: "ScrubCommandLogs"},
		"cli/sockets":                    {call: "ScrubCommandLogs"},
		"cli/tlsedge":                    {call: "ScrubCommandLogs"},
		"feedbackhost":                   {call: "ScrubCommandLogs"},
		"local/testdns":                  {call: "ScrubCommandLogs"},
		"cli/gossip":                     {call: "ScrubCommandLogs"},
		"cli/mcp":                        {call: "ScrubCommandLogs"},
		"cli/monitor":                    {},
		"cli/proxy":                      {call: "ScrubCommandLogs"},
		"cli/taskworker":                 {call: "ScrubCommandLogs"},
		"qualityprobe/cmd/egress-prober": {call: "ScrubCommandLogs"},
		// the one statement before is a person's own command at their
		// terminal, which ends there: nothing ships its output
		"cli/mailcheck": {call: "ScrubCommandLogs", leading: 1},
		// the one statement before points os.Stderr back at descriptor 2,
		// which the sdk's init points at stdout
		"connect/sim-latency": {call: "ScrubCommandStderr", leading: 1},
	}
}

const (
	mainReasonOperator = "an operator's command, run by hand in a terminal: its output is the operator's working result, often the records it acts on, and nothing ships it"
	mainReasonBuild    = "a build or code generation step, run from a checkout: its output belongs to the build"
	mainReasonHarness  = "a test, benchmark or acceptance harness, run from a checkout or CI"
	mainReasonFixed    = "links no package that logs and writes only its own fixed diagnostics, never an identifier or an address; that fixed output is its contract, which the scrubber's notice when there is no key would break"
	mainReasonImage    = "runs inside the evaluation container or the image builder, not on a host whose journal is shipped; the evaluator keeps its output with the run"
)

// Why each other main installs no scrubber, by directory.
func unscrubbedMains() map[string]string {
	return map[string]string{
		"arindbctl":                        mainReasonOperator,
		"bringyourctl":                     mainReasonOperator,
		"cryptoctl":                        mainReasonOperator,
		"echctl":                           mainReasonOperator,
		"usagearchivectl":                  mainReasonOperator,
		"platformauthctl":                  mainReasonOperator,
		"cli/stnativefees":                 mainReasonOperator,
		"cli/strecovery":                   mainReasonOperator,
		"cli/competitionhost":              mainReasonOperator,
		"cli/competitionreevaluate":        mainReasonOperator,
		"cli/competitionruntimecorrection": mainReasonOperator,
		"connect/sim-latency/launch/capacity-check":    mainReasonOperator,
		"connect/sim-latency/launch/retained-archive":  mainReasonOperator,
		"connect/sim-latency/old/cmd/baseline-samples": mainReasonOperator,
		"sidecarctl":                                            mainReasonOperator,
		"local/sidecar-migrations":                              mainReasonOperator,
		"local/sn25golive":                                      mainReasonOperator,
		"cli/competitioncontainment":                            mainReasonFixed,
		"cli/competitionmanagementcache":                        mainReasonFixed,
		"cli/competitionnativequalify":                          mainReasonFixed,
		"cli/competitionsubeval":                                mainReasonFixed,
		"connect/sim-latency/launch/calibration-deadline-guard": mainReasonFixed,
		"connect/sim-latency/launch/memory-headroom-check":      mainReasonFixed,
		"connect/sim-latency/launch/unmeasured-recovery":        mainReasonFixed,
		"monitor/gate_capacity":                                 mainReasonFixed,
		"tools/competition-census-memory-projector":             mainReasonFixed,
		"tools/competition-worker-image-archive":                mainReasonFixed,
		"cli/competitiondbinit":                                 mainReasonImage,
		"cli/competitionpatch":                                  mainReasonImage,
		"cli/geolite2export":                                    mainReasonBuild,
		"cli/pgoprofile":                                        mainReasonBuild,
		"connect/connectgen":                                    mainReasonBuild,
		"onboarding/gencountry":                                 mainReasonBuild,
		"cli/smtpedge/filecap/cmd":                              mainReasonBuild,
		"cli/escrowbench":                                       mainReasonHarness,
		"cli/filecluster-bench":                                 mainReasonHarness,
		"cli/filecluster-suite":                                 mainReasonHarness,
		"local/file-cluster-t3/t3tool":                          mainReasonHarness,
		"local/fs55":                                            mainReasonHarness,
		"local/sidecar-gate":                                    mainReasonHarness,
		"local/sidecar-soak":                                    mainReasonHarness,
		"local/sidecar-stack/pebble":                            mainReasonHarness,
		"local/sidecar-stack/smtpsink":                          mainReasonHarness,
		"connect/perfvar/flightgate":                            mainReasonHarness,
		"connect/perfvardevice/program":                         mainReasonHarness,
		"proxy/cmd/acceptance-main":                             mainReasonHarness,
	}
}

// Every main in this repository installs the services' scrubber before it
// runs anything that can log, or says above why it needs none (owner
// 2026-12-08: "logs should not include unhashed ids"). A new main fails here
// until it does one or the other. Vendored code (third_party) and test
// fixtures (testdata, which the go tool skips) are not walked.
func TestEveryMainInstallsTheScrubberOrSaysWhyNot(t *testing.T) {
	mains := map[string][]*ast.File{}
	fileSet := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			name := entry.Name()
			if path != "." && (strings.HasPrefix(name, ".") || name == "third_party" || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		clause, err := parser.ParseFile(fileSet, path, nil, parser.PackageClauseOnly)
		if err != nil || clause.Name.Name != "main" {
			return nil
		}
		file, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := filepath.ToSlash(filepath.Dir(path))
		mains[dir] = append(mains[dir], file)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	installs := scrubbingMains()
	reasons := unscrubbedMains()
	for dir, files := range mains {
		mainDecls := []*ast.FuncDecl{}
		for _, file := range files {
			if decl := mainFuncDecl(file, "main"); decl != nil {
				mainDecls = append(mainDecls, decl)
			}
		}
		if len(mainDecls) == 0 {
			continue
		}
		install, scrubbing := installs[dir]
		reason, unscrubbed := reasons[dir]
		switch {
		case scrubbing && unscrubbed:
			t.Errorf("%s: both installs the scrubber and says why not", dir)
		case scrubbing && install.call == "":
			checkMonitorScrubInstall(t, dir, files, mainDecls)
		case scrubbing:
			for _, decl := range mainDecls {
				checkMainScrubInstall(t, dir, decl, install)
			}
		case unscrubbed:
			if reason == "" {
				t.Errorf("%s: says no reason", dir)
			}
		default:
			t.Errorf("%s: a main that neither installs the scrubber first (scrubbingMains) nor says why not (unscrubbedMains)", dir)
		}
	}
	for dir := range installs {
		if _, ok := mains[dir]; !ok {
			t.Errorf("%s: scrubbingMains names no main", dir)
		}
	}
	for dir := range reasons {
		if _, ok := mains[dir]; !ok {
			t.Errorf("%s: unscrubbedMains names no main", dir)
		}
	}
}

func mainFuncDecl(file *ast.File, name string) *ast.FuncDecl {
	for _, decl := range file.Decls {
		if funcDecl, ok := decl.(*ast.FuncDecl); ok && funcDecl.Recv == nil && funcDecl.Name.Name == name && funcDecl.Body != nil {
			return funcDecl
		}
	}
	return nil
}

// Whether expr is server.<name>, or <name> called on nothing else.
func isServerSelector(expr ast.Expr, name string) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != name {
		return false
	}
	ident, ok := selector.X.(*ast.Ident)
	return ok && ident.Name == "server"
}

// main's statement after its leading ones assigns server.<call>(), and the
// next defers that value's Flush.
func checkMainScrubInstall(t *testing.T, dir string, decl *ast.FuncDecl, install mainScrubInstall) {
	statements := decl.Body.List
	if len(statements) < install.leading+2 {
		t.Errorf("%s: main is too short to install the scrubber", dir)
		return
	}
	assign, ok := statements[install.leading].(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		t.Errorf("%s: main's statement %d does not install the scrubber", dir, install.leading+1)
		return
	}
	call, ok := assign.Rhs[0].(*ast.CallExpr)
	if !ok || !isServerSelector(call.Fun, install.call) {
		t.Errorf("%s: main's statement %d is not server.%s()", dir, install.leading+1, install.call)
		return
	}
	logs, ok := assign.Lhs[0].(*ast.Ident)
	if !ok {
		t.Errorf("%s: main keeps the scrubber's logs in no variable", dir)
		return
	}
	deferred, ok := statements[install.leading+1].(*ast.DeferStmt)
	if !ok {
		t.Errorf("%s: main does not defer the logs' Flush right after installing the scrubber", dir)
		return
	}
	flush, ok := deferred.Call.Fun.(*ast.SelectorExpr)
	if !ok || flush.Sel.Name != "Flush" {
		t.Errorf("%s: main's deferred call after the scrubber is not Flush", dir)
		return
	}
	if receiver, ok := flush.X.(*ast.Ident); !ok || receiver.Name != logs.Name {
		t.Errorf("%s: main defers the Flush of something other than the scrubber's logs", dir)
	}
}

// Whether a statement only gives a variable the value of another name: it calls
// nothing, so nothing can log in it.
func assignsNameToName(statement ast.Stmt) bool {
	assign, ok := statement.(*ast.AssignStmt)
	if !ok || assign.Tok != token.ASSIGN || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return false
	}
	_, toName := assign.Lhs[0].(*ast.Ident)
	_, fromName := assign.Rhs[0].(*ast.Ident)
	return toName && fromName
}

// cli/monitor's main is only os.Exit(runMonitorProcess(..., server.SuperviseProcessLogs)),
// after at most the choice of the function that sets the process's environment,
// and runMonitorProcess's first statement calls the scrubber it is passed.
func checkMonitorScrubInstall(t *testing.T, dir string, files []*ast.File, mainDecls []*ast.FuncDecl) {
	for _, decl := range mainDecls {
		statements := decl.Body.List
		if 1 < len(statements) && assignsNameToName(statements[0]) {
			statements = statements[1:]
		}
		passes := false
		if len(statements) == 1 {
			if expr, ok := statements[0].(*ast.ExprStmt); ok {
				if exit, ok := expr.X.(*ast.CallExpr); ok && len(exit.Args) == 1 {
					if run, ok := exit.Args[0].(*ast.CallExpr); ok {
						if ident, ok := run.Fun.(*ast.Ident); ok && ident.Name == "runMonitorProcess" {
							for _, arg := range run.Args {
								if isServerSelector(arg, "SuperviseProcessLogs") {
									passes = true
								}
							}
						}
					}
				}
			}
		}
		if !passes {
			t.Errorf("%s: main is not os.Exit(runMonitorProcess(..., server.SuperviseProcessLogs))", dir)
		}
	}
	var run *ast.FuncDecl
	for _, file := range files {
		if decl := mainFuncDecl(file, "runMonitorProcess"); decl != nil {
			run = decl
		}
	}
	if run == nil || len(run.Body.List) == 0 || len(run.Type.Params.List) == 0 {
		t.Errorf("%s: no runMonitorProcess", dir)
		return
	}
	scrubParam := run.Type.Params.List[len(run.Type.Params.List)-1].Names[0].Name
	assign, ok := run.Body.List[0].(*ast.AssignStmt)
	if !ok || len(assign.Rhs) != 1 {
		t.Errorf("%s: runMonitorProcess's first statement does not install the scrubber", dir)
		return
	}
	call, ok := assign.Rhs[0].(*ast.CallExpr)
	if !ok {
		t.Errorf("%s: runMonitorProcess's first statement does not install the scrubber", dir)
		return
	}
	if ident, ok := call.Fun.(*ast.Ident); !ok || ident.Name != scrubParam {
		t.Errorf("%s: runMonitorProcess's first statement does not call %s", dir, scrubParam)
	}
}
