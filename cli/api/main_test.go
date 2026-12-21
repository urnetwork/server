package main

import (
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
