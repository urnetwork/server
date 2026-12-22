//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-2: the release's build renders every head twice and runs a scripted run of 20 turns, then again with each of
// three changes to the heads (sidecar's harness_heads_test.go and harness_prefix_test.go).
package sidecare2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	userCache2Package   = "github.com/urnetwork/sidecar"
	userCache2HeadsTest = "TestHarnessHeadsHoldTheirBytes"
	userCache2RunTest   = "TestHarnessPrefixScriptedRunBreaksOnlyWherePlanned"
	userCache2Rewrites  = "Each run on this head rewrites its cache once."
	userCache2Note      = "Ask the model to name the file it changed."
)

// The heads the release renders: each profile at each strength of the fixture policy's models.
var userCache2Heads = []string{"enclave-strong", "enclave-weak", "local-strong", "local-weak"}

// The release test passes on the heads as they are, fails on a date and on a list in a map's order, naming the head
// and the first byte that moved, and passes an edited prompt only once the heads' notes name the edit.
func TestE2eUserCache2(t *testing.T) {
	run := readUserCacheQualification(t, "CACHE-2")
	t.Cleanup(func() { run.report(t) })
	golden := userCache2Goldens(t)

	// unchanged, the heads hold and the scripted run breaks only at its clearing and its compaction
	passed, output := userCache2Release(t, golden, "", "", userCache2HeadsTest, userCache2RunTest)
	if !passed {
		t.Fatalf("the release test failed on unchanged heads:\n%s", output)
	}

	// a date in the skill's text, and a tool's text built from a map
	for change, moved := range map[string]*regexp.Regexp{
		"date": regexp.MustCompile(`the head (\S+) differs between two renders at byte \d+:`),
		"map":  regexp.MustCompile(`the head (\S+) (?:differs between two renders|moved) at byte \d+`),
	} {
		passed, output := userCache2Release(t, golden, change, "", userCache2HeadsTest)
		if passed {
			t.Fatalf("the release test passed with a %s in every head", change)
		}
		if named := moved.FindStringSubmatch(output); named == nil || !userCache2HeadNamed(named[1]) {
			t.Fatalf("the %s's failure names no head and byte:\n%s", change, output)
		}
	}

	// an edited prompt fails until the notes name it
	before := userCache2Read(t, golden, "NOTES.md")
	passed, output = userCache2Release(t, golden, "prompt", "", userCache2HeadsTest)
	if passed {
		t.Fatal("the release test passed an edited prompt that no note names")
	}
	for _, head := range userCache2Heads {
		if !strings.Contains(output, "the head "+head+" moved at byte ") {
			t.Fatalf("the unnamed edit's failure does not name %s:\n%s", head, output)
		}
	}
	if !bytes.Equal(before, userCache2Read(t, golden, "NOTES.md")) {
		t.Fatal("the failed release wrote its own note")
	}
	if passed, output = userCache2Release(t, golden, "prompt", userCache2Note, userCache2HeadsTest); !passed {
		t.Fatalf("the release test refused the edit its notes name:\n%s", output)
	}
	notes := userCache2Read(t, golden, "NOTES.md")
	if !bytes.HasPrefix(notes, before) {
		t.Fatal("naming an edit rewrote the notes before it")
	}
	added := strings.Split(strings.TrimSpace(string(notes[len(before):])), "\n")
	if len(added) != len(userCache2Heads) {
		t.Fatalf("the edit added %d notes, want one for each of %d heads", len(added), len(userCache2Heads))
	}
	for i, head := range userCache2Heads {
		if !strings.HasPrefix(added[i], "- `"+head+"` ") || !strings.HasSuffix(added[i], ": "+userCache2Note+" "+userCache2Rewrites) {
			t.Fatalf("%s's note reads %q", head, added[i])
		}
	}
	// the named goldens hold without the note
	if passed, output = userCache2Release(t, golden, "prompt", "", userCache2HeadsTest); !passed {
		t.Fatalf("the named edit does not hold in the next build:\n%s", output)
	}
	run.finish()
}

// Whether name is one of the release's heads.
func userCache2HeadNamed(name string) bool {
	for _, head := range userCache2Heads {
		if head == name {
			return true
		}
	}
	return false
}

// The folder of the Sidecar module the release is built from, as a developer asks the toolchain for it.
func userCache2Module(t testing.TB) string {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-mod=readonly", "-m", "-f", "{{.Dir}}", userCache2Package)
	locate.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	found, err := locate.Output()
	if err != nil {
		t.Fatalf("find the Sidecar module: %v", err)
	}
	return strings.TrimSpace(string(found))
}

// A copy of the release's goldens and notes, which this case may write.
func userCache2Goldens(t testing.TB) string {
	t.Helper()
	golden := t.TempDir()
	if err := os.CopyFS(golden, os.DirFS(filepath.Join(userCache2Module(t), "testdata", "harness_heads"))); err != nil {
		t.Fatal(err)
	}
	return golden
}

// One of the goldens' files.
func userCache2Read(t testing.TB, golden string, name string) []byte {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(golden, name))
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// Runs the release's tests with one change to the heads and one note, and answers whether each passed, with what they
// printed. A test that did not run, or a build that failed, is neither.
func userCache2Release(t testing.TB, golden string, change string, note string, names ...string) (bool, string) {
	t.Helper()
	return runUserModuleTests(t, userCache2Package, "sidecar_testhooks", []string{"SIDECAR_HARNESS_HEADS_DIR=" + golden,
		"SIDECAR_HARNESS_HEADS_CHANGE=" + change, "SIDECAR_HARNESS_HEADS_NOTE=" + note}, names...)
}

// Runs a package's own tests with these settings, as its release does, and answers whether each passed, with what they
// printed. A test that did not run, or a build that failed, is neither.
func runUserModuleTests(t testing.TB, module string, tags string, settings []string, names ...string) (bool, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", "test", "-count=1", "-json", "-tags="+tags, "-run", "^("+strings.Join(names, "|")+")$", module)
	cmd.Env = append(append(os.Environ(), "GOPROXY=off", "GOSUMDB=off"), settings...)
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	raw, err := cmd.Output()
	exit := &exec.ExitError{}
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("run the release's tests: %v", err)
	}
	ended, printed := map[string]string{}, &strings.Builder{}
	events := json.NewDecoder(bytes.NewReader(raw))
	for {
		event := struct{ Test, Action, Output string }{}
		if err := events.Decode(&event); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("read the release's test events: %v\n%s\n%s", err, raw, stderr)
		}
		printed.WriteString(event.Output)
		if event.Test != "" && (event.Action == "pass" || event.Action == "fail" || event.Action == "skip") {
			ended[event.Test] = event.Action
		}
	}
	passed := true
	for _, name := range names {
		switch ended[name] {
		case "pass":
		case "fail":
			passed = false
		default:
			t.Fatalf("%s ended as %q:\n%s\n%s", name, ended[name], printed, stderr)
		}
	}
	if passed != (err == nil) {
		t.Fatalf("the release's tests ended as %v and exited with %v:\n%s", ended, err, printed)
	}
	return passed, printed.String()
}
