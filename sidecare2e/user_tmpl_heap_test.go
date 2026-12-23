//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Says what holds a template case's memory before the machine ends it, which leaves no word of why, and where a long
// case's agents spend their time.
package sidecare2e

import (
	"bytes"
	"fmt"
	"maps"
	"regexp"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	tmplHeapMaxByteCount = 6 << 30
	tmplHeapInterval     = time.Second
	// The largest holders' stacks, and the goroutines that stand at one place.
	tmplHeapLineCount = 160
	// How many of the steps the goroutines stood at are named, and how many functions name one.
	tmplStepCount, tmplStepDepth = 30, 4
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
// Then it logs how many seconds the goroutines of the types in stood at each step, how large the heap was at most and how
// many processors the test took.
func watchTmplHeap(t testing.TB, in ...string) func() {
	ended, done := make(chan struct{}), make(chan struct{})
	step := regexp.MustCompile(`sidecar\.(\(\*[a-zA-Z]+\)\.[a-zA-Z0-9.]+|[a-z][a-zA-Z0-9.]+)\+0x`)
	go func() {
		defer close(done)
		steps, looks, most, began := map[string]int{}, 0, uint64(0), time.Now()
		look := func() {
			looks++
			for _, block := range tmplProfileBlocks("goroutine") {
				if !slices.ContainsFunc(in, func(name string) bool { return strings.Contains(block, name) }) {
					continue
				}
				names := []string{}
				for _, match := range step.FindAllStringSubmatch(block, -1) {
					if len(names) < tmplStepDepth || slices.ContainsFunc(in, func(name string) bool { return strings.Contains(match[1], name) }) && len(names) < 2*tmplStepDepth {
						names = append(names, match[1])
					}
				}
				count := 0
				fmt.Sscanf(block, "%d @", &count)
				steps[strings.Join(names, " < ")] += count
			}
		}
		defer func() {
			usage := syscall.Rusage{}
			syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
			cpu := time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
			t.Logf("the heap held at most %d MB, and the test took %.1f of %d processors for %s", most>>20, cpu.Seconds()/time.Since(began).Seconds(), runtime.GOMAXPROCS(0), time.Since(began).Round(time.Second))
			names := slices.SortedFunc(maps.Keys(steps), func(a, b string) int { return steps[b] - steps[a] })
			for _, name := range names[:min(len(names), tmplStepCount)] {
				t.Logf("%d in %d looks at %s", steps[name], looks, name)
			}
		}()
		for {
			select {
			case <-ended:
				return
			case <-time.After(tmplHeapInterval):
			}
			stats := &runtime.MemStats{}
			runtime.ReadMemStats(stats)
			most = max(most, stats.HeapInuse)
			look()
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
	return func() {
		close(ended)
		<-done
	}
}
