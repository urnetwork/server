package main

// The taskworker command serves the loopback pprof listener. A start that
// serves needs Postgres and Redis, so the wiring is read from main.go's syntax
// tree, as the connect command's test reads it.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

// The command's one taskworker RunOptions, the worker's run, sets
// LoopbackPprof, so the listener serves unless TASKWORKER_PPROF turns it off.
// init-tasks and platform-auth-issue are one-shot runs and start none.
func TestTaskworkerCommandServesLoopbackPprof(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	runOptionsCount := 0
	loopbackPprof := ""
	ast.Inspect(file, func(node ast.Node) bool {
		literal, ok := node.(*ast.CompositeLit)
		if !ok || types.ExprString(literal.Type) != "taskworker.RunOptions" {
			return true
		}
		runOptionsCount++
		for _, element := range literal.Elts {
			if field, ok := element.(*ast.KeyValueExpr); ok && types.ExprString(field.Key) == "LoopbackPprof" {
				loopbackPprof = types.ExprString(field.Value)
			}
		}
		return true
	})
	if runOptionsCount != 1 || loopbackPprof != "true" {
		t.Fatalf("main builds %d taskworker RunOptions, LoopbackPprof %q; want one, with true", runOptionsCount, loopbackPprof)
	}
}
