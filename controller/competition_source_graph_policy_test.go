// The source graph selector routes a round to the evaluator release cut for its
// repositories. The three historical producers, their preparation programs and
// their pins stay byte for byte, save the controller's work-coverage pin, which
// the owner corrected to its file (QD-875), and no release authenticates
// another's control.
package controller

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func sourceGraphContainerFileSha256(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("..", "connect", "sim-latency", "evaluator", "container", name))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

// The line by which a preparation program checks its producer's bytes before
// it runs it.
var sourceGraphProducerPinPattern = regexp.MustCompile(`(?m)^    \[ "\$\(sha256sum -- "\$source" \| awk '\{print \$1\}'\)" = ([0-9a-f]{64}) \] \|\| return 1$`)

func sourceGraphPolicyCases() []struct {
	name     string
	policy   model.CompetitionG2VolumePolicy
	coverage *model.CompetitionWorkCoveragePolicy
} {
	coverage := model.DefaultCompetitionWorkCoveragePolicy()
	return []struct {
		name     string
		policy   model.CompetitionG2VolumePolicy
		coverage *model.CompetitionWorkCoveragePolicy
	}{
		{name: "legacy", policy: model.CompetitionG2VolumePolicyLegacy},
		{name: "minimum-work", policy: model.CompetitionG2VolumePolicyMinimumWork},
		{name: "work-coverage", policy: model.CompetitionG2VolumePolicyMinimumWork, coverage: &coverage},
	}
}

// Version-one controls must still authenticate: the programs of the ten
// repositories and the pins that name them are the bytes they were sealed at.
// Each producer's pin is its file in this tree, the bytes its preparation
// program checks. The work-coverage entry had been left at 484a9e2e when its
// file and program moved; the owner corrected it to the tree's file (QD-875).
// It moved once more with main's epoch 2 release, sealed at 5d2d9bef and
// 82b77832 (EPOCH2-BASELINE-PRODUCER-PREPARATION-2026-11-10.json).
// The explicit releases (roundBaselinePrivateProbeV2Release) name the same
// producer, so no release still takes the bytes before it.
func TestSourceGraphHistoricalProducersAndPinsAreUnchanged(t *testing.T) {
	for name, digest := range map[string]string{
		"evaluator.sh":                            "0cccda1d1dcc227f30fda800ddb9bbb28e29dd48cc62885da637fcd4eb4eb00b",
		"evaluator-minimum-work.sh":               "7780930d44ebc1df5d8f775a75c37aadb2048fc1b9386027615f3ce6b5fe56d4",
		"evaluator-work-coverage.sh":              "5d2d9bef902944eb6db166628dd8bc8adc57ce668f118efd493319af63aa8802",
		"prepare-round-baseline.sh":               "c3a7474685eb6e5aba141fa460c5ada2f5cfc8d8cbc543f2fe309720cb9e5428",
		"prepare-round-baseline-minimum-work.sh":  "ef49fbae0d821e5a72620d18c00a1ce422891e2a3962a0a13415c3c21573df9f",
		"prepare-round-baseline-work-coverage.sh": "82b77832b964b15ea696bc1d062b31f00d81b32c15939d00680ab781a3a8de14",
	} {
		if actual := sourceGraphContainerFileSha256(t, name); actual != digest {
			t.Errorf("historical program %s changed: %s", name, actual)
		}
	}
	wantPrograms := map[string][3]string{
		"legacy":        {"prepare-round-baseline.sh", "evaluator.sh", "0cccda1d1dcc227f30fda800ddb9bbb28e29dd48cc62885da637fcd4eb4eb00b"},
		"minimum-work":  {"prepare-round-baseline-minimum-work.sh", "evaluator-minimum-work.sh", "7780930d44ebc1df5d8f775a75c37aadb2048fc1b9386027615f3ce6b5fe56d4"},
		"work-coverage": {"prepare-round-baseline-work-coverage.sh", "evaluator-work-coverage.sh", "5d2d9bef902944eb6db166628dd8bc8adc57ce668f118efd493319af63aa8802"},
	}
	// The sealed v3 files every release of the ten runs beside its producer,
	// at that release's bytes; some of this tree's helpers have moved since.
	sealed := map[string]string{
		"network-boundary.sh":            "9ab82a9a8bb2272934461472509c15df4242f14859351dadd6dfcb2a1cd27cb7",
		"compose.yml":                    "f4ca3a5eedfd5f081fbb507fc0102fa03ce11c095b406bcc0f7dc0119b5e0464",
		"hash-local-mount.sh":            "94ee94b9cc42dfe2f7236d49cc24e26b7bd79e9b63c5d582315b7fd1878dcb86",
		"docker-id-map.sh":               "0babbcce2d286bf861827c9c11fa02d841d487b33c23765c96916ee1063d854c",
		"resource-boundary.sh":           "14909d09069d0ee329a2779796bf003b12765fa4fad435c0aeb784c316ccbd03",
		"retain-failure-evidence.sh":     "f3f119c06b12662c1f2d1dae433be40de7a7b222fc42f55aba8b75a3cd14c4d1",
		"postgres-init.sh":               "653b81b0fcf2fdaf4a3f4421a252a582484581e3a03463c0fad03186ee14d77c",
		"timeout-budget.sh":              "7f3298edaca3bd31f4e5a02d17fd88ccb66f961e9d8493d9b047426d8fab476d",
		"entrypoint.sh":                  "efbfe1a8dd8fb58b4fef8e57bea205e819dfdf21a85ec31d71d85365cf467758",
		"build-submission.sh":            "4a998275ffe94d322462ec9d7876af1ff288c3e8ba85f0c3278b4b512baa0172",
		"submission-builder-identity.sh": "1764b7a97f1f99d33aa201c7e721dcce37ed3f58c5aeed8c99b50644706b8c19",
		"prepare-evaluation-source.sh":   "a2445db1aa6e8655da12ca8ec810eda86c5e93df84801887c76ed490f232d4b6",
		"Dockerfile.submission":          "255d1827494c22482bb851323ee13d8ee03fb407fbf40348531b7d2ec32fc034",
		"competitionpatch":               "3d161d76bace48bff6536164a84f330b1618c82f319775b8551c19872b937e54",
		"competitionpatch.sha256":        "560358c0192972f71e715144289b8871fc4c3566d382cd30a9b7d3deb74c6df7",
	}
	for _, c := range sourceGraphPolicyCases() {
		historical, historicalProgram, err := roundBaselinePreparationPolicyDependencies(c.policy, c.coverage)
		if err != nil {
			t.Fatal(c.name, err)
		}
		selected, program, err := roundBaselinePreparationReleaseDependencies(model.CompetitionSourceGraphPolicyLegacy, c.policy, c.coverage)
		if err != nil || program != historicalProgram || !reflect.DeepEqual(selected, historical) {
			t.Fatalf("%s: omission did not select the historical release: %v", c.name, err)
		}
		want := wantPrograms[c.name]
		if program != want[0] || selected[want[1]] != want[2] || len(selected) != len(sealed)+1 {
			t.Errorf("%s: historical release is %s with %s=%s over %d files", c.name, program, want[1], selected[want[1]], len(selected))
		}
		current := selected[want[1]]
		if c.coverage != nil {
			explicit, explicitProgram, err := roundBaselinePreparationConfiguredDependencies(roundBaselinePreparationConfig{
				ReleaseKind: roundBaselinePrivateProbeV2Release, G2VolumePolicy: c.policy, WorkCoveragePolicy: c.coverage})
			if err != nil || explicitProgram != program || explicit[want[1]] != current {
				t.Fatalf("%s: the explicit release names another producer: %v", c.name, err)
			}
		}
		if actual := sourceGraphContainerFileSha256(t, want[1]); current != actual {
			t.Errorf("%s: %s is %s in this tree, pinned %s", c.name, want[1], actual, current)
		}
		content, err := os.ReadFile(filepath.Join("..", "connect", "sim-latency", "evaluator", "container", program))
		if err != nil {
			t.Fatal(err)
		}
		matches := sourceGraphProducerPinPattern.FindAllSubmatch(content, -1)
		if len(matches) != 1 || string(matches[0][1]) != current {
			t.Errorf("%s: %s does not check the producer bytes the controller pins", c.name, program)
		}
		for name, digest := range sealed {
			if selected[name] != digest {
				t.Errorf("%s: sealed v3 dependency %s was re-pinned to %s", c.name, name, selected[name])
			}
		}
		for name := range selected {
			if strings.Contains(name, "sidecar") {
				t.Errorf("%s: historical release names %s", c.name, name)
			}
		}
	}
}

// Each policy has its own producer of the twelve repositories, and the
// preparation program in this tree pins exactly that producer's bytes.
func TestSourceGraphSidecarReleasePinsItsOwnProducers(t *testing.T) {
	seenProducers, seenPrograms := map[string]bool{}, map[string]bool{}
	for _, c := range sourceGraphPolicyCases() {
		historical, historicalProgram, err := roundBaselinePreparationPolicyDependencies(c.policy, c.coverage)
		if err != nil {
			t.Fatal(c.name, err)
		}
		producer, digest, program, err := roundBaselineSidecarProducer(c.policy, c.coverage)
		if err != nil {
			t.Fatal(c.name, err)
		}
		if seenProducers[producer] || seenPrograms[program] || !strings.HasSuffix(producer, "-sidecar.sh") || !strings.HasSuffix(program, "-sidecar.sh") {
			t.Fatalf("%s: release %s / %s is not its own", c.name, producer, program)
		}
		seenProducers[producer], seenPrograms[program] = true, true
		if program == historicalProgram || historical[producer] != "" {
			t.Fatalf("%s: the sidecar release reuses a historical program", c.name)
		}
		for name, pinned := range historical {
			if pinned == digest {
				t.Fatalf("%s: the sidecar producer has the bytes of historical %s", c.name, name)
			}
		}
		if actual := sourceGraphContainerFileSha256(t, producer); actual != digest {
			t.Errorf("%s: %s is %s, pinned %s", c.name, producer, actual, digest)
		}
		content, err := os.ReadFile(filepath.Join("..", "connect", "sim-latency", "evaluator", "container", program))
		if err != nil {
			t.Fatal(err)
		}
		matches := sourceGraphProducerPinPattern.FindAllSubmatch(content, -1)
		if len(matches) != 1 || string(matches[0][1]) != digest {
			t.Errorf("%s: %s does not pin exactly its producer", c.name, program)
		}
		source := string(content)
		if strings.Count(source, `"$baseline_release/`+producer+`"`) != 1 || strings.Count(source, `.evaluation_policy.source_graph_policy == "sidecar/1"`) != 1 ||
			strings.Count(source, `source_graph_policy:"sidecar/1"`) != 1 {
			t.Errorf("%s: %s does not run its producer for sidecar/1 alone", c.name, program)
		}
		producerBytes, err := os.ReadFile(filepath.Join("..", "connect", "sim-latency", "evaluator", "container", producer))
		if err != nil {
			t.Fatal(err)
		}
		producerSource := string(producerBytes)
		if strings.Count(producerSource, "\nREPOSITORIES=("+strings.Join(model.CompetitionSourceRepositoryNames(), " ")+")\nreadonly REPOSITORIES\n") != 1 ||
			strings.Count(producerSource, `(.evaluation_policy | type == "object" and .source_graph_policy == "sidecar/1") and`) != 1 ||
			strings.Count(producerSource, `"site_listen","source_graph_policy","takeover_margin"`) != 1 {
			t.Errorf("%s: %s does not hold the twelve repositories under sidecar/1", c.name, producer)
		}
	}
	if _, _, _, err := roundBaselineSidecarProducer("unknown/1", nil); err == nil {
		t.Fatal("an unknown scoring policy named a sidecar producer")
	}
	coverage := model.DefaultCompetitionWorkCoveragePolicy()
	if _, _, _, err := roundBaselineSidecarProducer(model.CompetitionG2VolumePolicyLegacy, &coverage); err == nil {
		t.Fatal("coverage without the minimum-work contract named a sidecar producer")
	}
}

// Until the release is qualified this tree is where it is cut from, so every
// script it pins is the tree's bytes. The patch validator is compiled at the
// qualification: its two digests are unrecorded and the release is refused.
func TestSourceGraphSidecarReleaseIsCutFromThisTreeAndUnqualified(t *testing.T) {
	dependencies := roundBaselineSidecarDependencyDigests()
	unrecorded := []string{}
	for name, digest := range dependencies {
		if digest == "" {
			unrecorded = append(unrecorded, name)
			continue
		}
		if actual := sourceGraphContainerFileSha256(t, name); actual != digest {
			t.Errorf("%s is %s in this tree, pinned %s", name, actual, digest)
		}
	}
	if len(dependencies) != 16 || len(unrecorded) != 2 || dependencies["competitionpatch"] != "" || dependencies["competitionpatch.sha256"] != "" {
		t.Fatalf("the sidecar release has %d files, unrecorded %v", len(dependencies), unrecorded)
	}
	historical := roundBaselinePreparationDependencyDigests()
	if dependencies["build-submission.sh"] == historical["build-submission.sh"] || dependencies["prepare-evaluation-source.sh"] == historical["prepare-evaluation-source.sh"] {
		t.Fatal("the sidecar release pins a helper that copies the ten repositories")
	}
	for _, name := range []string{"build-submission.sh", "prepare-evaluation-source.sh"} {
		content, err := os.ReadFile(filepath.Join("..", "connect", "sim-latency", "evaluator", "container", name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(content, []byte("\nREPOSITORIES=("+strings.Join(model.CompetitionSourceRepositoryNames(), " ")+")\n")) {
			t.Errorf("%s does not hold the twelve repositories", name)
		}
	}
	for _, c := range sourceGraphPolicyCases() {
		if selected, program, err := roundBaselinePreparationReleaseDependencies(model.CompetitionSourceGraphPolicySidecar, c.policy, c.coverage); err == nil || selected != nil || program != "" {
			t.Fatalf("%s: an unqualified release was selected", c.name)
		}
	}
	for _, graph := range []model.CompetitionSourceGraphPolicy{"sidecar", "sidecar/2", "legacy"} {
		if _, _, err := roundBaselinePreparationReleaseDependencies(graph, model.CompetitionG2VolumePolicyLegacy, nil); err == nil {
			t.Fatalf("unknown source graph %q selected a release", graph)
		}
	}
}

// The worker's configuration selects a historical release by every seal of it,
// and a replaced producer's seal selects nothing: neither that release, nor the
// twelve's, which waits for its qualification.
func TestSourceGraphReplacedProducerSealSelectsNoRelease(t *testing.T) {
	config := roundBaselinePreparationConfig{Schema: 1, Kind: "sim-latency-round-baseline-preparation-config",
		Program: roundBaselinePreparationPin{Path: "/opt/release.example/prepare-round-baseline.sh"}}
	for name, digest := range roundBaselinePreparationDependencyDigests() {
		config.Dependencies = append(config.Dependencies, roundBaselinePreparationPin{Path: "/opt/release.example/" + name, Sha256: digest})
	}
	if err := checkRoundBaselinePreparationRelease(config); err != nil {
		t.Fatal("the historical release was refused", err)
	}
	for index := range config.Dependencies {
		if filepath.Base(config.Dependencies[index].Path) == "evaluator.sh" {
			config.Dependencies[index].Sha256 = strings.Repeat("cd", 32)
		}
	}
	if err := checkRoundBaselinePreparationRelease(config); err == nil {
		t.Fatal("a replaced producer's seal selected the historical release")
	}
	config.SourceGraphPolicy = model.CompetitionSourceGraphPolicySidecar
	if err := checkRoundBaselinePreparationRelease(config); err == nil || !strings.Contains(err.Error(), "not qualified") {
		t.Fatal("a replaced historical seal answered for the unqualified release", err)
	}
}

// A policy of the ten keeps its frozen bytes, an explicit graph is frozen with
// the round, and a frozen round never takes the graph of the process settings.
func TestSourceGraphPolicyIsFrozenWithTheRound(t *testing.T) {
	settings := validSettings()
	legacyPolicy, err := policySnapshot(settings)
	if err != nil || bytes.Contains(legacyPolicy, []byte("source_graph_policy")) {
		t.Fatal("a policy of the ten acquired a source graph field", err)
	}
	if err := settings.Validate(); err != nil {
		t.Fatal(err)
	}
	twelve := *settings
	twelve.EvaluationPolicy.SourceGraphPolicy = model.CompetitionSourceGraphPolicySidecar
	if err := twelve.Validate(); err != nil {
		t.Fatal("sidecar/1 refused", err)
	}
	twelvePolicy, err := policySnapshot(&twelve)
	if err != nil || !bytes.Contains(twelvePolicy, []byte(`"source_graph_policy":"sidecar/1"`)) {
		t.Fatal("the explicit source graph was not frozen", err)
	}
	unknown := *settings
	unknown.EvaluationPolicy.SourceGraphPolicy = "sidecar/2"
	if unknown.Validate() == nil {
		t.Fatal("an unknown source graph validated")
	}
	if _, err := decodeRoundPolicySnapshot(bytes.Replace(twelvePolicy, []byte(`"sidecar/1"`), []byte(`"sidecar/2"`), 1)); err == nil {
		t.Fatal("a frozen round named an unknown source graph")
	}
	twelveRound := &roundRecord{RoundResult: RoundResult{RoundId: server.NewId(), Epoch: 1}, PolicyJson: twelvePolicy}
	frozen, err := settingsForFrozenRound(settings, twelveRound)
	if err != nil || frozen.EvaluationPolicy.SourceGraphPolicy != model.CompetitionSourceGraphPolicySidecar || settings.EvaluationPolicy.SourceGraphPolicy != model.CompetitionSourceGraphPolicyLegacy {
		t.Fatal("a round frozen under sidecar/1 took the process graph", err)
	}
	legacyRound := &roundRecord{RoundResult: RoundResult{RoundId: server.NewId(), Epoch: 1}, PolicyJson: legacyPolicy}
	frozen, err = settingsForFrozenRound(&twelve, legacyRound)
	if err != nil || frozen.EvaluationPolicy.SourceGraphPolicy != model.CompetitionSourceGraphPolicyLegacy {
		t.Fatal("a round frozen under the ten took the process graph", err)
	}
}

// A staged future policy moves only its own epochs to the twelve, needs its own
// evaluator image for that, and never moves the current round.
func TestSourceGraphFuturePolicySelectsItsOwnGraphAndImage(t *testing.T) {
	settings := validSettings()
	settings.FutureEpochPolicy = g2FuturePolicyForTest(t)
	inherited, err := settings.ForCompetitionEpoch(2)
	if err != nil || inherited.EvaluationPolicy.SourceGraphPolicy != model.CompetitionSourceGraphPolicyLegacy {
		t.Fatal("a future policy naming no graph changed it", err)
	}
	settings.FutureEpochPolicy.SourceGraphPolicy = model.CompetitionSourceGraphPolicySidecar
	current, err := settings.ForCompetitionEpoch(1)
	if err != nil || current.EvaluationPolicy.SourceGraphPolicy != model.CompetitionSourceGraphPolicyLegacy {
		t.Fatal("the staged graph changed the current epoch", err)
	}
	future, err := settings.ForCompetitionEpoch(2)
	if err != nil || future.EvaluationPolicy.SourceGraphPolicy != model.CompetitionSourceGraphPolicySidecar || settings.EvaluationPolicy.SourceGraphPolicy != model.CompetitionSourceGraphPolicyLegacy {
		t.Fatal("the future epoch did not take its staged graph", err)
	}
	policy, err := policySnapshot(future)
	if err != nil || !bytes.Contains(policy, []byte(`"source_graph_policy":"sidecar/1"`)) {
		t.Fatal("the future round did not freeze its graph", err)
	}
	for _, image := range []string{"", settings.EvaluatorImageDigest} {
		relabeled := *settings
		staged := *settings.FutureEpochPolicy
		staged.EvaluatorImageDigest = image
		relabeled.FutureEpochPolicy = &staged
		if _, err := relabeled.ForCompetitionEpoch(2); err == nil {
			t.Fatalf("the image %q of the ten was relabeled as the twelve's", image)
		}
	}
	unknown := *settings
	staged := *settings.FutureEpochPolicy
	staged.SourceGraphPolicy = "sidecar/2"
	unknown.FutureEpochPolicy = &staged
	if _, err := unknown.ForCompetitionEpoch(2); err == nil {
		t.Fatal("an unknown future source graph was staged")
	}
	legacyProfile := &roundBaselinePreparationProfile{Config: roundBaselinePreparationConfig{}}
	settings.roundBaselinePreparation = legacyProfile
	settings.futureBaselinePreparation = &roundBaselinePreparationProfile{Config: roundBaselinePreparationConfig{G2VolumePolicy: model.CompetitionG2VolumePolicyMinimumWork,
		WorkCoveragePolicy: settings.FutureEpochPolicy.WorkCoveragePolicy, SourceGraphPolicy: model.CompetitionSourceGraphPolicySidecar}}
	future, err = settings.ForCompetitionEpoch(2)
	if err != nil || future.roundBaselinePreparation != settings.futureBaselinePreparation || settings.roundBaselinePreparation != legacyProfile {
		t.Fatal("the future epoch did not select the preparation role of its graph", err)
	}
}

// The lock of a source activation must hold exactly the graph its target
// epoch's evaluator release copies, and the preparation role must be that
// graph's own.
func TestSourceGraphSourceSettingsRefuseALockOfAnotherGraph(t *testing.T) {
	settings := automationApiSettings()
	ten := map[string]string{}
	for _, repository := range model.CompetitionSourceRepositoryNamesBeforeSidecar() {
		ten[repository] = strings.Repeat("a", 40)
	}
	twelve := map[string]string{"sidecar": strings.Repeat("b", 40), "operator-core": strings.Repeat("c", 40)}
	for repository, commit := range ten {
		twelve[repository] = commit
	}
	// the eleven sidecar/1 named before operator-core
	eleven := map[string]string{}
	for repository, commit := range twelve {
		if repository != "operator-core" {
			eleven[repository] = commit
		}
	}
	intentFor := func(commits map[string]string) *model.CompetitionSourceActivation {
		lock, err := model.CompetitionSourceLockDigest(commits)
		if err != nil {
			t.Fatal(err)
		}
		return &model.CompetitionSourceActivation{Environment: settings.AutomationPolicy.Environment, CompetitionId: settings.CompetitionId, SeasonId: settings.AutomationPolicy.SeasonId,
			TargetRoundId: server.NewId(), TargetEpoch: 1, Commits: commits, SourceLockSha256: lock, EvaluatorImageDigest: settings.EvaluatorImageDigest,
			HostQualificationSha256: settings.EvaluationPolicy.HostQualificationSha256, Threshold: settings.EvaluationPolicy.TakeoverMargin}
	}
	if derived, err := sourceSettingsFromIntent(settings, intentFor(ten)); err != nil || derived.EvaluationPolicy.SourceGraphPolicy != model.CompetitionSourceGraphPolicyLegacy {
		t.Fatal("the ten were refused under the graph of the ten", err)
	}
	if _, err := sourceSettingsFromIntent(settings, intentFor(twelve)); err == nil {
		t.Fatal("a lock naming sidecar and operator-core was prepared for an evaluator release of the ten")
	}
	sidecar := *settings
	sidecar.EvaluationPolicy.SourceGraphPolicy = model.CompetitionSourceGraphPolicySidecar
	derived, err := sourceSettingsFromIntent(&sidecar, intentFor(twelve))
	if err != nil || derived.EvaluationPolicy.SourceGraphPolicy != model.CompetitionSourceGraphPolicySidecar {
		t.Fatal("the twelve were refused under sidecar/1", err)
	}
	if _, err := sourceSettingsFromIntent(&sidecar, intentFor(ten)); err == nil {
		t.Fatal("a lock of the ten was prepared for an evaluator release of the twelve")
	}
	// a lock of the eleven has no digest, so it is built by hand; it stands under
	// neither graph
	elevenIntent := intentFor(ten)
	elevenIntent.Commits = eleven
	for _, current := range []*Settings{settings, &sidecar} {
		if _, err := sourceSettingsFromIntent(current, elevenIntent); err == nil {
			t.Fatalf("a lock of sidecar without operator-core was prepared under %q", current.EvaluationPolicy.SourceGraphPolicy)
		}
	}
	sidecar.roundBaselinePreparation = &roundBaselinePreparationProfile{Config: roundBaselinePreparationConfig{}}
	if _, err := sourceSettingsFromIntent(&sidecar, intentFor(twelve)); err == nil {
		t.Fatal("the twelve inherited the preparation role of the ten")
	}
	sidecar.roundBaselinePreparation = &roundBaselinePreparationProfile{Config: roundBaselinePreparationConfig{SourceGraphPolicy: model.CompetitionSourceGraphPolicySidecar}}
	if _, err := sourceSettingsFromIntent(&sidecar, intentFor(twelve)); err != nil {
		t.Fatal("the twelve were refused their own preparation role", err)
	}
}

// A receipt is accepted only from the release of the frozen round's graph: the
// programs of the twelve write sidecar/1, those of the ten write nothing.
func TestSourceGraphPreparationReceiptBindsTheFrozenGraph(t *testing.T) {
	fixture := newRoundBaselinePreparationEvidenceFixture(t)
	if _, _, err := authenticateRoundBaselinePreparation(fixture.directory, fixture.settings, fixture.preparation); err != nil {
		t.Fatal(err)
	}
	fixture.receipt.SourceGraphPolicy = model.CompetitionSourceGraphPolicySidecar
	fixture.publish(t)
	if _, _, err := authenticateRoundBaselinePreparation(fixture.directory, fixture.settings, fixture.preparation); err == nil {
		t.Fatal("a receipt of the twelve authenticated a control of the ten")
	}

	fixture = newRoundBaselinePreparationEvidenceFixture(t)
	fixture.settings.EvaluationPolicy.SourceGraphPolicy = model.CompetitionSourceGraphPolicySidecar
	fixture.settings.roundBaselinePreparation.Config.SourceGraphPolicy = model.CompetitionSourceGraphPolicySidecar
	policy, err := policySnapshot(fixture.settings)
	if err != nil {
		t.Fatal(err)
	}
	fixture.preparation.SourceJob.Round.PolicyJson = policy
	fixture.preparation.ContextSha256, err = roundBaselinePreparationContext(fixture.settings, fixture.preparation.SourceJob)
	if err != nil {
		t.Fatal(err)
	}
	fixture.receipt.ContextSha256 = fixture.preparation.ContextSha256
	fixture.publish(t)
	if _, _, err := authenticateRoundBaselinePreparation(fixture.directory, fixture.settings, fixture.preparation); err == nil {
		t.Fatal("a receipt of the ten authenticated a control of the twelve")
	}
	fixture.receipt.SourceGraphPolicy = model.CompetitionSourceGraphPolicySidecar
	fixture.publish(t)
	if _, _, err := authenticateRoundBaselinePreparation(fixture.directory, fixture.settings, fixture.preparation); err != nil {
		t.Fatal("a receipt of the twelve did not authenticate its own control", err)
	}
}

// The producer capability refuses to run a release cut for another graph than
// the frozen round's before it reads any pinned file.
func TestSourceGraphPreparationRefusesAnotherGraphsRelease(t *testing.T) {
	fixture := newRoundBaselinePreparationEvidenceFixture(t)
	fixture.settings.roundBaselinePreparation.Config.SourceGraphPolicy = model.CompetitionSourceGraphPolicySidecar
	if _, err := (CommandEvaluator{}).PrepareRoundBaseline(t.Context(), fixture.settings, fixture.preparation); err == nil || !strings.Contains(err.Error(), "another source graph") {
		t.Fatal("a release of the twelve prepared a round of the ten", err)
	}
}
