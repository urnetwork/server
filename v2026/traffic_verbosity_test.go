package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
)

// Outside local development any verbose level refuses: a -v above 0, a
// -vmodule pattern above 0, or a value that does not parse. Local development
// and tests (no WARP_ENV) may raise it.
func TestTrafficVerbosityRefusesDebugOutsideLocal(t *testing.T) {
	cases := []struct {
		env     string
		v       string
		vmodule string
		refused bool
	}{
		{env: "main", v: "0", vmodule: "", refused: false},
		{env: "main", v: "0", vmodule: "resident=0", refused: false},
		{env: "main", v: "1", vmodule: "", refused: true},
		{env: "main", v: "2", vmodule: "", refused: true},
		{env: "main", v: "0", vmodule: "resident=2", refused: true},
		{env: "main", v: "0", vmodule: "transport=0,net_http_doh=1", refused: true},
		{env: "main", v: "verbose", vmodule: "", refused: true},
		{env: "main", v: "0", vmodule: "resident=lots", refused: true},
		{env: "beta", v: "1", vmodule: "", refused: true},
		{env: "local", v: "2", vmodule: "resident=3", refused: false},
		{env: "", v: "2", vmodule: "", refused: false},
	}
	for _, c := range cases {
		err := trafficVerbosityError(c.env, c.v, c.vmodule)
		if (err != nil) != c.refused {
			t.Errorf("env %q v %q vmodule %q: %v, want refused %t", c.env, c.v, c.vmodule, err, c.refused)
		}
	}
}

// Every traffic service's main refuses a debug verbosity right after it
// installs its scrubber, so no verbose line is ever written.
func TestTrafficMainsRefuseDebugVerbosity(t *testing.T) {
	for _, dir := range []string{"cli/connect", "cli/proxy"} {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, "main.go"), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		ast.Inspect(file, func(node ast.Node) bool {
			fn, ok := node.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "main" {
				return true
			}
			// the scrubber, its deferred flush, then the refusal
			if len(fn.Body.List) < 3 {
				return false
			}
			expr, ok := fn.Body.List[2].(*ast.ExprStmt)
			if !ok {
				return false
			}
			call, ok := expr.X.(*ast.CallExpr)
			if !ok {
				return false
			}
			selector, ok := call.Fun.(*ast.SelectorExpr)
			found = ok && selector.Sel.Name == "RefuseTrafficVerbosity"
			return false
		})
		if !found {
			t.Errorf("%s's main does not call logs.RefuseTrafficVerbosity right after its scrubber", dir)
		}
	}
}
