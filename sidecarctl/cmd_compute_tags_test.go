// `sidecarctl compute tags sign|verify` in cmd_compute_policy_test.go's world: a release's projections and a
// measurement's results signed with the test compute-policy key and checked as a reader checks them.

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

// Runs sign or verify with the world's settings.
func (self *testComputePolicyWorld) runTags(word string, args ...string) (string, error) {
	out := &bytes.Buffer{}
	run := runComputeTagsVerifyWithSettings
	if word == "sign" {
		run = runComputeTagsSignWithSettings
	}
	err := run(args, self.settings, out)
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

// PICK-15. Both public files are signed with the compute-policy key and verify for whoever pins the release key, and one
// run's outcome changed afterwards does not. A .sig is never written over.
func TestComputeTagsSignAndVerify(t *testing.T) {
	world := newTestComputePolicyWorld(t)
	results, err := json.Marshal(testComputePolicyResults())
	if err != nil {
		t.Fatal(err)
	}
	for kind, document := range map[string][]byte{"results": results, "projections": testComputeTagsProjections(t)} {
		path := world.writeChanges(t, kind+".json", string(document))
		if out, err := world.runTags("verify", kind, path); err == nil {
			t.Errorf("unsigned %s verify: %s", kind, out)
		}
		out, err := world.runTags("sign", kind, path, "--key="+world.policyCertificate)
		if err != nil || !strings.Contains(out, computePolicySha256(document)) {
			t.Fatalf("sign the %s: %q, %v", kind, out, err)
		}
		if out, err = world.runTags("verify", kind, path); err != nil || !strings.Contains(out, computePolicySha256(document)) {
			t.Errorf("verify the %s: %q, %v", kind, out, err)
		}
		signCount := world.signCount
		if _, err := world.runTags("sign", kind, path, "--key="+world.policyCertificate); err == nil || world.signCount != signCount {
			t.Errorf("signed the %s twice: %v", kind, err)
		}
	}
	path := filepath.Join(world.directory, "results.json")
	turned := bytes.Replace(results, []byte(`"passed":false`), []byte(`"passed":true`), 1)
	if bytes.Equal(turned, results) {
		t.Fatal("the results hold no failed run to change")
	}
	if err := os.WriteFile(path, turned, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := world.runTags("verify", "results", path); err == nil {
		t.Errorf("results with one outcome changed verify: %s", out)
	}
}

// PICK-15. Nothing is signed that a reader would not take, that names a staging-only identifier, or with a key the
// release key did not certify, and no signature is even asked for.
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
	if _, err := world.runTags("sign", "results", named, "--key="+world.policyCertificate); !sidecar.IsComputePolicyProductionDenyText(err) {
		t.Errorf("results naming a staging-only identifier: %v", err)
	}
	if _, err := world.runTags("sign", "results", priced, "--key="+world.policyCertificate); !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) {
		t.Errorf("results with a tag supplied: %v", err)
	}
	if _, err := world.runTags("sign", "projections", good, "--key="+world.policyCertificate); !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) {
		t.Errorf("results as projections: %v", err)
	}
	for _, certificate := range []string{world.stagingCertificate, world.uncertifiedCertificate} {
		if _, err := world.runTags("sign", "results", good, "--key="+certificate); !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) {
			t.Errorf("signed with %s: %v", filepath.Base(certificate), err)
		}
	}
	usageErr := &sidecarctlUsageError{}
	for _, args := range [][]string{{"results", good}, {"results", good, "--key=" + filepath.Join(world.directory, "keys", "holder")}, {"policy", good, "--key=" + world.policyCertificate}, {good}} {
		if _, err := world.runTags("sign", args...); !errors.As(err, &usageErr) {
			t.Errorf("sign %q: %v", args, err)
		}
	}
	world.settings.productionDenyFile = ""
	if _, err := world.runTags("sign", "results", good, "--key="+world.policyCertificate); err == nil {
		t.Error("signed without the operator's registry")
	}
	if world.signCount != 0 {
		t.Errorf("%d signatures were asked for", world.signCount)
	}
	for _, path := range []string{good, named, priced} {
		if testComputePolicyExists(path + ".sig") {
			t.Errorf("%s was signed", filepath.Base(path))
		}
	}
}
