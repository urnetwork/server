package task

import (
	"context"
	"math/rand/v2"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// A task's name drops the /vXXXX segments of a versioned module path, with a
// pattern compiled once (CPUOPT10.md, api item 8).

// The name as it was before the pattern was kept: compiled at every call.
func updateFunctionNameCompilingEachCall(targetFunctionName string) string {
	return regexp.MustCompile("/v\\d+").ReplaceAllString(targetFunctionName, "")
}

// Names of every shape: real-looking task names, versioned module paths, and
// random text over the characters the pattern looks at. A fixed seed keeps the
// set the same on every run.
func generatedTaskFunctionNames(n int) []string {
	r := rand.New(rand.NewPCG(1204, 4))
	names := []string{
		"",
		"/v",
		"/v1",
		"v1",
		"/V1",
		"//v12/v",
		"/v/v2",
		"github.com/urnetwork/server/v2026/taskworker/work.ExportClientScores",
		"github.com/urnetwork/server/v2026/taskworker/work.ExportClientScores",
		"bringyour.com/service/v2023/v7/task.(*Runner).Run-fm",
		"example.com/m/v2.Func[...]",
		"example.com/m/v٣.Func",
	}
	alphabet := []string{"/", "v", "V", "0", "1", "9", "a", ".", "_", "-", "٣", "/v", "/v1"}
	for range n {
		var b strings.Builder
		for range r.IntN(24) {
			b.WriteString(alphabet[r.IntN(len(alphabet))])
		}
		names = append(names, b.String())
	}
	return names
}

func TestUpdateFunctionNameMatchesThePatternCompiledEachCall(t *testing.T) {
	changedCount := 0
	for _, name := range generatedTaskFunctionNames(50000) {
		expectName := updateFunctionNameCompilingEachCall(name)
		if updatedName := updateFunctionName(name); updatedName != expectName {
			t.Fatalf("%q: name %q, want %q", name, updatedName, expectName)
		}
		if expectName != name {
			changedCount += 1
		}
	}
	if changedCount < 1000 {
		t.Fatalf("only %d names had a version segment", changedCount)
	}

	targetFunction := func(ctx context.Context, args *struct{}, clientSession *struct{}) (*struct{}, error) {
		return nil, nil
	}
	expectName := updateFunctionNameCompilingEachCall(runtime.FuncForPC(reflect.ValueOf(targetFunction).Pointer()).Name())
	if name := runtime.FuncForPC(reflect.ValueOf(targetFunction).Pointer()).Name(); taskFunctionNameVersionPattern.ReplaceAllString(name, "") != expectName {
		t.Fatalf("function name %q, want %q", name, expectName)
	}
}

// Normalizing a name compiles nothing, which is the saving: compiling the
// pattern allocates dozens of times, a match on a compiled one a few.
func TestUpdateFunctionNameDoesNotCompileThePattern(t *testing.T) {
	name := "github.com/urnetwork/server/v2026/taskworker/work.ExportClientScores"
	allocs := testing.AllocsPerRun(100, func() {
		updateFunctionName(name)
	})
	compileAllocs := testing.AllocsPerRun(100, func() {
		updateFunctionNameCompilingEachCall(name)
	})
	if compileAllocs <= 10 {
		t.Fatalf("compiling allocated only %.1f times, so this test cannot tell it from a compiled pattern", compileAllocs)
	}
	if compileAllocs <= 2*allocs {
		t.Fatalf("normalizing a name allocated %.1f times, want less than half of the compile-per-call control (%.1f)", allocs, compileAllocs)
	}
}

func BenchmarkUpdateFunctionNameCompilingEachCall(b *testing.B) {
	name := "github.com/urnetwork/server/v2026/taskworker/work.ExportClientScores"
	b.ReportAllocs()
	for b.Loop() {
		updateFunctionNameCompilingEachCall(name)
	}
}

func BenchmarkUpdateFunctionName(b *testing.B) {
	name := "github.com/urnetwork/server/v2026/taskworker/work.ExportClientScores"
	b.ReportAllocs()
	for b.Loop() {
		updateFunctionName(name)
	}
}
