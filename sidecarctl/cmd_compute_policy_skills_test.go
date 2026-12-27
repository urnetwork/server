// Tests of the Featured list's two commands: the daily review of the scan bundle, and the list built from reviewed
// candidates.

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The day every reading, read and scan of these tests is of.
var testFeaturedDay = time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)

// The commands' settings, at the tests' day.
func testFeaturedSettings() *computePolicyCommandSettings {
	settings := defaultComputePolicyCommandSettings()
	settings.clock = sidecartest.NewFakeClock(testFeaturedDay)
	return settings
}

// The daily review prints its queue only for a whole bundle within the bound, and nothing of a bad one. Production has
// no verified entries during the permission hold.
func TestFeaturedScanCommand(t *testing.T) {
	pins, err := sidecar.ProgramFeaturedSources()
	if err != nil || len(pins) != 0 {
		t.Fatal("unexpected release evidence")
	}
	settings := testFeaturedSettings()
	settings.scanMaxInputByteCount = 2
	var out bytes.Buffer
	if err := reviewFeaturedSkills(strings.NewReader("[]"), &out, pins, settings); err != nil || out.String() != "[]\n" {
		t.Fatalf("empty release %v", err)
	}
	out.Reset()
	for _, bad := range []string{"[] ", "{}"} {
		if err := reviewFeaturedSkills(strings.NewReader(bad), &out, pins, settings); !errors.Is(err, sidecar.ErrProgramFeaturedScan) || out.Len() != 0 {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if err := runComputePolicyReviewSkills([]string{"remote"}, &out); err == nil {
		t.Fatal("unexpected caller input")
	}
}

// A repository's archive with one skill under a licence.
func testFeaturedArchive(t *testing.T, root string) []byte {
	t.Helper()
	var out bytes.Buffer
	zipped := gzip.NewWriter(&out)
	files := tar.NewWriter(zipped)
	for _, file := range [][2]string{
		{"LICENSE", "MIT License\n"},
		{"skills/fixture/SKILL.md", "---\nname: fixture\ndescription: A fixture.\n---\n\nUse plain words.\n"},
	} {
		if err := files.WriteHeader(&tar.Header{Name: root + "/" + file[0], Mode: 0o644, Size: int64(len(file[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := files.Write([]byte(file[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(files.Close(), zipped.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// The release's builder prints each refusal by its gate and writes the list once; a review with a field it doesn't know
// writes nothing. Every name, reading and scan here is synthetic.
func TestFeaturedSkillsCommand(t *testing.T) {
	archives := t.TempDir()
	commit := strings.Repeat("a", 40)
	if err := os.WriteFile(filepath.Join(archives, commit+".tar.gz"), testFeaturedArchive(t, "superpowers-"+commit), 0o600); err != nil {
		t.Fatal(err)
	}
	reader := sidecar.ProgramFeaturedReader{By: "A reviewer", On: "2026-12-17"}
	data, err := json.Marshal([]*sidecar.ProgramFeaturedCandidate{{
		Skill: sidecar.ProgramFeaturedSkill{Name: "superpowers", Repo: "obra/superpowers", Commit: commit, Date: "2026-12-10", Category: "Engineering",
			Summary: "Fixture", Detail: "Use this fixture.", Commands: map[string]string{"/fixture": "Runs the fixture."},
			Folders: []sidecar.ProgramFeaturedFolder{{Path: "skills/fixture", Attribution: "Test authors"}}, Harness: "codex",
			Hosts: []string{}, Setup: []sidecar.ProgramFeaturedTool{}, Sites: []string{}, RepoBinding: "none", ReadOn: "2026-12-17", Stars: 1, Installs: 1},
		First: "2025-01-01", Owner: &reader, PermissionSha256: strings.Repeat("5e", 32),
	}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "featured.json")
	args := []string{path, "--release=2026.12.18-1", "--archives=" + archives}
	var out bytes.Buffer
	if err := featureSkills(args, bytes.NewReader(bytes.Replace(data, []byte(`"first"`), []byte(`"frist"`), 1)), testFeaturedSettings(), &out); err == nil || out.Len() != 0 {
		t.Fatalf("a review with an unknown field: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused review wrote a list: %v", err)
	}
	if err := featureSkills(args, bytes.NewReader(data), testFeaturedSettings(), &out); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"at the content gate: no person's read of skills/fixture/SKILL.md", "at the pinned gate: the mcp scanner didn't run"} {
		if !strings.Contains(out.String(), "refused superpowers (obra/superpowers) "+line) {
			t.Fatalf("%q isn't in %s", line, out.String())
		}
	}
	if list, err := os.ReadFile(path); err != nil || string(list) != "[]" {
		t.Fatalf("the list is %s: %v", list, err)
	}
	if err := featureSkills(args, bytes.NewReader(data), testFeaturedSettings(), &out); err == nil {
		t.Fatal("a list was written over another")
	}
}
