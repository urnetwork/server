package main

import (
	"os"
	"strings"
	"testing"
)

// The mcp service's main sizes the message pools before it serves, as
// every server service does (server.ResizeServiceMessagePools). Before
// 2026-12-21 main left them at the library's 2 MiB default.
func TestMcpMainSizesMessagePoolsBeforeRun(t *testing.T) {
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
	if runIndex := strings.Index(mainSource, "mcp.Run("); runIndex < 0 || runIndex < resizeIndex {
		t.Fatal("production main runs mcp before it sizes the message pools")
	}
}
