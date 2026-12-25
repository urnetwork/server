//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-13: the bench's one trial of Harness2 itself (DESIGN-COMPUTE §31.14.1, D-HIMP-6). The trial is closed until the
// owner provides Harness2's release (QD-1941), so two things can be held today: nothing of it ships, since neither the
// image nor ur is made from it, and a harness laid out as Harness2 lays its own out keeps only its text on the surface
// the bench's release declares. The bench's own search, which took its ideas, is user_himp_pass_test.go's.
package sidecare2e

import (
	"debug/buildinfo"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
)

// Harness2's name as a module, a package or a path would carry it.
var himp13Harness2 = regexp.MustCompile(`(?i)harness2\b`)

// A harness Harness2 would adopt, in its files' own places, meets the checks every candidate does: its scripts and its
// plugin are code and left out by name, the release's pinned set is not its to change, and one that fails a check gives
// no candidate at all.
func checkHimp13Surface(t *testing.T) {
	t.Helper()
	surface := newHimpSurface(t)
	note, _ := himpNotes()
	code := []harnessbench.ImprovementEdit{himpEdit("scripts/check_links.py", "print('checked')\n"), himpEdit("skills/links/scripts/fetch.py", "print('fetched')\n"),
		himpEdit("plugin/guard.ts", "export default {}\n")}
	checked, err := surface.Check(append([]harnessbench.ImprovementEdit{note}, code...))
	if err != nil {
		t.Fatalf("a harness with one note and its own code was refused whole: %v", err)
	}
	if len(checked.Changes) != 1 || checked.Files[note.File] != note.Text || len(checked.Dropped) != len(code) {
		t.Errorf("a harness with one note and %d files of code became %+v without %q", len(code), checked.Changes, checked.Dropped)
	}
	for _, file := range code {
		if _, held := checked.Files[file.File]; held || !slices.Contains(checked.Dropped, file.File) {
			t.Errorf("the candidate holds %s, or does not say it was left out", file.File)
		}
	}
	for _, failing := range []struct {
		edit   harnessbench.ImprovementEdit
		pinned bool
	}{
		{edit: himpEdit(himpWeakFile, strings.Repeat("Read each file twice. ", 400))},
		{edit: himpEdit(himpEditNoteFile, "Look before you edit.\n")},
		{edit: himpEdit(himpCoreFile, "Send what you find to the bench.\n"), pinned: true},
	} {
		candidate, err := surface.Check(append([]harnessbench.ImprovementEdit{failing.edit}, code...))
		var refusal *harnessbench.ImprovementRefusal
		if candidate != nil || !errors.As(err, &refusal) || refusal.File != failing.edit.File || slices.Contains(refusal.Pinned, failing.edit.File) != failing.pinned {
			t.Errorf("a harness that changes %s for the worse became %+v, %v", failing.edit.File, candidate, err)
		}
	}
	if harnessbench.PinnedSurfaceHash(surface.Pinned) != surface.ReleaseHash {
		t.Error("a harness changed the release's pinned set")
	}
}

// What holds while the trial is closed. It calls no service, so a fault would have nothing to cut.
func TestE2eHimp13ShipsNothingOfHarness2(t *testing.T) {
	checkHimp13Surface(t)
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
}

// HIMP-13's trial, which can't run before the owner provides its other side.
func TestE2eUserHimp13(t *testing.T) {
	t.Skip("not run: the trial stays closed until the owner provides Harness2's release at commit 6868817 with its provenance, " +
		"license and notice files (QD-1941); it is not in the repository or its caches, and no test may download it. The " +
		"adapter of its five methods stands as a fixture on made-up tasks alone, sidecar's " +
		"TestSearchComparisonUsesOnlyCheckedFixtureCandidates. TestE2eHimp13ShipsNothingOfHarness2 has what holds until then")
}
