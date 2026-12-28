package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// The pools' statistics for the full-MTU class, the class of 2 KiB buffers.
func fullMtuClassStats(t *testing.T) *connect.MessagePoolClassStats {
	t.Helper()
	for _, classStats := range connect.GetMessagePoolClassStats() {
		if classStats.Size == 2048 {
			return classStats
		}
	}
	t.Fatal("the message pools have no full-MTU class")
	return nil
}

// A burst of more than 256 full-MTU buffers, all taken and then all returned,
// stays on the free list under the pools main sizes, for the burst after it
// to reuse. The taskworker never sized its pools, and the library's 2 MiB
// default keeps 256 full-MTU buffers: each buffer returned past those went to
// the collector, 2% of the taskworker's takes, 1,050 to 1,480 new buffers a
// second over the fleet (measured 2026-12-21).
func TestTaskworkerMessagePoolsKeepABurstOfFullMtuBuffers(t *testing.T) {
	server.ResizeServiceMessagePools(server.ServiceMessagePoolByteCount)
	// the burst starts from empty free lists
	connect.ClearMessagePools()
	before := fullMtuClassStats(t)
	const burstCount = 1024
	buffers := make([][]byte, burstCount)
	for i := range buffers {
		buffers[i] = connect.MessagePoolGet(1500)
	}
	for _, buffer := range buffers {
		if !connect.MessagePoolReturn(buffer) {
			t.Fatal("a buffer of the burst was not a pooled buffer")
		}
	}
	after := fullMtuClassStats(t)
	if dropped := after.Dropped - before.Dropped; dropped != 0 || after.Retained != burstCount {
		t.Fatalf("of a burst of %d full-MTU buffers the free list kept %d and dropped %d (capacity %d)", burstCount, after.Retained, dropped, after.Capacity)
	}
}

// The taskworker service's main sizes the message pools before it serves.
// Before 2026-12-21 main left them at the library's 2 MiB default.
func TestTaskworkerMainSizesMessagePoolsBeforeRun(t *testing.T) {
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
	if runIndex := strings.Index(mainSource, "taskworker.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs the taskworker before it sizes the message pools")
	}
}

// The taskworker service's main applies the taskworker's GOGC and soft memory
// limit before it serves
// (taskworker.TestApplyRuntimeSettingsSetsTaskworkerGcPercentAndMemoryLimit
// tests what it applies). Before 2026-12-22 main applied none, and every
// taskworker process ran at GOGC 100 (server CPUOPT21.md, do now 3).
func TestTaskworkerMainAppliesRuntimeSettings(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	applyIndex := strings.Index(mainSource, "taskworker.ApplyRuntimeSettings()")
	if applyIndex < 0 {
		t.Fatal("production main does not apply the taskworker's runtime settings")
	}
	if runIndex := strings.Index(mainSource, "taskworker.Run("); runIndex < 0 || runIndex < applyIndex {
		t.Fatal("production main runs the taskworker before it applies its runtime settings")
	}
}

// The taskworker command serves the loopback pprof listener. A start that
// serves needs Postgres and Redis, so the wiring is read from main.go's syntax
// tree, as the connect command's test reads it.
//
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

// The taskworker service's main sizes the client-key record cache before it
// serves (model.TestResizeStClientKeyRecordCacheKeepsAServiceWorkingSet tests
// what the size keeps). Before 2026-12-22 main left it at the model's 32 MiB,
// which the service's reads overran (server CPUOPT21.md, do now 6).
func TestTaskworkerMainSizesTheClientKeyRecordCacheBeforeRun(t *testing.T) {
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
	if runIndex := strings.Index(mainSource, "taskworker.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs the taskworker before it sizes the client-key record cache")
	}
}
