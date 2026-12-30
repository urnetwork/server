//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Says what holds a template case's memory before the machine ends it, which leaves no word of why, and where a long
// case's agents and its close spend their time.
package sidecare2e

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"math"
	"os"
	"regexp"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	tmplHeapMaxByteCount = 6 * 1024 * 1024 * 1024
	tmplHeapInterval     = time.Second
	// The largest holders' stacks, and the goroutines that stand at one place.
	tmplHeapLineCount = 160
	// How many of the steps the goroutines stood at are named, and how many functions name one.
	tmplStepCount, tmplStepDepth = 40, 4
	// After how many looks the steps of those looks are named while the test goes on, and how many of them: a test that is
	// ended from outside never comes to name them all.
	tmplTurnLookCount, tmplTurnStepCount = 60, 8
	// How many of the heap's holders each line on its memory names.
	tmplHeapHolderCount = 12
	// How much more the container has to hold for another line of who holds it.
	tmplMemoryStepByteCount = 512 * 1024 * 1024
)

// What the test's container holds, and the processes that hold the most of it, in text.
func tmplContainerMemory() (int64, string) {
	read := func(path string) string {
		text, _ := os.ReadFile(path)
		return string(text)
	}
	held, _ := strconv.ParseInt(strings.TrimSpace(read("/sys/fs/cgroup/memory.current")), 10, 64)
	parts := []string{fmt.Sprintf("the container holds %d MB", held>>20)}
	for line := range strings.Lines(read("/sys/fs/cgroup/memory.stat")) {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), " "); ok && slices.Contains([]string{"anon", "file", "shmem", "kernel"}, name) {
			byteCount, _ := strconv.ParseInt(value, 10, 64)
			parts = append(parts, fmt.Sprintf("%s %d", name, byteCount>>20))
		}
	}
	// by the program's name, since a database has a process for each connection
	programs := map[string]int64{}
	folders, _ := os.ReadDir("/proc")
	for _, folder := range folders {
		if _, err := strconv.Atoi(folder.Name()); err != nil {
			// self and thread-self are this program once more each
			continue
		}
		status := read("/proc/" + folder.Name() + "/status")
		name, anonymous := "", int64(0)
		for line := range strings.Lines(status) {
			if value, ok := strings.CutPrefix(line, "Name:"); ok {
				name = strings.TrimSpace(value)
			}
			if value, ok := strings.CutPrefix(line, "RssAnon:"); ok {
				fmt.Sscanf(value, "%d", &anonymous)
			}
		}
		programs[name] += anonymous
	}
	names := slices.SortedFunc(maps.Keys(programs), func(a, b string) int { return cmp.Compare(programs[b], programs[a]) })
	for _, name := range names[:min(len(names), 5)] {
		parts = append(parts, fmt.Sprintf("%s %d", name, programs[name]>>10))
	}
	return held, strings.Join(parts, ", ")
}

// What the heap held at its last collections, in MB, by the function of ours nearest to each allocation, the largest
// first: whether the test's own world holds it or what a person's device runs too. Garbage is not in it.
func tmplHeapHolders() string {
	records := []runtime.MemProfileRecord{}
	for count, ok := runtime.MemProfile(nil, false); !ok; {
		records = make([]runtime.MemProfileRecord, count+count/8+64)
		if count, ok = runtime.MemProfile(records, false); ok {
			records = records[:count]
		}
	}
	held := map[string]float64{}
	for _, record := range records {
		if record.InUseObjects() <= 0 {
			continue
		}
		name := "others"
		for frames := runtime.CallersFrames(record.Stack()); ; {
			frame, more := frames.Next()
			if ours, ok := strings.CutPrefix(frame.Function, "github.com/urnetwork/"); ok {
				name = ours
				break
			}
			if !more {
				break
			}
		}
		// a sample stands for all of its size that the profile's rate passed over
		size := float64(record.InUseBytes()) / float64(record.InUseObjects())
		held[name] += float64(record.InUseBytes()) / (1 - math.Exp(-size/float64(runtime.MemProfileRate)))
	}
	names := slices.SortedFunc(maps.Keys(held), func(a, b string) int { return cmp.Compare(held[b], held[a]) })
	parts := []string{}
	for _, name := range names[:min(len(names), tmplHeapHolderCount)] {
		parts = append(parts, fmt.Sprintf("%s %.0f", name, held[name]/(1<<20)))
	}
	return strings.Join(parts, ", ")
}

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

// The names of the count steps that the most goroutines stood at, the most first.
func tmplMostSteps(steps map[string]int, count int) []string {
	names := slices.SortedFunc(maps.Keys(steps), func(a, b string) int { return cmp.Or(steps[b]-steps[a], strings.Compare(a, b)) })
	return names[:min(len(names), count)]
}

// Ends the test binary with the largest holders' stacks once its heap passes the limit, until the answer is called.
// Then it logs how many seconds the goroutines of the types in stood at each step, how large the heap was at most and how
// many processors the test took. Every tmplTurnLookCount looks it says so of those looks alone.
func watchTmplHeap(t testing.TB, in ...string) func() {
	ended, done := make(chan struct{}), make(chan struct{})
	step := regexp.MustCompile(`sidecar(?:test)?\.(\(\*[a-zA-Z]+\)\.[a-zA-Z0-9.]+|[a-z][a-zA-Z0-9.]+)\+0x`)
	go func() {
		defer close(done)
		steps, looks, most, began := map[string]int{}, 0, uint64(0), time.Now()
		turnSteps, turnBegan := map[string]int{}, began
		containerMost := int64(0)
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
				turnSteps[strings.Join(names, " < ")] += count
			}
			if looks%tmplTurnLookCount != 0 {
				return
			}
			lines := []string{}
			for _, name := range tmplMostSteps(turnSteps, tmplTurnStepCount) {
				lines = append(lines, fmt.Sprintf("%d at %s", turnSteps[name], name))
			}
			t.Logf("from %s to %s, in %d looks:\n%s", turnBegan.Sub(began).Round(time.Second), time.Since(began).Round(time.Second), tmplTurnLookCount, strings.Join(lines, "\n"))
			turnSteps, turnBegan = map[string]int{}, time.Now()
		}
		defer func() {
			usage := syscall.Rusage{}
			syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
			cpu := time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
			t.Logf("the heap held at most %d MB, and the test took %.1f of %d processors for %s", most>>20, cpu.Seconds()/time.Since(began).Seconds(), runtime.GOMAXPROCS(0), time.Since(began).Round(time.Second))
			for _, name := range tmplMostSteps(steps, tmplStepCount) {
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
			if held, text := tmplContainerMemory(); containerMost+tmplMemoryStepByteCount < held {
				containerMost = held
				t.Logf("after %s %s, and the heap %d, of it %s", time.Since(began).Round(time.Second), text, stats.HeapInuse>>20, tmplHeapHolders())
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
	return func() {
		close(ended)
		<-done
	}
}
