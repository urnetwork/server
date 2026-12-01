package main

// Deterministic source-epoch tests use isolated Git repositories so branch,
// head, and worktree mismatches are exercised without the operator checkout.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/server/controller"
	"gopkg.in/yaml.v3"
)

// Disposable repositories retain the explicitly configured global Git identity.
func sourceTestGit(t *testing.T, repositoryRoot string, args ...string) string {
	t.Helper()
	commandArgs := append([]string{"-C", repositoryRoot}, args...)
	command := exec.Command("git", commandArgs...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

// sourceTestRepository creates one clean sim-latency branch with one commit.
func sourceTestRepository(t *testing.T, repositoriesRoot string, name string) string {
	t.Helper()
	repositoryRoot := filepath.Join(repositoriesRoot, name)
	if err := os.MkdirAll(repositoryRoot, 0700); err != nil {
		t.Fatal(err)
	}
	sourceTestGit(t, repositoryRoot, "init", "--quiet", "--initial-branch=sim-latency")
	if err := os.WriteFile(filepath.Join(repositoryRoot, "source.txt"), []byte(name+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if name == "server" {
		if err := os.WriteFile(filepath.Join(repositoryRoot, "go.mod"), []byte("module module.example/server\n\ngo 1.23.0\n"), 0600); err != nil {
			t.Fatal(err)
		}
		protectedRoot := filepath.Join(repositoryRoot, "connect", "sim-latency")
		if err := os.MkdirAll(protectedRoot, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(protectedRoot, "main.go"), []byte("package main\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	sourceTestGit(t, repositoryRoot, "add", "--all")
	sourceTestGit(t, repositoryRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "source base")
	return sourceTestGit(t, repositoryRoot, "rev-parse", "HEAD")
}

// A private explicit global fixture supplies identity without ambient author
// overrides, including when a later fixture appends a commit.
func TestSourceTestRepositoryCommitsWithoutAmbientIdentity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	// Refuse Git's guessed actor even on hosts with a usable default hostname.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.useConfigOnly")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	t.Setenv("GIT_CONFIG_PARAMETERS", "")
	for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	output, err := exec.Command("git", "config", "--global", "--get-regexp", `^user\.(name|email)$`).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(output) != 0 {
		t.Fatal("cold fixture retained a configured global identity", err)
	}
	// Each real affected root must supply its own global fixture. A configured
	// test runner must not conceal a missing setup call in any of these roots.
	t.Run("host_unavailability", TestSourceBuildQualifierReplaysTestsAfterHostUnavailability)
	t.Run("legacy_correctness", TestSourceMinimumWorkCorrectnessPreservesLegacySuiteIdentity)
	t.Run("contained_correctness", TestSourceCorrectnessSuiteUsesContainedImageAndRetainsExactLogs)
	sourceTestPrivateGlobalIdentity(t, "Synthetic Source Fixture", "source@fixture.example")
	root := t.TempDir()
	commit := sourceTestRepository(t, root, "synthetic")
	repository := filepath.Join(root, "synthetic")
	expectedIdentity := "Synthetic Source Fixture|source@fixture.example|Synthetic Source Fixture|source@fixture.example"
	if sourceTestGit(t, repository, "show", "-s", "--format=%an|%ae|%cn|%ce", commit) != expectedIdentity {
		t.Fatal("initial fixture commit depended on an ambient identity")
	}
	sourceTestGit(t, repository, "commit", "--quiet", "--allow-empty", "--no-gpg-sign", "-m", "synthetic follow-up")
	if sourceTestGit(t, repository, "rev-parse", "HEAD") == commit {
		t.Fatal("follow-up fixture commit was not created")
	}
	identity := sourceTestGit(t, repository, "log", "-1", "--format=%an|%ae|%cn|%ce")
	if identity != expectedIdentity {
		t.Fatal("fixture commit depended on an ambient identity")
	}
}

// sourceTestManifest builds the complete baseline ledger required by validation.
func sourceTestManifest(repositoryCommits map[string]string) *sourceManifest {
	return &sourceManifest{
		Schema:   1,
		FrozenAt: "2026-08-28T00:00:00Z",
		EvaluationSource: evaluationSource{
			Branch: "sim-latency",
			Epochs: []sourceEpoch{{
				Epoch:                         0,
				Kind:                          "baseline",
				SignificantImprovementPercent: 16.1,
				Repositories: sourceRepositories{
					Server:        sourceRepository{Commit: repositoryCommits["server"]},
					Connect:       sourceRepository{Commit: repositoryCommits["connect"]},
					Sdk:           sourceRepository{Commit: repositoryCommits["sdk"]},
					Proxy:         sourceRepository{Commit: repositoryCommits["proxy"]},
					Glog:          sourceRepository{Commit: repositoryCommits["glog"]},
					Goidenticons:  sourceRepository{Commit: repositoryCommits["goidenticons"]},
					Userwireguard: sourceRepository{Commit: repositoryCommits["userwireguard"]},
					Sn:            sourceRepository{Commit: repositoryCommits["sn"]},
					Warp:          sourceRepository{Commit: repositoryCommits["warp"]},
					Gvisor:        sourceRepository{Commit: repositoryCommits["gvisor"]},
					Sidecar:       sourceRepository{Commit: repositoryCommits["sidecar"]},
					OperatorCore:  sourceRepository{Commit: repositoryCommits["operator-core"]},
				},
			}},
		},
		ControlPlaneIdentity: controlPlaneIdentity{
			ApiBranch:                     "main",
			WorkerBranch:                  "main",
			RuntimeImageDigestEnvironment: "WARP_IMAGE_DIGEST",
			PersistPerEvaluation:          true,
			FreezeMainCommits:             false,
		},
	}
}

// sourceTestCommits returns one valid commit for every locked repository.
func sourceTestCommits(commit string) map[string]string {
	repositoryCommits := map[string]string{}
	for _, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = commit
	}
	return repositoryCommits
}

// The unprivileged scorer audits every authenticated read-only repository
// mount. Each exact mount must be trusted without enabling wildcard trust.
func TestEvaluatorBaseMarksEveryLockedRepositorySafe(t *testing.T) {
	dockerfilePath := filepath.Join("evaluator", "container", "Dockerfile.base")
	dockerfileBytes, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(dockerfileBytes)
	if strings.Contains(dockerfile, "safe.directory '*'") ||
		strings.Contains(dockerfile, "safe.directory \"*\"") ||
		strings.Contains(dockerfile, "safe.directory *") {
		t.Fatal("evaluator base enables wildcard Git repository trust")
	}
	for _, repository := range sourceRepositoryNames() {
		configuration := "git config --system --add safe.directory /workspace/" + repository
		if count := strings.Count(dockerfile, configuration); count != 1 {
			t.Errorf("%s occurrence count = %d, want 1", configuration, count)
		}
	}
}

// The trusted build recipe must reject a frozen source epoch that dropped the
// database write-classification and unsafe-replay regressions.
func TestEvaluatorBaseRunsDatabaseWriteClassificationGate(t *testing.T) {
	dockerfilePath := filepath.Join("evaluator", "container", "Dockerfile.base")
	dockerfileBytes, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(dockerfileBytes)
	for _, required := range []string{
		"go test -list '^TestDbClassifiesWrappedConnectionWriteTimeout$' .",
		"grep -Fx 'TestDbClassifiesWrappedConnectionWriteTimeout'",
		"go test -list '^TestDbRejectsUnsafePgprotoWriteRetry$' .",
		"grep -Fx 'TestDbRejectsUnsafePgprotoWriteRetry'",
		"-run '^(TestDbClassifiesWrappedConnectionWriteTimeout|TestDbRejectsUnsafePgprotoWriteRetry)$'",
	} {
		if count := strings.Count(dockerfile, required); count != 1 {
			t.Errorf("evaluator database gate %q occurrence count = %d, want 1", required, count)
		}
	}
}

// Cancellation-like diagnostic text must never silently bypass the recovery
// gate in a newly frozen evaluator image.
func TestEvaluatorBaseRunsDoneErrorClassificationGate(t *testing.T) {
	dockerfileBytes, err := os.ReadFile(filepath.Join("evaluator", "container", "Dockerfile.base"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"RUN --network=none GOFLAGS=-mod=readonly go test -list '^TestIsDoneErrorRequiresExplicitShutdownSignal$' .",
		"grep -Fx 'TestIsDoneErrorRequiresExplicitShutdownSignal'",
		"go test -run '^TestIsDoneErrorRequiresExplicitShutdownSignal$' -count=1 .",
	} {
		if count := strings.Count(string(dockerfileBytes), required); count != 1 {
			t.Errorf("evaluator cancellation gate %q occurrence count = %d, want 1", required, count)
		}
	}
}

func validSourceSignificance() *sourceSignificance {
	return &sourceSignificance{
		ScoreSha256:                               strings.Repeat("b", 64),
		Method:                                    scoreSignificanceMethod,
		Alpha:                                     scoreSignificanceAlpha,
		ReplicateCount:                            9,
		BaselineMeanRawScore:                      100,
		CandidateMeanRawScore:                     70,
		BaselineSampleVariance:                    4,
		CandidateSampleVariance:                   4,
		ObservedImprovementPercent:                30,
		TakeoverMarginPercent:                     16.1,
		MinimumSignificantImprovementPercent:      2,
		RequiredImprovementPercent:                16.1,
		OneSidedPValue:                            0.001,
		NextEpochMinimumImprovementPercent:        2.5,
		RecommendedNextEpochTakeoverMarginPercent: 16.1,
	}
}

// writeSourceTestManifest serializes through the production strict decoder.
func writeSourceTestManifest(t *testing.T, path string, manifest *sourceManifest) {
	t.Helper()
	manifestBytes, err := yaml.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, manifestBytes, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredSourceAcceptsExactEpochHeads(t *testing.T) {
	repositoriesRoot := t.TempDir()
	repositoryCommits := map[string]string{}
	for _, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = sourceTestRepository(t, repositoriesRoot, repository)
	}
	manifestPath := filepath.Join(t.TempDir(), "sim-latency.yml")
	writeSourceTestManifest(t, manifestPath, sourceTestManifest(repositoryCommits))
	opts := docopt.Opts{
		"--epoch":         "0",
		"--source-config": manifestPath,
		"--repos-root":    repositoriesRoot,
	}
	epochNumber, sourceConfig, verifiedRoot, err := checkConfiguredSource(opts)
	if err != nil {
		t.Fatal(err)
	}
	if epochNumber != 0 || sourceConfig != manifestPath || verifiedRoot != repositoriesRoot {
		t.Fatalf("verified source = %d, %q, %q", epochNumber, sourceConfig, verifiedRoot)
	}
}

func TestConfiguredSourceRejectsRepositoryHeadMismatch(t *testing.T) {
	repositoriesRoot := t.TempDir()
	repositoryCommits := map[string]string{}
	for _, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = sourceTestRepository(t, repositoriesRoot, repository)
	}
	serverRoot := filepath.Join(repositoriesRoot, "server")
	if err := os.WriteFile(filepath.Join(serverRoot, "source.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sourceTestGit(t, serverRoot, "add", "source.txt")
	sourceTestGit(t, serverRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "unexpected source")
	manifestPath := filepath.Join(t.TempDir(), "sim-latency.yml")
	writeSourceTestManifest(t, manifestPath, sourceTestManifest(repositoryCommits))
	opts := docopt.Opts{
		"--epoch":         "0",
		"--source-config": manifestPath,
		"--repos-root":    repositoriesRoot,
	}
	if _, _, _, err := checkConfiguredSource(opts); err == nil || !strings.Contains(err.Error(), "does not match epoch 0 commit") {
		t.Fatalf("repository head mismatch was accepted: %v", err)
	}
}

func TestConfiguredSourceRejectsDirtyRepository(t *testing.T) {
	repositoriesRoot := t.TempDir()
	repositoryCommits := map[string]string{}
	for _, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = sourceTestRepository(t, repositoriesRoot, repository)
	}
	if err := os.WriteFile(filepath.Join(repositoriesRoot, "proxy", "untracked.txt"), []byte("dirty\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifest := sourceTestManifest(repositoryCommits)
	if err := verifySourceEpoch(manifest, 0, repositoriesRoot, ""); err == nil || !strings.Contains(err.Error(), "worktree is not clean") {
		t.Fatalf("dirty repository was accepted: %v", err)
	}
}

func TestConfiguredSourceRejectsMissingEpoch(t *testing.T) {
	repositoriesRoot := t.TempDir()
	repositoryCommits := map[string]string{}
	for _, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = sourceTestRepository(t, repositoriesRoot, repository)
	}
	manifestPath := filepath.Join(t.TempDir(), "sim-latency.yml")
	writeSourceTestManifest(t, manifestPath, sourceTestManifest(repositoryCommits))
	opts := docopt.Opts{
		"--epoch":         "1",
		"--source-config": manifestPath,
		"--repos-root":    repositoriesRoot,
	}
	if _, _, _, err := checkConfiguredSource(opts); err == nil || !strings.Contains(err.Error(), "does not contain epoch 1") {
		t.Fatalf("missing epoch was accepted: %v", err)
	}
}

func TestSourceManifestRejectsMissingRepositoryCommit(t *testing.T) {
	repositoryCommit := strings.Repeat("a", 40)
	repositoryCommits := sourceTestCommits(repositoryCommit)
	repositoryCommits["server"] = ""
	manifest := sourceTestManifest(repositoryCommits)
	if err := validateSourceManifest(manifest); err == nil || !strings.Contains(err.Error(), "repository server has an invalid commit") {
		t.Fatalf("missing repository commit was accepted: %v", err)
	}
}

func TestSourceManifestRejectsMissingDependencyCommits(t *testing.T) {
	for _, repository := range []string{"glog", "goidenticons", "userwireguard", "sn", "warp", "gvisor"} {
		repositoryCommits := sourceTestCommits(strings.Repeat("a", 40))
		repositoryCommits[repository] = ""
		err := validateSourceManifest(sourceTestManifest(repositoryCommits))
		if err == nil || !strings.Contains(err.Error(), "repository "+repository+" has an invalid commit") {
			t.Errorf("missing %s commit was accepted: %v", repository, err)
		}
	}
}

func TestEvaluatorSourceLockRequiresCompleteRepositorySet(t *testing.T) {
	for _, omittedRepository := range sourceRepositoryNames() {
		repositoryCommits := sourceTestCommits(strings.Repeat("a", 40))
		delete(repositoryCommits, omittedRepository)
		lockBytes, err := json.Marshal(evaluatorSourceLock{
			Schema:              1,
			DevelopmentSnapshot: false,
			Repositories:        repositoryCommits,
		})
		if err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(t.TempDir(), "source-lock.json")
		if err := os.WriteFile(lockPath, lockBytes, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadEvaluatorSourceLock(lockPath); err == nil ||
			!strings.Contains(err.Error(), "complete repository set") {
			t.Errorf("source lock without %s was accepted: %v", omittedRepository, err)
		}
	}
}

// Reject extra names even when one has replaced a missing required dependency.
func TestEvaluatorSourceLockRejectsUnexpectedRepositories(t *testing.T) {
	for _, omittedRepository := range []string{"", "warp", "gvisor"} {
		repositoryCommits := sourceTestCommits(strings.Repeat("a", 40))
		delete(repositoryCommits, omittedRepository)
		repositoryCommits["unexpected"] = strings.Repeat("b", 40)
		lockBytes, err := json.Marshal(evaluatorSourceLock{Schema: 1, Repositories: repositoryCommits})
		if err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(t.TempDir(), "source-lock.json")
		if err := os.WriteFile(lockPath, lockBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadEvaluatorSourceLock(lockPath); err == nil {
			t.Errorf("unexpected repository accepted with omitted repository %q", omittedRepository)
		}
	}
}

func TestSourceRepositoriesFromCommitsPreservesCompleteRepositorySet(t *testing.T) {
	repositoryCommits := map[string]string{}
	for index, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = fmt.Sprintf("%040x", index+1)
	}
	got := sourceRepositoriesFromCommits(repositoryCommits).commits()
	if len(got) != len(repositoryCommits) {
		t.Fatalf("promoted repository count = %d, want %d", len(got), len(repositoryCommits))
	}
	for repository, commit := range repositoryCommits {
		if got[repository] != commit {
			t.Errorf("promoted %s commit = %q, want %q", repository, got[repository], commit)
		}
	}
}

func TestSourceManifestCarriesCommitsForwardWhenEpochHasNoWinner(t *testing.T) {
	commit := strings.Repeat("a", 40)
	manifest := sourceTestManifest(sourceTestCommits(commit))
	previousEpoch := 0
	manifest.EvaluationSource.Epochs = append(manifest.EvaluationSource.Epochs, sourceEpoch{
		Epoch:                         1,
		Kind:                          "no_winner_carry_forward",
		SignificantImprovementPercent: 16.1,
		PromotedFromEpoch:             &previousEpoch,
		PromotedAt:                    "2026-08-29T00:00:00Z",
		Repositories:                  manifest.EvaluationSource.Epochs[0].Repositories,
	})
	if err := validateSourceManifest(manifest); err != nil {
		t.Fatalf("no-winner carry-forward rejected: %s", err)
	}
	manifest.EvaluationSource.Epochs[1].Repositories.Server.Commit = strings.Repeat("b", 40)
	if err := validateSourceManifest(manifest); err == nil || !strings.Contains(err.Error(), "carry repository commits forward unchanged") {
		t.Fatalf("changed no-winner commit was accepted: %v", err)
	}
	manifest.EvaluationSource.Epochs[1].Repositories = manifest.EvaluationSource.Epochs[0].Repositories
	manifest.EvaluationSource.Epochs[1].WinnerJobId = "invented-winner"
	if err := validateSourceManifest(manifest); err == nil || !strings.Contains(err.Error(), "cannot identify a winner") {
		t.Fatalf("winner metadata on no-winner epoch was accepted: %v", err)
	}
}

func TestSourceManifestRequiresWinnerSignificance(t *testing.T) {
	commit := strings.Repeat("a", 40)
	manifest := sourceTestManifest(sourceTestCommits(commit))
	previousEpoch := 0
	manifest.EvaluationSource.Epochs = append(manifest.EvaluationSource.Epochs, sourceEpoch{
		Epoch:                         1,
		Kind:                          "winner_promotion",
		SignificantImprovementPercent: 16.1,
		WinnerJobId:                   "winner-1",
		WinnerSignificance:            validSourceSignificance(),
		PromotedFromEpoch:             &previousEpoch,
		PromotedAt:                    "2026-08-29T00:00:00Z",
		Repositories:                  manifest.EvaluationSource.Epochs[0].Repositories,
	})
	if err := validateSourceManifest(manifest); err != nil {
		t.Fatalf("winner significance rejected: %s", err)
	}
	manifest.EvaluationSource.Epochs[1].WinnerSignificance.OneSidedPValue = 0.051
	if err := validateSourceManifest(manifest); err == nil ||
		!strings.Contains(err.Error(), "not statistically significant") {
		t.Fatalf("non-significant winner was accepted: %v", err)
	}
	manifest.EvaluationSource.Epochs[1].WinnerSignificance = nil
	if err := validateSourceManifest(manifest); err == nil ||
		!strings.Contains(err.Error(), "winning job and significance") {
		t.Fatalf("winner without significance was accepted: %v", err)
	}
}

func TestReadWinnerSignificanceRequiresEligibleR9Score(t *testing.T) {
	directory := t.TempDir()
	baselineVariance := 4.0
	candidateVariance := 4.0
	minimumPercent := 2.0
	requiredPercent := 16.1
	pValue := 0.001
	tStatistic := 10.0
	degreesOfFreedom := 16.0
	nextEpochMinimumPercent := 2.5
	recommendedPercent := 16.1
	gates := map[string]controller.Gate{}
	for _, name := range []string{
		"G1_success",
		"G2_volume",
		"G3_path_integrity",
		"G4_matchmaking",
		"G5_stability",
		"G6_resources",
	} {
		gates[name] = controller.Gate{Passed: true, Details: map[string]any{}}
	}
	rawScore := 70.0
	normalizedScore := 142.857
	result := &controller.ScoreResult{
		ScoreSchema:      controller.ScoreSchema,
		RawScore:         &rawScore,
		NormalizedScore:  &normalizedScore,
		Placeable:        true,
		TakeoverEligible: true,
		Gates:            gates,
		Significance: &controller.ScoreSignificance{
			Method:                                      scoreSignificanceMethod,
			Alpha:                                       scoreSignificanceAlpha,
			ReplicateCount:                              9,
			BaselineMeanRawScore:                        100,
			CandidateMeanRawScore:                       70,
			BaselineSampleVariance:                      &baselineVariance,
			CandidateSampleVariance:                     &candidateVariance,
			ObservedImprovementPercent:                  30,
			TakeoverMarginPercent:                       16.1,
			MinimumSignificantImprovementPercent:        &minimumPercent,
			RequiredImprovementPercent:                  &requiredPercent,
			OneSidedPValue:                              &pValue,
			WelchT:                                      &tStatistic,
			WelchDegreesOfFreedom:                       &degreesOfFreedom,
			StatisticallySignificant:                    true,
			NextEpochMinimumImprovementPercent:          &nextEpochMinimumPercent,
			RecommendedNextEpochTakeoverMarginPercent:   &recommendedPercent,
			RecommendedNextEpochTakeoverMarginSupported: true,
		},
		Diagnostics: map[string]any{"baseline_takeover_eligible": true},
	}
	writeScoreJSON(t, filepath.Join(directory, "score.json"), result)
	significance, err := readWinnerSignificance(directory)
	if err != nil {
		t.Fatal(err)
	}
	if significance.ReplicateCount != 9 || significance.OneSidedPValue != pValue ||
		!validSha256(significance.ScoreSha256) {
		t.Fatalf("winner significance = %+v", significance)
	}

	result.Significance.StatisticallySignificant = false
	writeScoreJSON(t, filepath.Join(directory, "score.json"), result)
	if _, err := readWinnerSignificance(directory); err == nil {
		t.Fatal("non-significant winner score was accepted")
	}
}

func TestEvaluatorSourceLockAcceptsOnlyOneServerCandidateCommit(t *testing.T) {
	repositoriesRoot := t.TempDir()
	repositoryCommits := map[string]string{}
	for _, repository := range sourceRepositoryNames() {
		repositoryCommits[repository] = sourceTestRepository(t, repositoriesRoot, repository)
	}
	serverRoot := filepath.Join(repositoriesRoot, "server")
	if err := os.WriteFile(filepath.Join(serverRoot, "source.txt"), []byte("candidate\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sourceTestGit(t, serverRoot, "add", "source.txt")
	sourceTestGit(t, serverRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "candidate")
	lockBytes, err := json.Marshal(evaluatorSourceLock{
		Schema:              1,
		DevelopmentSnapshot: false,
		Repositories:        repositoryCommits,
	})
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(t.TempDir(), "source-lock.json")
	if err := os.WriteFile(lockPath, lockBytes, 0600); err != nil {
		t.Fatal(err)
	}
	manifest := sourceTestManifest(repositoryCommits)
	if err := verifySourceEpoch(manifest, 0, repositoriesRoot, lockPath); err != nil {
		t.Fatal(err)
	}
	dependencyRoot := filepath.Join(repositoriesRoot, "userwireguard")
	if err := os.WriteFile(filepath.Join(dependencyRoot, "source.txt"), []byte("unapproved\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sourceTestGit(t, dependencyRoot, "add", "source.txt")
	sourceTestGit(t, dependencyRoot, "commit", "--quiet", "--no-gpg-sign", "-m", "unapproved")
	if err := verifySourceEpoch(manifest, 0, repositoriesRoot, lockPath); err == nil || !strings.Contains(err.Error(), "does not match its authenticated source lock") {
		t.Fatalf("non-server candidate commit was accepted: %v", err)
	}
}

func TestStagePromotionRepositoryCommitsWinnerWithoutChangingCheckout(t *testing.T) {
	testRoot := t.TempDir()
	repositoriesRoot := filepath.Join(testRoot, "repositories")
	if err := os.Mkdir(repositoriesRoot, 0700); err != nil {
		t.Fatal(err)
	}
	previousCommit := sourceTestRepository(t, repositoriesRoot, "server")
	repositoryRoot := filepath.Join(repositoriesRoot, "server")
	remoteRoot := filepath.Join(testRoot, "server.git")
	sourceTestGit(t, testRoot, "init", "--quiet", "--bare", remoteRoot)
	sourceTestGit(t, repositoryRoot, "remote", "add", "origin", remoteRoot)
	sourceTestGit(t, repositoryRoot, "push", "--quiet", "--set-upstream", "origin", "sim-latency")
	patchClone := filepath.Join(testRoot, "patch-clone")
	sourceTestGit(t, testRoot, "clone", "--quiet", repositoryRoot, patchClone)
	if err := os.WriteFile(filepath.Join(patchClone, "source.txt"), []byte("winner\n"), 0600); err != nil {
		t.Fatal(err)
	}
	patch := sourceTestGit(t, patchClone, "diff", "--binary") + "\n"
	patchPath := filepath.Join(testRoot, "server.patch")
	if err := os.WriteFile(patchPath, []byte(patch), 0600); err != nil {
		t.Fatal(err)
	}
	repository := &promotionRepository{
		Name:           "server",
		Branch:         "sim-latency",
		LocalRoot:      repositoryRoot,
		PreviousCommit: previousCommit,
		PatchPath:      patchPath,
	}
	stagingRoot := filepath.Join(testRoot, "staging")
	if err := os.Mkdir(stagingRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := stagePromotionRepository(repository, stagingRoot, "competition: test winner"); err != nil {
		t.Fatal(err)
	}
	if repository.NextCommit == previousCommit || !sourceGitShaPattern.MatchString(repository.NextCommit) {
		t.Fatalf("promotion commit = %q", repository.NextCommit)
	}
	if parent := sourceTestGit(t, repository.StagedRoot, "rev-parse", "HEAD^"); parent != previousCommit {
		t.Fatalf("promotion parent = %s, want %s", parent, previousCommit)
	}
	if branch := sourceTestGit(t, repository.StagedRoot, "symbolic-ref", "--short", "HEAD"); branch != "sim-latency" {
		t.Fatalf("promotion branch = %q, want sim-latency", branch)
	}
	stagedBytes, err := os.ReadFile(filepath.Join(repository.StagedRoot, "source.txt"))
	if err != nil || string(stagedBytes) != "winner\n" {
		t.Fatalf("staged winner content = %q, %v", stagedBytes, err)
	}
	localBytes, err := os.ReadFile(filepath.Join(repositoryRoot, "source.txt"))
	if err != nil || string(localBytes) != "server\n" {
		t.Fatalf("operator checkout changed during staging: %q, %v", localBytes, err)
	}
}

func TestStagePromotionRepositoryRejectsProtectedSimulatorPatch(t *testing.T) {
	testRoot := t.TempDir()
	repositoriesRoot := filepath.Join(testRoot, "repositories")
	if err := os.Mkdir(repositoriesRoot, 0700); err != nil {
		t.Fatal(err)
	}
	previousCommit := sourceTestRepository(t, repositoriesRoot, "server")
	repositoryRoot := filepath.Join(repositoriesRoot, "server")
	remoteRoot := filepath.Join(testRoot, "server.git")
	sourceTestGit(t, testRoot, "init", "--quiet", "--bare", remoteRoot)
	sourceTestGit(t, repositoryRoot, "remote", "add", "origin", remoteRoot)
	sourceTestGit(t, repositoryRoot, "push", "--quiet", "--set-upstream", "origin", "sim-latency")
	patchClone := filepath.Join(testRoot, "patch-clone")
	sourceTestGit(t, testRoot, "clone", "--quiet", repositoryRoot, patchClone)
	protectedPath := filepath.Join(patchClone, "connect", "sim-latency", "main.go")
	if err := os.WriteFile(protectedPath, []byte("package main\n\n// tampered\n"), 0600); err != nil {
		t.Fatal(err)
	}
	patch := sourceTestGit(t, patchClone, "diff", "--binary") + "\n"
	patchPath := filepath.Join(testRoot, "server.patch")
	if err := os.WriteFile(patchPath, []byte(patch), 0600); err != nil {
		t.Fatal(err)
	}
	repository := &promotionRepository{
		Name: "server", Branch: "sim-latency", LocalRoot: repositoryRoot,
		PreviousCommit: previousCommit, PatchPath: patchPath,
	}
	stagingRoot := filepath.Join(testRoot, "staging")
	if err := os.Mkdir(stagingRoot, 0700); err != nil {
		t.Fatal(err)
	}
	err := stagePromotionRepository(repository, stagingRoot, "competition: malicious winner")
	if err == nil || !strings.Contains(err.Error(), "protected sim-latency source tree") {
		t.Fatalf("protected promotion error = %v", err)
	}
	if head := sourceTestGit(t, repositoryRoot, "rev-parse", "HEAD"); head != previousCommit {
		t.Fatalf("operator checkout changed to %s", head)
	}
}
