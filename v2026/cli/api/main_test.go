package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"strings"
	"testing"
)

// The api service's main applies the api's GOGC and soft memory limit before
// it serves (api.TestApplyRuntimeSettingsSetsApiGcPercentAndMemoryLimit tests
// what it applies). Before 2026-12-17 main applied none, and every api process
// ran at GOGC 100 (server CPUOPT20.md api 1).
func TestApiMainAppliesRuntimeSettings(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	applyIndex := strings.Index(mainSource, "api.ApplyRuntimeSettings()")
	if applyIndex < 0 {
		t.Fatal("production main does not apply the api's runtime settings")
	}
	if runIndex := strings.Index(mainSource, "api.Run("); runIndex < 0 || runIndex < applyIndex {
		t.Fatal("production main runs the api before it applies the api's runtime settings")
	}
}

// The command's one api RunOptions sets LoopbackPprof, so the loopback pprof
// listener serves unless API_PPROF turns it off. A start that serves needs
// Postgres and Redis, so the wiring is read from main.go's syntax tree, as
// the connect command's test reads it.
func TestApiCommandServesLoopbackPprof(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	runOptionsCount := 0
	loopbackPprof := ""
	ast.Inspect(file, func(node ast.Node) bool {
		literal, ok := node.(*ast.CompositeLit)
		if !ok || types.ExprString(literal.Type) != "api.RunOptions" {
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
		t.Fatalf("main builds %d api RunOptions, LoopbackPprof %q; want one, with true", runOptionsCount, loopbackPprof)
	}
}

// The api service's main sizes the message pools before it serves, as
// every server service does (server.ResizeServiceMessagePools). Before
// 2026-12-21 main left them at the library's 2 MiB default.
func TestApiMainSizesMessagePoolsBeforeRun(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	resizeIndex := strings.Index(mainSource, "server.ResizeServiceMessagePools(server.ServiceMessagePoolByteCount)")
	if resizeIndex < 0 {
		t.Fatal("production main does not size the message pools")
	}
	if runIndex := strings.Index(mainSource, "api.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs api before it sizes the message pools")
	}
}

// The api service's main sizes the score page cache before it serves
// (model.TestResizeClientScorePageCacheKeepsAServiceWorkingSet tests what the
// size keeps). Before 2026-12-22 main left it at the model's 64 MiB, which
// the api's searches overran (server CPUOPT21.md, do now 4).
func TestApiMainSizesTheScorePageCacheBeforeRun(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	resizeIndex := strings.Index(mainSource, "model.ResizeClientScorePageCache(model.ServiceClientScorePageCacheMaxBytes)")
	if resizeIndex < 0 {
		t.Fatal("production main does not size the score page cache")
	}
	if runIndex := strings.Index(mainSource, "api.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs the api before it sizes the score page cache")
	}
}

// The api service's main sizes the client-key record cache before it
// serves (model.TestResizeStClientKeyRecordCacheKeepsAServiceWorkingSet tests
// what the size keeps). Before 2026-12-22 main left it at the model's 32 MiB,
// which the service's reads overran (server CPUOPT21.md, do now 6).
func TestApiMainSizesTheClientKeyRecordCacheBeforeRun(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	resizeIndex := strings.Index(mainSource, "model.ResizeStClientKeyRecordCache(model.ServiceStClientKeyRecordCacheMaxByteCount)")
	if resizeIndex < 0 {
		t.Fatal("production main does not size the client-key record cache")
	}
	if runIndex := strings.Index(mainSource, "api.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs the api before it sizes the client-key record cache")
	}
}
