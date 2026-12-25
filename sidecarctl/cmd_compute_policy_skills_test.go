// compute policy review-skills' tests, over a made up release.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// The only inventory is a synthetic release. Tests never contact a public
// host, invoke a scanner or run a command from either revision.
func testFeaturedScan(t *testing.T) (sidecar.ProgramFeaturedSource, featuredObservation, time.Time) {
	t.Helper()
	day := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
	pin := sidecar.ProgramFeaturedSource{Name: "fixture", Repository: "example/review", Commit: strings.Repeat("b", 40)}
	files := []featuredLeaf{
		{Path: "LICENSE", Mode: "100644", Sha256: computePolicySha256([]byte("MIT License\n"))},
		{Path: "skills/fixture/SKILL.md", Mode: "100644", Sha256: computePolicySha256([]byte("Test skill\n"))},
		{Path: "skills/fixture/tools/check", Mode: "100755", Sha256: computePolicySha256([]byte("Test executable\n"))},
	}
	pin.TreeSha256 = "1c2544033a687e079ac84c54e75717bc7eaa8718426621d7f706b8b6beebb74b"
	entry := featuredObservation{Name: pin.Name, Repository: pin.Repository, Date: day.Format(time.DateOnly), DefaultCommit: pin.Commit,
		Pinned: files, Current: append([]featuredLeaf{}, files...), Signals: []string{}}
	for _, name := range []string{"mcp", "skills"} {
		entry.Scans = append(entry.Scans, featuredFinding{Scanner: name, Version: "fixture-1", Date: entry.Date, Commit: pin.Commit, TreeSha256: pin.TreeSha256})
	}
	return pin, entry, day
}

// A day's scan names what changed since the pin, and nothing where nothing did.
func TestFeaturedScanDailyDiff(t *testing.T) {
	pin, entry, day := testFeaturedScan(t)
	run := func() []featuredReviewItem {
		t.Helper()
		data, err := json.Marshal([]featuredObservation{entry})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := reviewFeaturedSkills(bytes.NewReader(data), &out, []sidecar.ProgramFeaturedSource{pin}, day, int64(len(data))); err != nil {
			t.Fatal(err)
		}
		var result []featuredReviewItem
		if json.Unmarshal(out.Bytes(), &result) != nil || result == nil {
			t.Fatal("incomplete review")
		}
		return result
	}
	if len(run()) != 0 {
		t.Fatal("unchanged entry")
	}
	entry.DefaultCommit = strings.Repeat("a", 40)
	entry.Current[0].Sha256 = computePolicySha256([]byte("different"))
	if got := run(); len(got) != 1 || got[0].Reason != "" || !got[0].LicenceChanged || len(got[0].Changed) != 1 || got[0].Changed[0] != "LICENSE" {
		t.Fatalf("licence triggered action %v", got)
	}
	entry.Scans[0].Security = true
	if got := run(); len(got) != 1 || got[0].Reason != "security" || got[0].Pin != pin.Commit || !got[0].LicenceChanged {
		t.Fatalf("missing pinned advisory %v", got)
	}
	entry.Scans[0].Security = false
	for _, signal := range []string{"new-binary", "new-install-script", "advisory", "popularity-jump", "look-alikes", "directory-removal", "owner-changed", "renamed", "dead-repository"} {
		entry.Signals = []string{signal}
		expected := "security"
		if signal == "owner-changed" || signal == "renamed" {
			expected = "ownership"
		}
		if signal == "dead-repository" {
			entry.DefaultCommit = ""
			entry.Current = []featuredLeaf{}
			expected = signal
		}
		if got := run(); len(got) != 1 || got[0].Reason != expected {
			t.Fatalf("%s %v", signal, got)
		}
	}
}

// Reject invalid or incomplete evidence before printing even a partial queue.
func TestFeaturedScanRefusesIncomplete(t *testing.T) {
	for name, change := range map[string]func(*featuredObservation){
		"other source":        func(e *featuredObservation) { e.Repository = "other/review" },
		"other commit":        func(e *featuredObservation) { e.Scans[0].Commit = strings.Repeat("1", 40) },
		"stale scanner":       func(e *featuredObservation) { e.Scans[0].Date = "2026-12-17" },
		"missing scanner":     func(e *featuredObservation) { e.Scans = e.Scans[:1] },
		"duplicate scanner":   func(e *featuredObservation) { e.Scans[0] = e.Scans[1] },
		"wrong pinned tree":   func(e *featuredObservation) { e.Pinned[2].Mode = "100644" },
		"unexpected drift":    func(e *featuredObservation) { e.Current[2].Mode = "100644" },
		"missing head":        func(e *featuredObservation) { e.Current = nil },
		"licence signal":      func(e *featuredObservation) { e.Signals = []string{"licence"} },
		"duplicate path":      func(e *featuredObservation) { e.Current = append(e.Current, e.Current[2]) },
		"invalid path":        func(e *featuredObservation) { e.Current[1].Path = "../repo" },
		"surviving dead head": func(e *featuredObservation) { e.Signals = []string{"dead-repository"} },
	} {
		pin, entry, day := testFeaturedScan(t)
		change(&entry)
		data, err := json.Marshal([]featuredObservation{entry})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := reviewFeaturedSkills(bytes.NewReader(data), &out, []sidecar.ProgramFeaturedSource{pin}, day, int64(len(data))); !errors.Is(err, errFeaturedScan) || out.Len() != 0 {
			t.Errorf("%s %v", name, err)
		}
	}
	pin, entry, day := testFeaturedScan(t)
	data, err := json.Marshal([]featuredObservation{entry})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{
		[]byte("null"), []byte("[]"),
		bytes.Replace(data, []byte("{"), []byte(`{"member_id":"private",`), 1),
		bytes.Replace(data, []byte("{"), []byte(`{"name":"fixture",`), 1),
		append(data, []byte("[]")...),
	} {
		var out bytes.Buffer
		if err := reviewFeaturedSkills(bytes.NewReader(bad), &out, []sidecar.ProgramFeaturedSource{pin}, day, int64(len(bad))); err == nil || out.Len() != 0 {
			t.Error("accepted invalid evidence")
		}
	}
	if err := reviewFeaturedSkills(bytes.NewReader(data), &bytes.Buffer{}, []sidecar.ProgramFeaturedSource{pin}, day, int64(len(data)-1)); err == nil {
		t.Error("bound ignored")
	}
}

// Production has no verified entries during the permission hold.
func TestFeaturedScanPermissionHold(t *testing.T) {
	pins, err := sidecar.ProgramFeaturedSources()
	if err != nil || len(pins) != 0 {
		t.Fatal("unexpected release evidence")
	}
	var out bytes.Buffer
	if err := reviewFeaturedSkills(strings.NewReader("[]"), &out, pins, time.Time{}, 2); err != nil || out.String() != "[]\n" {
		t.Fatalf("empty release %v", err)
	}
	if err := runComputePolicyReviewSkills([]string{"remote"}, &out); err == nil {
		t.Fatal("unexpected caller input")
	}
}
