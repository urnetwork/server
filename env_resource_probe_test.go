// Counts full resource resolutions by the resolver's own probe line, the line
// production services logged on every lookup. Only APIs that predate resolution
// caching are used, so a test built on these reproduces the per-request search
// against the unchanged resolver as well.
package server

import (
	"flag"
	"os"
	"strconv"
	"strings"
	"testing"
)

// The glog level of the resolver's probe lines: V(2) since db35b9734, so off
// at the default level.
const resolverProbeVerbosity = 2

// Collects what this process writes to stderr while run executes, with glog's
// -v raised to at least resolverProbeVerbosity for the window, so every probe
// line run produces is written, and restored after. Go code, glog included,
// writes stderr through os.Stderr, which need not wrap fd 2: under go test
// -json, testing.M.Run points os.Stderr at os.Stdout (go.dev/issue/33419), and
// glog's lines went to fd 1 past a capture of fd 2 alone. So fd 2 and the
// descriptor os.Stderr wraps are both redirected, rather than os.Stderr
// itself, so concurrent writers keep their file and the race detector sees no
// shared variable change. glog writes synchronously, so every line run
// produced is captured when it returns. The capture is replayed to os.Stderr
// so test output keeps it.
func captureProcessStderr(t testing.TB, run func()) string {
	t.Helper()
	verbosity := flag.Lookup("v")
	if verbosity == nil {
		t.Fatal("glog's -v flag is not registered")
	}
	previousVerbosity := verbosity.Value.String()
	level, err := strconv.Atoi(previousVerbosity)
	raiseVerbosity := err != nil || level < resolverProbeVerbosity
	capture, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	descriptors := []int{2}
	if descriptor := int(os.Stderr.Fd()); descriptor != 2 {
		descriptors = append(descriptors, descriptor)
	}
	originals := map[int]int{}
	restore := func() {
		for descriptor, original := range originals {
			if err := dup2(original, descriptor); err != nil {
				t.Errorf("restore descriptor %d: %v", descriptor, err)
			}
			closeFd(original)
		}
	}
	for _, descriptor := range descriptors {
		original, err := dupFd(descriptor)
		if err != nil {
			restore()
			t.Fatal(err)
		}
		originals[descriptor] = original
		if err := dup2(int(capture.Fd()), descriptor); err != nil {
			restore()
			t.Fatal(err)
		}
	}
	var captured []byte
	func() {
		defer func() {
			// -v first, inside the redirect, so every line at the raised level
			// is captured
			if raiseVerbosity {
				if err := verbosity.Value.Set(previousVerbosity); err != nil {
					t.Errorf("restore -v: %v", err)
				}
			}
			// then the descriptors, so a failing run still reports to the real
			// stderr
			restore()
			captured, _ = os.ReadFile(capture.Name())
			os.Stderr.Write(captured)
		}()
		if raiseVerbosity {
			if err := verbosity.Value.Set(strconv.Itoa(resolverProbeVerbosity)); err != nil {
				t.Fatal(err)
			}
		}
		run()
	}()
	return string(captured)
}

// The probe line one full resolution of a top-level resource writes for its
// literal home.
func resolverProbe(root string, relPath string) string {
	return "[env]try " + root + ", [" + relPath + "]"
}

// Full resolutions of relPath during run.
func countResolutions(t testing.TB, root string, relPath string, run func()) int {
	t.Helper()
	return strings.Count(captureProcessStderr(t, run), resolverProbe(root, relPath))
}
