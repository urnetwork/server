// A policy builder reads public measurements only through the owner input path.
package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// Synthetic results of one bench release: a whole committed task set, and one cell of it whose every run failed.
func testComputePolicyResults() sidecar.PickerResults {
	cell := sidecar.PickerMeasurement{
		Task: sidecar.PickerFiles, Combination: "fixture", Bench: "test", Date: "2026-12-01",
		Worker: sidecar.PickerSetup{Provider: "fixture", Serving: "test", Quantization: "q4", Effort: "high", Strength: "strong"},
	}
	results := sidecar.PickerResults{Bench: cell.Bench}
	for _, task := range sidecar.PickerTasks() {
		for taskIndex := range sidecar.DefaultPickerSettings().TaskCount {
			id := fmt.Sprintf("%s-%d", task, taskIndex)
			results.Commitments = append(results.Commitments, sidecar.PickerCommitment{
				Task: task, Id: id, Digest: fmt.Sprintf("%064x", len(results.Commitments)+1),
			})
			if task != cell.Task {
				continue
			}
			for round := range sidecar.DefaultPickerSettings().RoundCount {
				cell.Trials = append(cell.Trials, sidecar.PickerTrial{
					TaskId: id, Round: int64(round + 1), BudgetNanoUsd: 1_000_000_000,
					Counts: sidecar.PickerCounts{Worker: sidecar.PickerUsage{Tokens: sidecar.PickerClasses{Fresh: 10}}, ElapsedMs: 25},
				})
			}
		}
	}
	results.Cells = []sidecar.PickerMeasurement{cell}
	return results
}

// The operator can import a measured cell without touching the sitting's other changes.
// No published score or price can be smuggled into a release with the counts.
func TestComputePolicyPickerTags(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	previous := world.publishFirst(t)
	results := testComputePolicyResults()
	document, err := json.Marshal(results)
	if err != nil {
		t.Fatal(err)
	}
	tags := world.writeChanges(t, "tags.json", string(document))
	path := filepath.Join(world.directory, "work-2.json")
	out := world.must(t, "build", path, "--previous="+previous, "--tags="+tags)
	var policy struct {
		Tags sidecar.PickerResults `json:"tags"`
	}
	if err := json.Unmarshal(testComputePolicyRead(t, path), &policy); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "tags replaced with 1 measured cells") || !reflect.DeepEqual(policy.Tags, results) {
		t.Fatalf("missing measurements in output or policy %q", out)
	}
	changes := world.writeChanges(t, "also-tags.json", fmt.Sprintf(`{"tags":%s}`, document))
	refused := filepath.Join(world.directory, "refused.json")
	if _, err := world.run("build", refused, "--previous="+previous, "--changes="+changes, "--tags="+tags); err == nil || !strings.Contains(err.Error(), "either --tags") || testComputePolicyExists(refused) {
		t.Fatalf("ambiguous input: %v", err)
	}
	bad := world.writeChanges(t, "wrong.json", `{"price":1,"multiple":2,`+string(document[1:]))
	if _, err := world.run("build", refused, "--previous="+previous, "--tags="+bad); err == nil || !strings.Contains(err.Error(), "invalid --tags") || testComputePolicyExists(refused) {
		t.Fatalf("accepted a supplied price or multiple: %v", err)
	}
}
