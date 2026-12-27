// The picker's two public files in cmd_compute_policy_test.go's world: a release's projections and a measurement's
// results signed in a sitting with the test release keys, and checked by `sidecarctl compute tags verify` as a reader
// checks them.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// Runs compute tags verify with the world's settings.
func (self *testComputePolicyWorld) verifyTags(args ...string) (string, error) {
	out := &bytes.Buffer{}
	err := runComputeTagsVerifyWithSettings(args, self.settings, out)
	return out.String(), err
}

// A synthetic release's projections, as the harness bench writes them.
func testComputeTagsProjections(t *testing.T) []byte {
	t.Helper()
	price := sidecar.PickerClasses{Fresh: 100, Output: 500}
	document, err := json.Marshal(sidecar.PickerRelease{
		Version: "fixture", Analysis: "v3.1", Baseline: "reference", BaselineName: "Opus 5.5",
		BaselineSetup: sidecar.PickerSetup{Provider: "test", Serving: "one", Quantization: "fixture", Effort: "high", Strength: "strong"},
		PriceDate:     "2026-12-01", PriceSource: "fixture", Rates: sidecar.PickerReferenceRates(price, 100_000_000),
		Models:      []sidecar.PickerModel{{Id: "reference", Provider: "test", Serving: "one", Route: "direct", Price: sidecar.PickerPrice{NanoUsd: price}}},
		Projections: []sidecar.PickerProjection{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// PICK-15. Both public files are signed in one sitting, beside a policy's tickets or alone, and verify for whoever pins
// the release keys. One run's outcome changed before attach writes no signature, and changed afterwards does not verify. A
// signature is written once, and by the owner's keys alone.
func TestComputeTagsSignAndVerify(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	results, err := json.Marshal(testComputePolicyResults())
	if err != nil {
		t.Fatal(err)
	}
	turned := bytes.Replace(results, []byte(`"passed":false`), []byte(`"passed":true`), 1)
	if bytes.Equal(turned, results) {
		t.Fatal("the results hold no failed run to change")
	}
	documents := map[string][]byte{"results": results, "projections": testComputeTagsProjections(t)}
	flags := []string{}
	for kind, document := range documents {
		flags = append(flags, "--"+kind+"="+world.writeChanges(t, "bench-"+kind+".json", string(document)))
	}
	for name, more := range map[string][]string{"sitting": nil, "sitting-with-tickets": {"--tickets=1"}} {
		directory := filepath.Join(world.directory, name)
		out := world.must(t, "sitting", append(append([]string{directory}, flags...), more...)...)
		attach := []string{directory, "--store=" + world.store}
		refused := func(when string) {
			t.Helper()
			if _, err := world.run("attach", attach...); err == nil {
				t.Errorf("%s: no refusal", when)
			}
			for kind := range documents {
				if testComputePolicyExists(filepath.Join(directory, kind+".json.sig")) {
					t.Fatalf("%s: the %s got a signature", when, kind)
				}
			}
		}
		for kind, document := range documents {
			if !strings.Contains(out, computePolicySha256(document)) {
				t.Errorf("the sitting does not say the %s' digest:\n%s", kind, out)
			}
			if out, err := world.verifyTags(kind, filepath.Join(directory, kind+".json")); err == nil {
				t.Errorf("unsigned %s verify: %s", kind, out)
			}
		}
		refused("no signature yet")
		world.signStatement(t, directory, world.otherKeys)
		refused("keys this build does not pin")
		world.signStatement(t, directory, world.builderKeys)
		refused("the build machine's keys")
		world.signStatement(t, directory, world.releaseKeys)
		path := filepath.Join(directory, "results.json")
		if err := os.WriteFile(path, turned, 0o644); err != nil {
			t.Fatal(err)
		}
		refused("results with one outcome changed after the sitting")
		if err := os.WriteFile(path, results, 0o644); err != nil {
			t.Fatal(err)
		}
		world.must(t, "attach", attach...)
		for kind, document := range documents {
			if out, err := world.verifyTags(kind, filepath.Join(directory, kind+".json")); err != nil || !strings.Contains(out, computePolicySha256(document)) {
				t.Errorf("verify the %s: %q, %v", kind, out, err)
			}
		}
		if out := world.must(t, "attach", attach...); strings.Count(out, "already holds this signature") != len(documents) {
			t.Errorf("attach again printed:\n%s", out)
		}
		if err := os.WriteFile(path, turned, 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := world.verifyTags("results", path); err == nil {
			t.Errorf("results with one outcome changed verify: %s", out)
		}
	}
}

// PICK-15. Nothing is put to be signed that a reader would not take or that names a staging-only identifier, nor
// without the operator's registry, nor for staging: no sitting is written.
func TestComputeTagsSignRefusals(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	results := testComputePolicyResults()
	document, err := json.Marshal(results)
	if err != nil {
		t.Fatal(err)
	}
	results.Cells[0].Worker.Provider = "Fixture-Registry-Entry"
	private, err := json.Marshal(results)
	if err != nil {
		t.Fatal(err)
	}
	good := world.writeChanges(t, "good.json", string(document))
	named := world.writeChanges(t, "named.json", string(private))
	priced := world.writeChanges(t, "priced.json", `{"multiple":2,`+string(document[1:]))
	directory := filepath.Join(world.directory, "sitting")
	refused := func(args ...string) error {
		t.Helper()
		_, err := world.run("sitting", append([]string{directory}, args...)...)
		if err == nil || testComputePolicyExists(directory) {
			t.Fatalf("a sitting of %q: %v", args, err)
		}
		return err
	}
	if err := refused("--results=" + named); !sidecar.IsComputePolicyProductionDenyText(err) {
		t.Errorf("results naming a staging-only identifier: %v", err)
	}
	if err := refused("--results=" + priced); !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) {
		t.Errorf("results with a tag supplied: %v", err)
	}
	if err := refused("--projections=" + good); !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) {
		t.Errorf("results as projections: %v", err)
	}
	usageErr := &sidecarctlUsageError{}
	if err := refused("--results="+good, "--staging"); !errors.As(err, &usageErr) {
		t.Errorf("a staging sitting: %v", err)
	}
	for _, args := range [][]string{{"policy", good}, {good}, {"results"}} {
		if _, err := world.verifyTags(args...); !errors.As(err, &usageErr) {
			t.Errorf("verify %q: %v", args, err)
		}
	}
	world.settings.productionDenyFile = ""
	refused("--results=" + good)
}
