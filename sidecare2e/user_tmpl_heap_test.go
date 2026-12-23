//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Says what holds a template case's memory before the machine ends it, which leaves no word of why, and where a long
// case's agents spend their time.
package sidecare2e

import (
	"bytes"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	tmplHeapMaxByteCount = 6 << 30
	tmplHeapInterval     = time.Second
	// The largest holders' stacks, and the goroutines that stand at one place.
	tmplHeapLineCount = 160
	// Between two looks at where the goroutines stand.
	tmplHeapStacksInterval = 40 * time.Second
)

// A profile's blocks, the largest first, in text. The heap's are written the smallest first, below its head.
func tmplProfileBlocks(name string) []string {
	var profile bytes.Buffer
	if err := pprof.Lookup(name).WriteTo(&profile, 1); err != nil {
		return []string{name + ": " + err.Error()}
	}
	if name != "heap" {
		return strings.Split(profile.String(), "\n\n")
	}
	var blocks []string
	for line := range strings.Lines(profile.String()) {
		if strings.HasPrefix(line, "#\t0x") && 0 < len(blocks) {
			blocks[len(blocks)-1] += line
		} else {
			blocks = append(blocks, line)
		}
	}
	slices.Reverse(blocks)
	return blocks
}

// Ends the test binary with the largest holders' stacks once its heap passes the limit, until the answer is called.
// Meanwhile it logs the heap's size with the stacks that hold in, now and then. An empty in logs nothing.
func watchTmplHeap(t testing.TB, in string) func() {
	ended := make(chan struct{})
	go func() {
		looked := time.Now()
		for {
			select {
			case <-ended:
				return
			case <-time.After(tmplHeapInterval):
			}
			stats := &runtime.MemStats{}
			runtime.ReadMemStats(stats)
			if in != "" && tmplHeapStacksInterval <= time.Since(looked) {
				looked = time.Now()
				text := ""
				for _, block := range tmplProfileBlocks("goroutine") {
					if strings.Contains(block, in) {
						text += block + "\n"
					}
				}
				println("tmpl heap", stats.HeapInuse>>20, "MB of", stats.Sys>>20, "after", stats.NumGC, "collections,", runtime.NumGoroutine(), "goroutines\n"+text)
			}
			if stats.HeapInuse < tmplHeapMaxByteCount {
				continue
			}
			text := ""
			for _, name := range []string{"heap", "goroutine"} {
				lines := strings.Split(strings.Join(tmplProfileBlocks(name), "\n"), "\n")
				text += strings.Join(lines[:min(len(lines), tmplHeapLineCount)], "\n") + "\n"
			}
			panic(t.Name() + " holds too much memory\n" + text)
		}
	}()
	return func() { close(ended) }
}
