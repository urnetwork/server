//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Says what holds a template case's memory before the machine ends it, which leaves no word of why.
package sidecare2e

import (
	"bytes"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

const (
	tmplHeapMaxByteCount = 4 << 30
	tmplHeapInterval     = time.Second
	// The largest holders' stacks, and the goroutines that stand at one place.
	tmplHeapLineCount = 160
)

// Ends the test binary with the largest holders' stacks once its heap passes the limit, until the answer is called.
func watchTmplHeap(t testing.TB) func() {
	ended := make(chan struct{})
	go func() {
		for {
			select {
			case <-ended:
				return
			case <-time.After(tmplHeapInterval):
			}
			stats := &runtime.MemStats{}
			runtime.ReadMemStats(stats)
			if stats.HeapInuse < tmplHeapMaxByteCount {
				continue
			}
			text := ""
			for _, name := range []string{"heap", "goroutine"} {
				var profile bytes.Buffer
				if err := pprof.Lookup(name).WriteTo(&profile, 1); err != nil {
					text += name + ": " + err.Error() + "\n"
					continue
				}
				lines := strings.Split(profile.String(), "\n")
				text += strings.Join(lines[:min(len(lines), tmplHeapLineCount)], "\n") + "\n"
			}
			panic(t.Name() + " holds too much memory\n" + text)
		}
	}()
	return func() { close(ended) }
}
