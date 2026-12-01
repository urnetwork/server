// Synthetic fixtures use the actual trusted preparer/source-builder wire shapes.
// No checkout, Docker daemon, production identity or mutable source tree is used.
package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func TestCompetitionDistributedMeasuredGraphUsesCanonicalTenRepositoryContract(t *testing.T) {
	// the ten with sidecar and operator-core are measured as the ten alone are,
	// the two stand in for none of them, and neither is measured without the other
	withSidecar := map[string]string{}
	for _, repository := range model.CompetitionSourceRepositoryNames() {
		withSidecar[repository] = strings.Repeat("a", 40)
	}
	if len(withSidecar) != 12 || validateDistributedMeasuredCommits(withSidecar) != nil {
		t.Fatal("the ten measured repositories with sidecar and operator-core were refused")
	}
	for _, repository := range model.CompetitionSourceRepositoryNames() {
		delete(withSidecar, repository)
		if validateDistributedMeasuredCommits(withSidecar) == nil {
			t.Fatal("the graph was measured without", repository)
		}
		withSidecar[repository] = strings.Repeat("a", 40)
	}
	commits := map[string]string{}
	for _, repository := range model.CompetitionSourceRepositoryNamesBeforeSidecar() {
		commits[repository] = strings.Repeat("a", 40)
	}
	if len(commits) != 10 || validateDistributedMeasuredCommits(commits) != nil {
		t.Fatal("the canonical ten-repository graph was reduced by a second obsolete-repository subtraction")
	}
	for _, repository := range model.CompetitionSourceRepositoryNamesBeforeSidecar() {
		delete(commits, repository)
		if validateDistributedMeasuredCommits(commits) == nil {
			t.Fatal("an absent measured product repository was accepted", repository)
		}
		commits[repository] = strings.Repeat("a", 40)
	}
	commits["operator-proxy"] = strings.Repeat("b", 40)
	if validateDistributedMeasuredCommits(commits) == nil {
		t.Fatal("an operator control repository entered the measured product graph")
	}
}

// Rehashing malicious inventories proves semantic source checks, not merely
// rejection caused by a changed outer file digest or an invented protocol.
func TestCompetitionDistributedSourcesVerifyAllTenFrozenHeadsAndLifecycle(t *testing.T) {
	testCompetitionDistributedSources(t, nil)
}

// The wire fixture includes the preparer's optional leaf independently of the
// consumer struct, so a missing consumer field fails at the real decode boundary.
func TestCompetitionDistributedSourcesVerifyFrozenCoveragePolicy(t *testing.T) {
	policy := model.DefaultCompetitionWorkCoveragePolicy()
	testCompetitionDistributedSources(t, &policy)
}

// Every mutation is rehashed, including the pristine-source build digest.
func testCompetitionDistributedSources(t *testing.T, coverage *model.CompetitionWorkCoveragePolicy) {
	t.Helper()
	for _, change := range []struct {
		name       string
		mutate     func(*competitionDistributedSourceEvidence)
		wireChange string
	}{
		{name: "valid", mutate: func(*competitionDistributedSourceEvidence) {}},
		{name: "wrong baseline head", mutate: func(e *competitionDistributedSourceEvidence) {
			e.Baseline.Repositories["connect"] = strings.Repeat("e", 40)
		}},
		{name: "operator repository", mutate: func(e *competitionDistributedSourceEvidence) {
			e.Baseline.Repositories["operator-proxy"] = strings.Repeat("a", 40)
		}},
		{name: "source generation conflation", mutate: func(e *competitionDistributedSourceEvidence) { e.Baseline.SourceEpoch = 2 }},
		{name: "mutable host checkout", mutate: func(e *competitionDistributedSourceEvidence) { e.HostRepositoriesUsed = true }},
		{name: "writable source mount", mutate: func(e *competitionDistributedSourceEvidence) { e.ReadOnlyMount = false }},
		{name: "missing cleanup", mutate: func(e *competitionDistributedSourceEvidence) { e.CleanupComplete = false }},
		{name: "different patch", mutate: func(e *competitionDistributedSourceEvidence) {
			patch := strings.Repeat("f", 64)
			e.Candidate.CandidatePatchSha256 = &patch
		}},
		{name: "candidate build-map mismatch", mutate: func(e *competitionDistributedSourceEvidence) {
			e.Candidate.Repositories["sdk"] = strings.Repeat("e", 40)
		}},
		{name: "baseline missing coverage", wireChange: "baseline/missing"},
		{name: "baseline changed coverage", wireChange: "baseline/changed"},
		{name: "candidate missing coverage", wireChange: "candidate/missing"},
		{name: "candidate changed coverage", wireChange: "candidate/changed"},
		{name: "original missing coverage", wireChange: "original/missing"},
		{name: "original changed coverage", wireChange: "original/changed"},
		{name: "unknown source leaf", wireChange: "baseline/unknown"},
	} {
		if coverage == nil && change.wireChange != "" {
			continue
		}
		settings := validSettings()
		settings.EvaluationPolicy.WorkCoveragePolicy = coverage.Clone()
		settings.distributedCoordinator = &competitionDistributedCoordinatorProfile{Config: competitionDistributedCoordinatorConfig{Settings: defaultCompetitionDistributedCoordinatorSettings()}}
		settings.distributedSourceCommits = map[string]string{}
		for _, repository := range model.CompetitionSourceRepositoryNamesBeforeSidecar() {
			settings.distributedSourceCommits[repository] = settings.BaseSha
		}
		copyCommits := func(commits map[string]string) map[string]string {
			copy := map[string]string{}
			for repository, commit := range commits {
				copy[repository] = commit
			}
			return copy
		}
		patch := strings.Repeat("c", 64)
		job := &queuedJob{ScoreJobResult: ScoreJobResult{JobId: server.NewId(), RoundId: server.NewId(), EvaluatorImageDigest: settings.EvaluatorImageDigest, PatchSha256: patch},
			Round: roundRecord{RoundResult: RoundResult{Epoch: 2}}}
		baseline := competitionDistributedSourceIdentity{Schema: 1, Kind: "sim-latency-evaluation-source", Temporary: true, BaseImageId: settings.EvaluatorImageDigest,
			BaseSha: settings.BaseSha, SourceEpoch: 1, Branch: "sim-latency", SourceLockSha256: strings.Repeat("b", 64), Repositories: copyCommits(settings.distributedSourceCommits)}
		candidate := baseline
		candidate.Repositories = copyCommits(baseline.Repositories)
		candidate.Repositories["server"] = strings.Repeat("d", 40)
		candidate.CandidatePatchSha256 = &patch
		buildCommits := copyCommits(candidate.Repositories)
		wireSource := func(identity any, scope string) map[string]any {
			t.Helper()
			content, err := json.Marshal(identity)
			if err != nil {
				t.Fatal(err)
			}
			var value map[string]any
			if err := json.Unmarshal(content, &value); err != nil {
				t.Fatal(err)
			}
			if coverage != nil {
				value["work_coverage_policy"] = coverage.Clone()
			}
			switch change.wireChange {
			case scope + "/missing":
				delete(value, "work_coverage_policy")
			case scope + "/changed":
				changed := coverage.Clone()
				changed.MinimumPageCoverageRatio = 0.5
				value["work_coverage_policy"] = changed
			case scope + "/unknown":
				value["unrecognized_instrument_policy"] = true
			}
			return value
		}
		originalBytes, err := json.MarshalIndent(wireSource(baseline, "original"), "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		originalBytes = append(originalBytes, '\n')
		originalDigest := sha256.Sum256(originalBytes)
		commits, err := json.MarshalIndent(buildCommits, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		commitsDigest := sha256.Sum256(append(commits, '\n'))
		evidence := competitionDistributedSourceEvidence{Schema: 1, Kind: "sim-latency-temporary-evaluation-sources", Origin: "authenticated_evaluator_image",
			RuntimeTarget: "/workspace", ReadOnlyMount: true, Baseline: baseline, Candidate: candidate, CleanupComplete: true}
		if change.mutate != nil {
			change.mutate(&evidence)
		}
		evidenceBytes, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		var wireEvidence map[string]any
		if err := json.Unmarshal(evidenceBytes, &wireEvidence); err != nil {
			t.Fatal(err)
		}
		wireEvidence["baseline"] = wireSource(evidence.Baseline, "baseline")
		wireEvidence["candidate"] = wireSource(evidence.Candidate, "candidate")
		evidenceBytes, err = json.MarshalIndent(wireEvidence, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		buildBytes, err := json.Marshal(map[string]any{"schema": 1, "base_image_id": settings.EvaluatorImageDigest, "base_sha": settings.BaseSha,
			"builder_sha256": strings.Repeat("a", 64), "candidate_commits": buildCommits, "candidate_commits_sha256": hex.EncodeToString(commitsDigest[:]), "candidate_sha": buildCommits["server"],
			"image": "synthetic/submission:immutable", "image_id": "sha256:" + strings.Repeat("d", 64), "image_key": strings.Repeat("e", 64), "original_source_identity_sha256": hex.EncodeToString(originalDigest[:]),
			"patch_sha256": patch, "patch_validator_sha256": strings.Repeat("f", 64), "policy_sha256": strings.Repeat("a", 64)})
		if err != nil {
			t.Fatal(err)
		}
		directory := t.TempDir()
		artifacts := []evaluationArtifact{}
		for _, item := range []struct {
			name    string
			content []byte
		}{
			{name: "evidence/evaluation-sources.json", content: evidenceBytes},
			{name: "evidence/candidate-original-source.json", content: originalBytes},
			{name: "evidence/candidate-build.json", content: buildBytes},
		} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(directory, item.name)), 0700); err != nil {
				t.Fatal(err)
			}
			if err := writeExclusiveFile(filepath.Join(directory, item.name), item.content, 0400); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(item.content)
			artifacts = append(artifacts, evaluationArtifact{Path: item.name, Sha256: hex.EncodeToString(digest[:]), Bytes: int64(len(item.content))})
		}
		err = authenticateDistributedCompetitionSources(settings, job, directory, artifacts, true)
		if change.name == "valid" && err != nil {
			t.Fatal("actual trusted source schema was rejected", err)
		}
		if change.name != "valid" && err == nil {
			t.Errorf("semantically altered source proof was accepted: %s", change.name)
		}
	}
}
