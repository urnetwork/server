// Explicit producer selection must not silently rewrite historical authority.
package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/urnetwork/server/model"
)

// The explicit release is the actual tracked producer with the helpers that
// came after the historical release. Selection must authenticate those bytes
// without changing defaults.
func TestRoundBaselineExplicitPrivateProbeV2ReleaseMatchesTrackedProducer(t *testing.T) {
	coverage := model.DefaultCompetitionWorkCoveragePolicy()
	config := roundBaselinePreparationConfig{ReleaseKind: roundBaselinePrivateProbeV2Release, G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork, WorkCoveragePolicy: &coverage}
	dependencies, program, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil || program != "prepare-round-baseline-work-coverage.sh" {
		t.Fatal("explicit producer refused", err)
	}
	content, err := os.ReadFile(filepath.Join("..", "connect", "sim-latency", "evaluator", "container", "evaluator-work-coverage.sh"))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	actual := hex.EncodeToString(digest[:])
	if dependencies["evaluator-work-coverage.sh"] != actual {
		t.Fatal("new release does not authenticate the actual tracked control producer")
	}
	// The twelve-repository release widened these after this one was sealed. The
	// tree holds that release's bytes, and its own inventory pins them.
	widened := map[string]bool{"build-submission.sh": true, "prepare-evaluation-source.sh": true, "Dockerfile.submission": true}
	widenedDependencies := roundBaselineSidecarDependencyDigests()
	for name, expected := range dependencies {
		// The two compiled patch-helper files have separately sealed build
		// identities; every textual dependency is checked against its source.
		if name == "competitionpatch" || name == "competitionpatch.sha256" {
			continue
		}
		asset, err := os.ReadFile(filepath.Join("..", "connect", "sim-latency", "evaluator", "container", name))
		if err != nil {
			t.Fatal(name, err)
		}
		hash := sha256.Sum256(asset)
		if widened[name] {
			if widenedDependencies[name] == expected {
				t.Fatal("a widened helper kept the sealed release's bytes", name)
			}
			expected = widenedDependencies[name]
		}
		if hex.EncodeToString(hash[:]) != expected {
			t.Fatal("new producer release dependency differs from tracked source", name)
		}
	}
	config.ReleaseKind = ""
	historical, _, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil || !reflect.DeepEqual(historical, roundBaselineWorkCoverageDependencyDigests()) {
		t.Fatal("historical release authority changed", err)
	}
	// both name the tree's producer (QD-875), and the historical release keeps
	// its own helpers
	if historical["evaluator-work-coverage.sh"] != actual {
		t.Fatal("the historical release does not name the qualified producer")
	}
	for _, name := range []string{"docker-id-map.sh", "retain-failure-evidence.sh", "build-submission.sh", "prepare-evaluation-source.sh", "competitionpatch"} {
		if historical[name] == "" || historical[name] == dependencies[name] {
			t.Fatal("the explicit release's helper reached the historical one", name)
		}
	}
	dependencies["evaluator-work-coverage.sh"] = "changed"
	config.ReleaseKind = roundBaselinePrivateProbeV2Release
	fresh, _, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil || fresh["evaluator-work-coverage.sh"] != actual {
		t.Fatal("one caller mutated another release inventory", err)
	}
}

// The second private probe release pins the four helpers the private
// subevaluation corrections changed after the first was sealed, the ownership
// library they source and a freshly built validator. The first release keeps
// every sealed byte, and nothing else differs between the two.
func TestRoundBaselinePrivateProbeV2ReleasePreservesPrivateProbeInventory(t *testing.T) {
	coverage := model.DefaultCompetitionWorkCoveragePolicy()
	config := roundBaselinePreparationConfig{ReleaseKind: roundBaselinePrivateProbeRelease, G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork, WorkCoveragePolicy: &coverage}
	previous, _, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil {
		t.Fatal("previous private probe release refused", err)
	}
	sealed := map[string]string{
		"docker-id-map.sh":             "23f0122b6842e6f0fa983d82d3c94e598c94fa2e28675b32bef0821df2950066",
		"build-submission.sh":          "7cd460da98c5014e1acd85072e5de9000390acaeb39dc3ca7a783d531cb1bddd",
		"prepare-evaluation-source.sh": "e53d989b3ef2ee2854380768558ed7acf20a35af8a985ec81edbfa63790cdd92",
		"retain-failure-evidence.sh":   "3aeea5ceaabe938da85e61ed7793ef25a514d91259e25f2664a7f3bbbe778521",
		"competitionpatch":             "45f20ba5a1272216596159a28a0f4227caae2349150359c3144285309661b9b1",
		"competitionpatch.sha256":      "5495244d334d9aa8fdf5ff8e0d42672fbb21ea78b82b624f069989e7801fab53",
	}
	for name, digest := range sealed {
		if previous[name] != digest {
			t.Fatal("previous private probe authority changed", name)
		}
	}
	if _, pinned := previous["subevaluation-ownership.sh"]; pinned {
		t.Fatal("previous private probe release gained a dependency")
	}
	config.ReleaseKind = roundBaselinePrivateProbeV2Release
	current, _, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil {
		t.Fatal("second private probe release refused", err)
	}
	// the pin file holds the validator's lowercase SHA-256 and a newline
	pinFile := sha256.Sum256([]byte(current["competitionpatch"] + "\n"))
	if current["competitionpatch.sha256"] != hex.EncodeToString(pinFile[:]) {
		t.Fatal("second private probe validator pin file does not name its validator")
	}
	if current["subevaluation-ownership.sh"] == "" {
		t.Fatal("second private probe release omitted the ownership library its helpers source")
	}
	for name := range sealed {
		if current[name] == previous[name] {
			t.Fatal("second private probe release kept a first-release pin", name)
		}
		delete(previous, name)
		delete(current, name)
	}
	delete(current, "subevaluation-ownership.sh")
	if !reflect.DeepEqual(previous, current) {
		t.Fatal("second private probe release changed an unrelated dependency")
	}
}

// A private probe correction cannot reinterpret already sealed release bytes.
func TestRoundBaselinePrivateProbeReleasePreservesImageBranchInventory(t *testing.T) {
	coverage := model.DefaultCompetitionWorkCoveragePolicy()
	config := roundBaselinePreparationConfig{ReleaseKind: roundBaselineImageBranchesRelease, G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork, WorkCoveragePolicy: &coverage}
	previous, _, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil || previous["docker-id-map.sh"] != "ecf319fccdd00a2ab76871ec0a29693abca83e3a99ee1ee5c508bc1b076d96a0" {
		t.Fatal("previous probe authority changed", err)
	}
	config.ReleaseKind = roundBaselinePrivateProbeRelease
	current, _, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil || current["docker-id-map.sh"] == previous["docker-id-map.sh"] {
		t.Fatal("private probe correction not explicitly selected", err)
	}
	delete(previous, "docker-id-map.sh")
	delete(current, "docker-id-map.sh")
	if !reflect.DeepEqual(previous, current) {
		t.Fatal("private probe correction changed an unrelated dependency")
	}
}

// The previous explicit release retains its original Dockerfile pin. A new
// metadata preparation step cannot silently change a sealed old inventory.
func TestRoundBaselineImageBranchReleasePreservesFixtureInventory(t *testing.T) {
	coverage := model.DefaultCompetitionWorkCoveragePolicy()
	config := roundBaselinePreparationConfig{ReleaseKind: roundBaselineLocalFixturesRelease, G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork, WorkCoveragePolicy: &coverage}
	previous, _, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil || previous["Dockerfile.submission"] != "255d1827494c22482bb851323ee13d8ee03fb407fbf40348531b7d2ec32fc034" {
		t.Fatal("previous explicit producer was reinterpreted", err)
	}
	config.ReleaseKind = roundBaselineImageBranchesRelease
	current, _, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil || current["Dockerfile.submission"] == previous["Dockerfile.submission"] {
		t.Fatal("new release lost its explicit changed asset", err)
	}
	delete(current, "Dockerfile.submission")
	delete(previous, "Dockerfile.submission")
	if !reflect.DeepEqual(previous, current) {
		t.Fatal("image branch preparation changed another sealed dependency")
	}
}

// Unknown releases and using new coverage assets under old scoring refuse.
func TestRoundBaselineExplicitReleaseRejectsUnknownOrLegacyPolicy(t *testing.T) {
	coverage := model.DefaultCompetitionWorkCoveragePolicy()
	for _, config := range []roundBaselinePreparationConfig{
		{ReleaseKind: "synthetic-unknown/v1", G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork, WorkCoveragePolicy: &coverage},
		{ReleaseKind: roundBaselineLocalFixturesRelease, G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork},
		{ReleaseKind: roundBaselineLocalFixturesRelease, G2VolumePolicy: model.CompetitionG2VolumePolicyLegacy},
		{ReleaseKind: roundBaselineImageBranchesRelease, G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork},
		{ReleaseKind: roundBaselineImageBranchesRelease, G2VolumePolicy: model.CompetitionG2VolumePolicyLegacy},
		{ReleaseKind: roundBaselinePrivateProbeRelease, G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork},
		{ReleaseKind: roundBaselinePrivateProbeRelease, G2VolumePolicy: model.CompetitionG2VolumePolicyLegacy},
		{ReleaseKind: roundBaselinePrivateProbeV2Release, G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork},
		{ReleaseKind: roundBaselinePrivateProbeV2Release, G2VolumePolicy: model.CompetitionG2VolumePolicyLegacy},
	} {
		if _, _, err := roundBaselinePreparationConfiguredDependencies(config); err == nil {
			t.Fatal("unsupported producer/policy combination accepted")
		}
	}
}
