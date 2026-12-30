//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The ur of the source beside this suite, for the cases that run the real program: a runner's own, built ahead, or one the
// case builds. Neither is on the case's clock.
package sidecare2e

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Names an ur that the runner built from the paired source with that source's own host table and no build tag. A case runs
// a copy of it once pairedProgramFault finds nothing against it, and else builds its own.
const pairedUrEnv = "UR_E2E_PAIRED_UR"

// The files a program of this module's own source is made of, one a line: those of its modules that have no version, which
// are the checkouts beside it.
const pairedProgramFiles = `{{$dir := .Dir}}{{with .Module}}{{if or .Main (and .Replace (not .Replace.Version))}}{{range $.GoFiles}}{{$dir}}/{{.}}
{{end}}{{range $.EmbedFiles}}{{$dir}}/{{.}}
{{end}}{{end}}{{end}}`

// The real ur of the same local workspace as the test, in a folder of the test's own.
func buildUserGatewayUr(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ur")
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Untimed("ur of the paired source", func() { makePairedUr(t, path) })
	} else {
		makePairedUr(t, path)
	}
	return path
}

func makePairedUr(t *testing.T, path string) {
	t.Helper()
	env := append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = env
	moduleDirectory, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the paired Sidecar source: %v", err)
	}
	module := strings.TrimSpace(string(moduleDirectory))
	source := filepath.Join(module, "cli", "ur")
	if given := os.Getenv(pairedUrEnv); given != "" {
		start := time.Now()
		err := pairedProgramFault(t.Context(), given, "github.com/urnetwork/sidecar/cli/ur", source, filepath.Join(module, "api_hosts_v1.json"), env)
		if err == nil {
			// a process of its own writes the copy: one this process had open could not run while another child starts
			if data, err := exec.CommandContext(t.Context(), "cp", given, path).CombinedOutput(); err != nil {
				t.Fatalf("copy the runner's ur: %v\n%s", err, data)
			}
			t.Logf("the case runs the ur its runner built, checked and copied in %s", time.Since(start).Round(time.Millisecond))
			return
		}
		t.Logf("%s names no ur of the paired source, so the case builds its own: %v", pairedUrEnv, err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", path, ".")
	cmd.Dir, cmd.Env = source, env
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the workspace ur CLI: %v\n%s", err, data)
	}
}

// Why the program given is not packagePath as the test would build it in source now, nil where nothing says so: it is that
// package for this platform by this Go with no build tag, no file it is made of changed since it was built, of the same
// commit where both name one, and it holds the text of the embedded file, which a build may replace.
func pairedProgramFault(ctx context.Context, given string, packagePath string, source string, embedded string, env []string) error {
	info, err := buildinfo.ReadFile(given)
	if err != nil {
		return err
	}
	if info.Path != packagePath {
		return fmt.Errorf("it is %s", info.Path)
	}
	if info.GoVersion != runtime.Version() {
		return fmt.Errorf("%s built it, and %s this test", info.GoVersion, runtime.Version())
	}
	settings := map[string]string{}
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	if settings["GOOS"] != runtime.GOOS || settings["GOARCH"] != runtime.GOARCH || settings["-tags"] != "" || settings["-race"] == "true" {
		return fmt.Errorf("it is for %s/%s, with the tags %q and race %q", settings["GOOS"], settings["GOARCH"], settings["-tags"], settings["-race"])
	}
	if revision := settings["vcs.revision"]; revision != "" && settings["vcs.modified"] == "false" {
		// a worker may hold the source without its repository
		head, err := exec.CommandContext(ctx, "git", "-C", source, "rev-parse", "--verify", "HEAD").Output()
		if at := strings.TrimSpace(string(head)); err == nil && at != revision {
			return fmt.Errorf("it is of commit %s, and the source stands at %s", revision, at)
		}
	}
	program, err := os.Open(given)
	if err != nil {
		return err
	}
	defer program.Close()
	built, err := program.Stat()
	if err != nil {
		return err
	}
	list := exec.CommandContext(ctx, "go", "list", "-deps", "-f", pairedProgramFiles, ".")
	list.Dir, list.Env = source, env
	files, err := list.Output()
	if err != nil {
		return fmt.Errorf("list what it is made of: %w", err)
	}
	fileCount := 0
	for path := range strings.Lines(string(files)) {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		file, err := os.Stat(path)
		if err != nil {
			return err
		}
		if built.ModTime().Before(file.ModTime()) {
			return fmt.Errorf("%s changed at %s, after it was built at %s", path, file.ModTime().UTC(), built.ModTime().UTC())
		}
		fileCount += 1
	}
	if fileCount == 0 {
		return fmt.Errorf("nothing of %s was listed", source)
	}
	text, err := os.ReadFile(embedded)
	if err != nil {
		return err
	}
	data, err := syscall.Mmap(int(program.Fd()), 0, int(built.Size()), syscall.PROT_READ, syscall.MAP_PRIVATE)
	if err != nil {
		return err
	}
	defer syscall.Munmap(data)
	if !bytes.Contains(data, text) {
		return fmt.Errorf("it holds another %s", filepath.Base(embedded))
	}
	return nil
}

// A program is taken for the source beside it only as that source stands: another package, build tags, a file changed since
// and another text built in are each refused.
func TestPairedProgramIsOfTheSourceBesideIt(t *testing.T) {
	const packagePath = "example.test/tool/cmd/tool"
	root := t.TempDir()
	source := filepath.Join(root, "module", "cmd", "tool")
	table := filepath.Join(source, "table.json")
	write := func(path string, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		// as a checkout made well before the program
		hour := time.Now().Add(-time.Hour)
		if err := os.Chtimes(path, hour, hour); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "library", "go.mod"), "module example.test/library\n\ngo 1.27\n")
	library := filepath.Join(root, "library", "library.go")
	write(library, "package library\n\nconst Name = \"library\"\n")
	write(filepath.Join(root, "module", "go.mod"),
		"module example.test/tool\n\ngo 1.27\n\nrequire example.test/library v0.0.0\n\nreplace example.test/library => ../library\n")
	main := "package main\n\nimport (\n\t_ \"embed\"\n\t\"fmt\"\n\n\t\"example.test/library\"\n)\n\n" +
		"//go:embed table.json\nvar table string\n\nfunc main() { fmt.Println(table, library.Name) }\n"
	write(filepath.Join(source, "main.go"), main)
	write(filepath.Join(root, "module", "cmd", "other", "main.go"), "package main\n\nfunc main() {}\n")
	const hosts = `{"hosts":["the source's own table"]}`
	write(table, hosts)
	env := append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "GOFLAGS=-mod=mod", "GOWORK=off")
	build := func(name string, words ...string) string {
		t.Helper()
		path := filepath.Join(root, name)
		cmd := exec.CommandContext(t.Context(), "go", append([]string{"build", "-o", path}, words...)...)
		cmd.Dir, cmd.Env = source, env
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", name, err, data)
		}
		return path
	}
	check := func(what string, program string, says string) {
		t.Helper()
		err := pairedProgramFault(t.Context(), program, packagePath, source, table, env)
		if says == "" && err != nil || says != "" && (err == nil || !strings.Contains(err.Error(), says)) {
			t.Errorf("%s: %v, want %q", what, err, says)
		}
	}
	program := build("tool", ".")
	check("the program of the source", program, "")
	check("no program", library, "could not read Go build info")
	check("another package", build("other", "../other"), "it is example.test/tool/cmd/other")
	check("build tags", build("tagged", "-tags", "sidecar_testhooks", "."), "sidecar_testhooks")

	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(library, later, later); err != nil {
		t.Fatal(err)
	}
	check("a library's file changed since", program, "library.go changed at")
	write(library, "package library\n\nconst Name = \"library\"\n")
	write(table, `{"hosts":["another table"]}`)
	check("another table built in", program, "it holds another table.json")
	write(table, hosts)
	check("the source as it was", program, "")
}
