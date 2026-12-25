// Suites run in a sibling's own checkout leave ignored files there: test
// binaries, profiles, installed packages. HEAD says nothing about an ignored
// file, so one that go reads alters the reviewed graph unseen, and one that go
// never reads alters nothing. go list tells them apart.
package sourcegraph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// The fields of a go list package that name what go reads for it.
type sourcePackage struct {
	Dir        string
	ImportPath string
	DepOnly    bool
	Module     *struct {
		Path string
		Dir  string
		Main bool
	}

	GoFiles           []string
	CgoFiles          []string
	CFiles            []string
	CXXFiles          []string
	MFiles            []string
	HFiles            []string
	FFiles            []string
	SFiles            []string
	SwigFiles         []string
	SwigCXXFiles      []string
	SysoFiles         []string
	EmbedFiles        []string
	IgnoredGoFiles    []string
	IgnoredOtherFiles []string

	TestGoFiles     []string
	TestEmbedFiles  []string
	XTestGoFiles    []string
	XTestEmbedFiles []string
}

const sourcePackageFields = "Dir,ImportPath,DepOnly,Module," +
	"GoFiles,CgoFiles,CFiles,CXXFiles,MFiles,HFiles,FFiles,SFiles,SwigFiles,SwigCXXFiles,SysoFiles,EmbedFiles,IgnoredGoFiles,IgnoredOtherFiles," +
	"TestGoFiles,TestEmbedFiles,XTestGoFiles,XTestEmbedFiles"

// The package's files that a build or test reads, relative to Dir. Test files
// count only where the package itself is under test. A file that build
// constraints exclude here counts, as a build for another platform reads it.
func (self *sourcePackage) files() []string {
	files := slices.Concat(self.GoFiles, self.CgoFiles, self.CFiles, self.CXXFiles, self.MFiles, self.HFiles, self.FFiles,
		self.SFiles, self.SwigFiles, self.SwigCXXFiles, self.SysoFiles, self.EmbedFiles, self.IgnoredOtherFiles)
	for _, name := range self.IgnoredGoFiles {
		if !self.DepOnly || !strings.HasSuffix(name, "_test.go") {
			files = append(files, name)
		}
	}
	if !self.DepOnly {
		files = slices.Concat(files, self.TestGoFiles, self.TestEmbedFiles, self.XTestGoFiles, self.XTestEmbedFiles)
	}
	return files
}

// Every module file that go reads to build and test packages in directory,
// each with the package that reads it. Paths are below their module's resolved
// directory, so a symlinked sibling's files have the names git gives them.
func sourceInputs(ctx context.Context, directory string, packages ...string) (map[string]string, error) {
	arguments := append([]string{"list", "-mod=readonly", "-deps", "-test", "-json=" + sourcePackageFields}, packages...)
	command := exec.CommandContext(ctx, "go", arguments...)
	command.Dir = directory
	// cgo stays as the suite has it
	command.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=readonly", "GOPROXY=off", "GOSUMDB=off")
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s in %s: %w: %s", strings.Join(packages, " "), directory, err, bytes.TrimSpace(stderr.Bytes()))
	}
	inputs := map[string]string{}
	resolvedModules := map[string]string{}
	decoder := json.NewDecoder(bytes.NewReader(output))
	for {
		var listed sourcePackage
		if err := decoder.Decode(&listed); errors.Is(err, io.EOF) {
			return inputs, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode go list %s in %s: %w", strings.Join(packages, " "), directory, err)
		}
		// the standard library
		if listed.Module == nil {
			continue
		}
		module, ok := resolvedModules[listed.Module.Dir]
		if !ok {
			if module, err = filepath.EvalSymlinks(listed.Module.Dir); err != nil {
				return nil, err
			}
			resolvedModules[listed.Module.Dir] = module
			inputs[filepath.Join(module, "go.mod")] = "module " + listed.Module.Path
			// go checks sums against the main module's only
			if listed.Module.Main {
				inputs[filepath.Join(module, "go.sum")] = "module " + listed.Module.Path
			}
		}
		within, err := filepath.Rel(listed.Module.Dir, listed.Dir)
		if err != nil {
			return nil, err
		}
		// less the test binary a package is rebuilt for
		importPath, _, _ := strings.Cut(listed.ImportPath, " ")
		for _, name := range listed.files() {
			path := filepath.Join(module, within, filepath.FromSlash(name))
			if _, ok := inputs[path]; !ok {
				inputs[path] = importPath
			}
		}
	}
}

// One listing of server's packages, about ten seconds, answers for every
// sibling.
var serverSourceInputs = sync.OnceValues(func() (map[string]string, error) {
	server, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return nil, err
	}
	return sourceInputs(context.Background(), server, "./...")
})

// A line for each input in checkout that git ignores, by its own name or by
// that of a directory above it, and the package that reads it.
func ignoredSourceInputs(checkout string, ignored map[string]bool, inputs map[string]string) []string {
	var lines []string
	for _, path := range slices.Sorted(maps.Keys(inputs)) {
		name, err := filepath.Rel(checkout, path)
		if err != nil || !filepath.IsLocal(name) {
			continue
		}
		for within := name; within != "."; within = filepath.Dir(within) {
			if ignored[within] {
				lines = append(lines, fmt.Sprintf("!! %s, read by %s", filepath.ToSlash(name), inputs[path]))
				break
			}
		}
	}
	return lines
}
