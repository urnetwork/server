package main

import (
	"os"
	"strings"
	"testing"
)

// The gossip service's main applies gossip's processors, GOGC and soft memory
// limit before it serves (gossip.TestApplyRuntimeSettingsSetsGossipRuntime
// tests what it applies). Before 2026-12-18 main applied none, and every
// gossip process ran on all 72-96 processors of its host at GOGC 100 (server
// CPUOPT20.md, taskworker, mcp and gossip 1).
func TestGossipMainAppliesRuntimeSettings(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	mainStart := strings.Index(string(source), "func main()")
	if mainStart < 0 {
		t.Fatal("main function not found")
	}
	mainSource := string(source[mainStart:])
	applyIndex := strings.Index(mainSource, "gossipserver.ApplyRuntimeSettings()")
	if applyIndex < 0 {
		t.Fatal("production main does not apply gossip's runtime settings")
	}
	if runIndex := strings.Index(mainSource, "gossipserver.Run("); runIndex < 0 || runIndex < applyIndex {
		t.Fatal("production main runs gossip before it applies gossip's runtime settings")
	}
}

// The gossip service's main sizes the message pools before it serves, as
// every server service does (server.ResizeServiceMessagePools). Before
// 2026-12-21 main left them at the library's 2 MiB default.
func TestGossipMainSizesMessagePoolsBeforeRun(t *testing.T) {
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
	if runIndex := strings.Index(mainSource, "gossipserver.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs gossip before it sizes the message pools")
	}
}
