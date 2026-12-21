package main

import (
	"os"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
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
