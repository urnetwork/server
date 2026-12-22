//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-13: the bench's one trial of Harness2 itself (DESIGN-COMPUTE §31.14.1, D-HIMP-6). The trial was never built and
// Harness2's release is no part of this repository, so what can be held today is that nothing of it ships: neither the
// image nor ur is made from it. The bench's own search, which took its ideas, is tested beside its code
// (sidecar/sidecartest/conformance/harnessbench/search).
package sidecare2e

import (
	"debug/buildinfo"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// Harness2's name as a module, a package or a path would carry it.
var himp13Harness2 = regexp.MustCompile(`(?i)harness2\b`)

func TestE2eUserHimp13(t *testing.T) {
	source := himp12Source(t)
	read := 0
	for _, root := range []string{"enclave/image", "enclave/container"} {
		if err := filepath.WalkDir(filepath.Join(source, root), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			text, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			read += 1
			if himp13Harness2.Match(text) || himp13Harness2.MatchString(entry.Name()) {
				t.Errorf("the enclave image is made from Harness2: %s", path)
			}
			return nil
		}); err != nil {
			t.Fatalf("read the image recipe: %v", err)
		}
	}
	if read == 0 {
		t.Error("the image recipe holds no file")
	}
	for _, module := range []string{"go.mod", "cli/go.mod"} {
		if text, err := os.ReadFile(filepath.Join(source, module)); err != nil || himp13Harness2.Match(text) {
			t.Errorf("%s requires Harness2, or does not read: %v", module, err)
		}
	}
	if executable := os.Getenv("UR_START3_CLI"); executable != "" {
		info, err := buildinfo.ReadFile(executable)
		if err != nil {
			t.Fatalf("read what ur was built from: %v", err)
		}
		for _, module := range info.Deps {
			if himp13Harness2.MatchString(module.Path) {
				t.Errorf("ur was built with %s", module.Path)
			}
		}
	}
	if t.Failed() {
		return
	}
	t.Skip("not run: the trial needs Harness2's release at commit 6868817, which is not in the repository or its caches and which " +
		"no test may download, and the bench's adapter of its five methods (surface, materialise, execute, read_trajectory, " +
		"preflight) for ur harness with a report that names a candidate's source, none of which is built")
}
