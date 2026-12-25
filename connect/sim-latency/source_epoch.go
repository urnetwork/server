package main

// Epoch source control binds every measured run to the complete local-module
// graph that can affect the product result. Host runs require clean
// sim-latency branches at the configured heads. Evaluator images use their
// authenticated source-lock record so a one-commit candidate can run against
// its configured base epoch.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/server/model"
	"gopkg.in/yaml.v3"
)

const stagingEvaluationSourceBranch = "sim-latency-staging"

// Bounds the competition's source ledger and the files read in one piece with
// it (QD-702).
type sourceEpochSettings struct {
	// The last epoch of a season, whose first is 0. It is the competition
	// protocol's bound, which build-base.sh's --epoch and the worker's source
	// identity hold as well, so it changes on every side together.
	MaximumCompetitionEpoch int
	// The largest source ledger, manifest, module file, evaluator configuration
	// or bounded Git output read in one piece, in bytes. 1 MiB holds every
	// ledger with room; a larger file is refused, never truncated.
	MaximumSourceConfigBytes int
}

// Six epochs after the baseline, and 1 MiB.
func defaultSourceEpochSettings() sourceEpochSettings {
	return sourceEpochSettings{MaximumCompetitionEpoch: 6, MaximumSourceConfigBytes: 1024 * 1024}
}

var sourceGitShaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

type sourceRepository struct {
	Commit string `yaml:"commit"`
}

type sourceRepositories struct {
	Server        sourceRepository `yaml:"server"`
	Connect       sourceRepository `yaml:"connect"`
	Sdk           sourceRepository `yaml:"sdk"`
	Proxy         sourceRepository `yaml:"proxy"`
	Glog          sourceRepository `yaml:"glog"`
	Goidenticons  sourceRepository `yaml:"goidenticons"`
	Userwireguard sourceRepository `yaml:"userwireguard"`
	Sn            sourceRepository `yaml:"sn"`
	// Recognized only to reject obsolete pins explicitly; never required or serialized when empty.
	OperatorProxy sourceRepository `yaml:"operator-proxy,omitempty" json:",omitzero"`
	Warp          sourceRepository `yaml:"warp"`
	Gvisor        sourceRepository `yaml:"gvisor"`
	// The eleventh repository (QD-769). Every server commit that requires the
	// sidecar module builds only beside this checkout, so a ledger without the
	// pin is refused, as one that still names operator-proxy is.
	Sidecar sourceRepository `yaml:"sidecar"`
	// The twelfth repository (QD-1393). Every server commit since owner
	// decision 251 requires operator-core and builds only beside this checkout,
	// so a ledger without the pin is refused, as one without sidecar is.
	OperatorCore sourceRepository `yaml:"operator-core"`
}

// sourceRepositoryNames returns every repository copied into and built by the
// evaluator: the ten it has held, sidecar and operator-core, in the order of
// the producers of the sidecar/1 source graph (evaluator-sidecar.sh and its two
// policy siblings). A fresh slice keeps callers from mutating the package
// policy.
func sourceRepositoryNames() []string {
	return sourceRepositoryNamesForMode(false)
}

// Both execution modes use only live repositories. The mode still selects
// branches and authority, never a different dependency census.
func sourceRepositoryNamesForMode(_ bool) []string {
	names := []string{
		"server",
		"connect",
		"sdk",
		"proxy",
		"glog",
		"goidenticons",
		"userwireguard",
		"sn",
	}
	return append(names, "warp", "gvisor", "sidecar", "operator-core")
}

// commits returns the complete evaluation-source identity for one epoch.
func (self sourceRepositories) commits() map[string]string {
	return self.commitsForMode(false)
}

// Builds the exact mode-specific lock map without an empty retired entry.
func (self sourceRepositories) commitsForMode(_ bool) map[string]string {
	commits := map[string]string{
		"server":        self.Server.Commit,
		"connect":       self.Connect.Commit,
		"sdk":           self.Sdk.Commit,
		"proxy":         self.Proxy.Commit,
		"glog":          self.Glog.Commit,
		"goidenticons":  self.Goidenticons.Commit,
		"userwireguard": self.Userwireguard.Commit,
		"sn":            self.Sn.Commit,
		"warp":          self.Warp.Commit,
		"gvisor":        self.Gvisor.Commit,
		"sidecar":       self.Sidecar.Commit,
		"operator-core": self.OperatorCore.Commit,
	}
	return commits
}

type sourceEpoch struct {
	G2VolumePolicy                model.CompetitionG2VolumePolicy      `yaml:"g2_volume_policy,omitempty"`
	WorkCoveragePolicy            *model.CompetitionWorkCoveragePolicy `yaml:"work_coverage_policy,omitempty"`
	Epoch                         int                                  `yaml:"epoch"`
	Kind                          string                               `yaml:"kind"`
	SignificantImprovementPercent float64                              `yaml:"significant_improvement_percent"`
	WinnerJobId                   string                               `yaml:"winner_job_id,omitempty"`
	WinnerSignificance            *sourceSignificance                  `yaml:"winner_significance,omitempty"`
	PromotedFromEpoch             *int                                 `yaml:"promoted_from_epoch,omitempty"`
	PromotedAt                    string                               `yaml:"promoted_at,omitempty"`
	Repositories                  sourceRepositories                   `yaml:"repositories"`
}

// sourceSignificance preserves the winning evaluation statistics that define
// the next epoch's incumbent and recommended threshold.
type sourceSignificance struct {
	ScoreSha256                               string  `yaml:"score_sha256"`
	Method                                    string  `yaml:"method"`
	Alpha                                     float64 `yaml:"alpha"`
	ReplicateCount                            int     `yaml:"replicate_count"`
	BaselineMeanRawScore                      float64 `yaml:"baseline_mean_raw_score"`
	CandidateMeanRawScore                     float64 `yaml:"candidate_mean_raw_score"`
	BaselineSampleVariance                    float64 `yaml:"baseline_sample_variance"`
	CandidateSampleVariance                   float64 `yaml:"candidate_sample_variance"`
	ObservedImprovementPercent                float64 `yaml:"observed_improvement_percent"`
	TakeoverMarginPercent                     float64 `yaml:"takeover_margin_percent"`
	MinimumSignificantImprovementPercent      float64 `yaml:"minimum_significant_improvement_percent"`
	RequiredImprovementPercent                float64 `yaml:"required_improvement_percent"`
	OneSidedPValue                            float64 `yaml:"one_sided_p_value"`
	NextEpochMinimumImprovementPercent        float64 `yaml:"next_epoch_minimum_improvement_percent"`
	RecommendedNextEpochTakeoverMarginPercent float64 `yaml:"recommended_next_epoch_takeover_margin_percent"`
}

type evaluationSource struct {
	Branch      string                     `yaml:"branch"`
	Epochs      []sourceEpoch              `yaml:"epochs,omitempty"`
	Generations []reviewedSourceGeneration `yaml:"generations,omitempty"`
	Rounds      []reviewedSourceRound      `yaml:"rounds,omitempty"`
}

type controlPlaneIdentity struct {
	ApiBranch                     string `yaml:"api_branch"`
	WorkerBranch                  string `yaml:"worker_branch"`
	RuntimeImageDigestEnvironment string `yaml:"runtime_image_digest_environment"`
	PersistPerEvaluation          bool   `yaml:"persist_per_evaluation"`
	FreezeMainCommits             bool   `yaml:"freeze_main_commits"`
}

type sourceManifest struct {
	Schema               int                  `yaml:"schema"`
	Staging              bool                 `yaml:"staging,omitempty"`
	FrozenAt             string               `yaml:"frozen_at"`
	EvaluationSource     evaluationSource     `yaml:"evaluation_source"`
	ControlPlaneIdentity controlPlaneIdentity `yaml:"control_plane_identity"`
}

type evaluatorSourceLock struct {
	Schema              int  `json:"schema"`
	DevelopmentSnapshot bool `json:"development_snapshot"`
	// Only a newly qualified trusted image may opt into repository-wide
	// candidates. Omission preserves every historical server-only identity.
	CandidatePathBase  string                               `json:"candidate_path_base,omitempty"`
	Repositories       map[string]string                    `json:"repositories"`
	WorkCoveragePolicy *model.CompetitionWorkCoveragePolicy `json:"work_coverage_policy,omitempty"`
}

type sourceRecord struct {
	G2VolumePolicy                model.CompetitionG2VolumePolicy      `json:"g2_volume_policy,omitempty"`
	WorkCoveragePolicy            *model.CompetitionWorkCoveragePolicy `json:"work_coverage_policy,omitempty"`
	Schema                        int                                  `json:"schema"`
	Staging                       bool                                 `json:"staging,omitempty"`
	Epoch                         int                                  `json:"epoch"`
	Branch                        string                               `json:"branch"`
	SignificantImprovementPercent float64                              `json:"significant_improvement_percent"`
	Repositories                  map[string]string                    `json:"repositories"`
}

// readSourceFile bounds operator configuration before parsing it.
func readSourceFile(path string) ([]byte, error) {
	settings := defaultSourceEpochSettings()
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	fileBytes, err := io.ReadAll(io.LimitReader(file, int64(settings.MaximumSourceConfigBytes)+1))
	if err != nil {
		return nil, err
	}
	if settings.MaximumSourceConfigBytes < len(fileBytes) {
		return nil, errors.New("file is oversized")
	}
	return fileBytes, nil
}

// loadSourceManifest decodes a strict single-document epoch ledger.
func loadSourceManifest(path string) (*sourceManifest, error) {
	manifestBytes, err := readSourceFile(path)
	if err != nil {
		return nil, fmt.Errorf("read source config: %w", err)
	}
	return decodeSourceManifest(manifestBytes)
}

// decodeSourceManifest authenticates one bounded strict source ledger equally
// for local configuration, persisted recovery, and staged config publication.
func decodeSourceManifest(manifestBytes []byte) (*sourceManifest, error) {
	if len(manifestBytes) == 0 || len(manifestBytes) > defaultSourceEpochSettings().MaximumSourceConfigBytes {
		return nil, errors.New("source manifest is empty or oversized")
	}
	manifest := &sourceManifest{}
	decoder := yaml.NewDecoder(bytes.NewReader(manifestBytes))
	decoder.KnownFields(true)
	if err := decoder.Decode(manifest); err != nil {
		return nil, fmt.Errorf("decode source config: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("decode source config: multiple yaml documents are not allowed")
		}
		return nil, fmt.Errorf("decode source config trailing data: %w", err)
	}
	{
		// Presence itself is forbidden, including an empty retired pin that a
		// zero-value typed field would otherwise silently discard.
		var keys struct {
			EvaluationSource struct {
				Generations []struct {
					Repositories map[string]yaml.Node `yaml:"repositories"`
				} `yaml:"generations"`
				Epochs []struct {
					Repositories map[string]yaml.Node `yaml:"repositories"`
				} `yaml:"epochs"`
			} `yaml:"evaluation_source"`
		}
		if err := yaml.Unmarshal(manifestBytes, &keys); err != nil {
			return nil, fmt.Errorf("decode source repository keys: %w", err)
		}
		for _, generation := range append(keys.EvaluationSource.Generations, keys.EvaluationSource.Epochs...) {
			if _, present := generation.Repositories["operator-proxy"]; present {
				return nil, errors.New("source cannot include retired operator-proxy")
			}
		}
	}
	if err := validateSourceManifest(manifest); err != nil {
		return nil, err
	}
	return manifest, nil
}

// validateSourceManifest enforces the six-round monotonic ledger and control policy.
func validateSourceManifest(manifest *sourceManifest) error {
	if manifest != nil && manifest.Schema == 2 {
		return validateReviewedSourceManifest(manifest)
	}
	if manifest == nil || manifest.Schema != 1 {
		return errors.New("source config schema must be 1 or 2")
	}
	if manifest.Staging || len(manifest.EvaluationSource.Generations) != 0 || len(manifest.EvaluationSource.Rounds) != 0 {
		return errors.New("schema 1 source config cannot contain v2 source generations or round mappings")
	}
	if manifest.EvaluationSource.Branch != "sim-latency" {
		return errors.New("evaluation source branch must be sim-latency")
	}
	if _, err := time.Parse(time.RFC3339, manifest.FrozenAt); err != nil {
		return errors.New("source config frozen_at must be an RFC3339 timestamp")
	}
	if len(manifest.EvaluationSource.Epochs) == 0 || defaultSourceEpochSettings().MaximumCompetitionEpoch+1 < len(manifest.EvaluationSource.Epochs) {
		return errors.New("source config must contain baseline epoch 0 and at most six promoted epochs")
	}
	for epochIndex, epoch := range manifest.EvaluationSource.Epochs {
		if epoch.G2VolumePolicy != model.CompetitionG2VolumePolicyLegacy || epoch.WorkCoveragePolicy != nil {
			return errors.New("historical schema-one source cannot carry a prospective scoring policy")
		}
		if epoch.Repositories.OperatorProxy.Commit != "" {
			return errors.New("source cannot include retired operator-proxy")
		}
		if epoch.Epoch != epochIndex {
			return fmt.Errorf("source epochs must be contiguous: entry %d has epoch %d", epochIndex, epoch.Epoch)
		}
		if !finitePositive(epoch.SignificantImprovementPercent) ||
			50 < epoch.SignificantImprovementPercent {
			return fmt.Errorf("source epoch %d has an invalid significant improvement percentage", epochIndex)
		}
		if epochIndex == 0 && epoch.Kind != "baseline" {
			return errors.New("source epoch 0 must be the baseline")
		}
		if epochIndex == 0 {
			if epoch.WinnerJobId != "" || epoch.WinnerSignificance != nil ||
				epoch.PromotedFromEpoch != nil || epoch.PromotedAt != "" {
				return errors.New("source epoch 0 cannot contain winner promotion metadata")
			}
		} else {
			switch epoch.Kind {
			case "winner_promotion":
				if epoch.WinnerJobId == "" || epoch.WinnerSignificance == nil {
					return fmt.Errorf("source epoch %d must identify its winning job and significance", epochIndex)
				}
				if err := validateSourceSignificance(epoch.WinnerSignificance); err != nil {
					return fmt.Errorf("source epoch %d winner significance: %w", epochIndex, err)
				}
				if epoch.SignificantImprovementPercent !=
					epoch.WinnerSignificance.RecommendedNextEpochTakeoverMarginPercent {
					return fmt.Errorf("source epoch %d threshold does not match its winner recommendation", epochIndex)
				}
			case "no_winner_carry_forward":
				if epoch.WinnerJobId != "" || epoch.WinnerSignificance != nil {
					return fmt.Errorf("source epoch %d cannot identify a winner or significance when carrying forward", epochIndex)
				}
				previous := manifest.EvaluationSource.Epochs[epochIndex-1]
				if epoch.Repositories != previous.Repositories {
					return fmt.Errorf("source epoch %d no-winner transition must carry repository commits forward unchanged", epochIndex)
				}
				if epoch.SignificantImprovementPercent != previous.SignificantImprovementPercent {
					return fmt.Errorf("source epoch %d no-winner transition must carry the significance percentage forward unchanged", epochIndex)
				}
			default:
				return fmt.Errorf("source epoch %d has unsupported transition kind %q", epochIndex, epoch.Kind)
			}
			if epoch.PromotedFromEpoch == nil || *epoch.PromotedFromEpoch != epochIndex-1 {
				return fmt.Errorf("source epoch %d must promote epoch %d", epochIndex, epochIndex-1)
			}
			if _, err := time.Parse(time.RFC3339, epoch.PromotedAt); err != nil {
				return fmt.Errorf("source epoch %d promoted_at must be an RFC3339 timestamp", epochIndex)
			}
		}
		for repository, commit := range epoch.Repositories.commits() {
			if !sourceGitShaPattern.MatchString(commit) {
				return fmt.Errorf("source epoch %d repository %s has an invalid commit", epochIndex, repository)
			}
		}
	}
	if manifest.ControlPlaneIdentity.ApiBranch != "main" ||
		manifest.ControlPlaneIdentity.WorkerBranch != "main" ||
		manifest.ControlPlaneIdentity.FreezeMainCommits ||
		!manifest.ControlPlaneIdentity.PersistPerEvaluation ||
		manifest.ControlPlaneIdentity.RuntimeImageDigestEnvironment != "WARP_IMAGE_DIGEST" {
		return errors.New("control-plane identity policy is invalid")
	}
	return nil
}

// sourceBranch derives the protected ref from explicit policy, never environment.
func sourceBranch(staging bool) string {
	if staging {
		return stagingEvaluationSourceBranch
	}
	return "sim-latency"
}

// validSourceMargin preserves positive production margins and exact-zero staging.
func validSourceMargin(percent float64, staging bool) bool {
	if staging {
		return percent == 0
	}
	return finitePositive(percent) && percent <= 50
}

// validateSourceSignificance retains the historical production contract.
func validateSourceSignificance(significance *sourceSignificance) error {
	return validateSourceSignificanceForMode(significance, false)
}

// validateSourceSignificanceForMode preserves genuine statistical evidence in
// staging while allowing its explicitly zero evaluated takeover margin. The
// recommendation remains evidence; staging never adopts it as a nonzero margin.
func validateSourceSignificanceForMode(significance *sourceSignificance, staging bool) error {
	if significance == nil || !validSha256(significance.ScoreSha256) ||
		significance.Method != scoreSignificanceMethod ||
		significance.Alpha != scoreSignificanceAlpha ||
		significance.ReplicateCount != 9 ||
		!finitePositive(significance.BaselineMeanRawScore) ||
		!finitePositive(significance.CandidateMeanRawScore) ||
		!finiteNonnegative(significance.BaselineSampleVariance) ||
		!finiteNonnegative(significance.CandidateSampleVariance) ||
		!finite(significance.ObservedImprovementPercent) ||
		(!staging && significance.ObservedImprovementPercent <= 0) ||
		!validSourceMargin(significance.TakeoverMarginPercent, staging) ||
		!finiteNonnegative(significance.MinimumSignificantImprovementPercent) ||
		!finiteNonnegative(significance.RequiredImprovementPercent) ||
		!finite(significance.OneSidedPValue) || significance.OneSidedPValue < 0 ||
		1 < significance.OneSidedPValue || (!staging && significance.Alpha < significance.OneSidedPValue) ||
		!finiteNonnegative(significance.NextEpochMinimumImprovementPercent) ||
		!finiteNonnegative(significance.RecommendedNextEpochTakeoverMarginPercent) ||
		(!staging && significance.RecommendedNextEpochTakeoverMarginPercent == 0) ||
		(!staging && 50 < significance.RecommendedNextEpochTakeoverMarginPercent) {
		return errors.New("record is incomplete or not statistically significant")
	}
	if significance.RequiredImprovementPercent < significance.TakeoverMarginPercent ||
		significance.RequiredImprovementPercent < significance.MinimumSignificantImprovementPercent ||
		significance.RecommendedNextEpochTakeoverMarginPercent < significance.TakeoverMarginPercent ||
		significance.RecommendedNextEpochTakeoverMarginPercent < significance.NextEpochMinimumImprovementPercent {
		return errors.New("record contains an inconsistent significance margin")
	}
	return nil
}

// epoch returns one explicitly configured source generation.
func (self *sourceManifest) epoch(epochNumber int) (*sourceEpoch, error) {
	if self.Schema == 2 {
		generation, err := self.generation(epochNumber)
		if err != nil {
			return nil, err
		}
		return &sourceEpoch{
			G2VolumePolicy:     generation.G2VolumePolicy,
			WorkCoveragePolicy: generation.WorkCoveragePolicy,
			Epoch:              epochNumber, Kind: generation.Kind,
			SignificantImprovementPercent: generation.SignificantImprovementPercent,
			Repositories:                  generation.Repositories,
		}, nil
	}
	if epochNumber < 0 || len(self.EvaluationSource.Epochs) <= epochNumber {
		return nil, fmt.Errorf("source config does not contain epoch %d", epochNumber)
	}
	epoch := &self.EvaluationSource.Epochs[epochNumber]
	if epoch.Epoch != epochNumber {
		return nil, fmt.Errorf("source config epoch %d has inconsistent identity", epochNumber)
	}
	return epoch, nil
}

// gitOutput runs a read-only or explicitly requested git operation in one repository.
func gitOutput(repositoryRoot string, args ...string) (string, error) {
	commandArgs := append([]string{"-C", repositoryRoot}, args...)
	command := exec.Command("git", commandArgs...)
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), detail)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// loadEvaluatorSourceLock authenticates the source copied into an evaluator image.
func loadEvaluatorSourceLock(path string) (*evaluatorSourceLock, error) {
	return loadEvaluatorSourceLockForMode(path, false)
}

// The caller supplies mode from a validated manifest; key counts cannot grant
// staging authority or reinterpret an existing production source lock.
func loadEvaluatorSourceLockForMode(path string, staging bool) (*evaluatorSourceLock, error) {
	lockBytes, err := readSourceFile(path)
	if err != nil {
		return nil, err
	}
	lock := &evaluatorSourceLock{}
	decoder := json.NewDecoder(bytes.NewReader(lockBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(lock); err != nil {
		return nil, err
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("evaluator source lock contains trailing data")
	}
	coverage, err := model.CompetitionWorkCoveragePolicyFromSourceJson(lockBytes)
	if err != nil || !reflect.DeepEqual(coverage, lock.WorkCoveragePolicy) {
		return nil, errors.New("evaluator source lock has an ambiguous coverage policy")
	}
	if lock.Schema != 1 {
		return nil, errors.New("evaluator source lock schema must be 1")
	}
	if lock.DevelopmentSnapshot {
		return nil, errors.New("development snapshot cannot be used for an epoch-bound evaluation")
	}
	if lock.CandidatePathBase != "" && lock.CandidatePathBase != "mono_root_v1" {
		return nil, errors.New("evaluator source lock candidate path base is unsupported")
	}
	repositoryNames := sourceRepositoryNamesForMode(staging)
	if len(lock.Repositories) != len(repositoryNames) {
		return nil, errors.New("evaluator source lock must contain the complete repository set")
	}
	for _, repository := range repositoryNames {
		if !sourceGitShaPattern.MatchString(lock.Repositories[repository]) {
			return nil, fmt.Errorf("evaluator source lock repository %s has an invalid commit", repository)
		}
	}
	return lock, nil
}

// verifySourceEpoch fails closed unless every evaluator repository matches the ledger.
func verifySourceEpoch(manifest *sourceManifest, epochNumber int, repositoriesRoot string, sourceLockPath string) error {
	epoch, err := manifest.epoch(epochNumber)
	if err != nil {
		return err
	}
	commits := epoch.Repositories.commitsForMode(manifest.Staging)
	var sourceLock *evaluatorSourceLock
	if sourceLockPath != "" {
		sourceLock, err = loadEvaluatorSourceLockForMode(sourceLockPath, manifest.Staging)
		if err != nil {
			return fmt.Errorf("load evaluator source lock: %w", err)
		}
		if !reflect.DeepEqual(sourceLock.WorkCoveragePolicy, epoch.WorkCoveragePolicy) {
			return errors.New("evaluator source lock coverage differs from its immutable generation")
		}
	}
	for _, repository := range sourceRepositoryNamesForMode(manifest.Staging) {
		expectedCommit := commits[repository]
		repositoryRoot := filepath.Join(repositoriesRoot, repository)
		status, err := gitOutput(repositoryRoot, "status", "--porcelain=v1", "--untracked-files=all")
		if err != nil {
			return fmt.Errorf("repository %s unavailable: %w", repository, err)
		}
		if status != "" {
			return fmt.Errorf("repository %s worktree is not clean", repository)
		}
		head, err := gitOutput(repositoryRoot, "rev-parse", "HEAD")
		if err != nil {
			return fmt.Errorf("repository %s head unavailable: %w", repository, err)
		}
		if sourceLock == nil {
			branch, branchErr := gitOutput(repositoryRoot, "symbolic-ref", "--quiet", "--short", "HEAD")
			if branchErr != nil || branch != manifest.EvaluationSource.Branch {
				return fmt.Errorf("repository %s is not on branch %s", repository, manifest.EvaluationSource.Branch)
			}
			if head != expectedCommit {
				return fmt.Errorf("repository %s head %s does not match epoch %d commit %s", repository, head, epochNumber, expectedCommit)
			}
			continue
		}
		if sourceLock.Repositories[repository] != expectedCommit {
			return fmt.Errorf("evaluator source lock repository %s does not match epoch %d", repository, epochNumber)
		}
		if head == expectedCommit {
			continue
		}
		if repository != "server" && sourceLock.CandidatePathBase != "mono_root_v1" {
			return fmt.Errorf("evaluator repository %s head does not match its authenticated source lock", repository)
		}
		parents, parentErr := gitOutput(repositoryRoot, "rev-list", "--parents", "-n", "1", "HEAD")
		if parentErr != nil {
			return parentErr
		}
		parentFields := strings.Fields(parents)
		if len(parentFields) != 2 || parentFields[1] != expectedCommit {
			return fmt.Errorf("candidate %s commit is not exactly one commit above its configured epoch base", repository)
		}
	}
	return nil
}

// findRepositoriesRoot discovers the common parent of the complete source graph.
func findRepositoriesRoot() (string, error) {
	return findRepositoriesRootForMode(false)
}

// New staging workspaces do not need a checkout of the retired repository.
func findRepositoriesRootForMode(staging bool) (string, error) {
	if root := strings.TrimSpace(os.Getenv("SIM_LATENCY_REPOSITORIES_ROOT")); root != "" {
		return filepath.Abs(root)
	}
	candidates := []string{}
	if warpHome := strings.TrimSpace(os.Getenv("WARP_HOME")); warpHome != "" {
		candidates = append(candidates, warpHome)
	}
	if cwd, err := os.Getwd(); err == nil {
		for current := cwd; ; current = filepath.Dir(current) {
			candidates = append(candidates, current)
			parent := filepath.Dir(current)
			if parent == current {
				break
			}
		}
	}
	candidates = append(candidates, "/workspace")
	for _, candidate := range candidates {
		complete := true
		for _, repository := range sourceRepositoryNamesForMode(staging) {
			if _, err := os.Stat(filepath.Join(candidate, repository)); err != nil {
				complete = false
				break
			}
		}
		if complete {
			return filepath.Clean(candidate), nil
		}
	}
	return "", errors.New("could not locate the complete sim-latency source repository set")
}

// findSourceConfig locates the non-secret source epoch ledger.
func findSourceConfig(repositoriesRoot string) (string, error) {
	return findSourceConfigForMode(repositoriesRoot, false)
}

// findSourceConfigForMode keeps automatic staging discovery on its separate
// config path. Explicit overrides are still validated by their caller.
func findSourceConfigForMode(repositoriesRoot string, staging bool) (string, error) {
	if path := strings.TrimSpace(os.Getenv("SIM_LATENCY_SOURCE_CONFIG")); path != "" {
		return filepath.Abs(path)
	}
	candidates := []string{}
	if configHome := strings.TrimSpace(os.Getenv("WARP_CONFIG_HOME")); configHome != "" {
		candidates = append(candidates, filepath.Join(configHome, filepath.FromSlash(sourceManifestRepositoryPath(staging))))
	}
	candidates = append(candidates,
		filepath.Join(repositoriesRoot, "config", filepath.FromSlash(sourceManifestRepositoryPath(staging))),
		"/opt/urnetwork/sim-latency.yml",
	)
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return filepath.Clean(candidate), nil
		}
	}
	return "", fmt.Errorf("could not locate config/%s", sourceManifestRepositoryPath(staging))
}

// configuredSourcePaths resolves explicit paths before falling back to the host/image layout.
func configuredSourcePaths(opts docopt.Opts) (string, string, string, error) {
	return configuredSourcePathsForMode(opts, false)
}

// configuredSourcePathsForMode selects staging only from explicit caller policy.
func configuredSourcePathsForMode(opts docopt.Opts, staging bool) (string, string, string, error) {
	repositoriesRoot := optString(opts, "--repos-root", "")
	if repositoriesRoot == "" {
		var err error
		repositoriesRoot, err = findRepositoriesRootForMode(staging)
		if err != nil {
			return "", "", "", err
		}
	} else {
		var err error
		repositoriesRoot, err = filepath.Abs(repositoriesRoot)
		if err != nil {
			return "", "", "", err
		}
	}
	sourceConfig := optString(opts, "--source-config", "")
	if sourceConfig == "" {
		var err error
		sourceConfig, err = findSourceConfigForMode(repositoriesRoot, staging)
		if err != nil {
			return "", "", "", err
		}
	} else {
		var err error
		sourceConfig, err = filepath.Abs(sourceConfig)
		if err != nil {
			return "", "", "", err
		}
	}
	sourceLock := strings.TrimSpace(os.Getenv("SIM_LATENCY_SOURCE_LOCK"))
	if sourceLock == "" {
		candidate := "/opt/urnetwork/source-lock.json"
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			sourceLock = candidate
		}
	}
	return sourceConfig, repositoriesRoot, sourceLock, nil
}

// configuredEpoch parses the mandatory bounded epoch argument.
func configuredEpoch(opts docopt.Opts) (int, error) {
	value := optString(opts, "--epoch", "")
	epochNumber, err := strconv.Atoi(value)
	if err != nil || epochNumber < 0 || defaultSourceEpochSettings().MaximumCompetitionEpoch < epochNumber {
		return 0, fmt.Errorf("--epoch must be an integer in 0..%d", defaultSourceEpochSettings().MaximumCompetitionEpoch)
	}
	return epochNumber, nil
}

// checkConfiguredSource is the common measurement-command fail-closed gate.
func checkConfiguredSource(opts docopt.Opts) (int, string, string, error) {
	epochNumber, err := configuredEpoch(opts)
	if err != nil {
		return 0, "", "", err
	}
	sourceConfig, repositoriesRoot, sourceLock, err := configuredSourcePaths(opts)
	if err != nil {
		return 0, "", "", err
	}
	manifest, err := loadSourceManifest(sourceConfig)
	if err != nil {
		return 0, "", "", err
	}
	if err := verifySourceEpoch(manifest, epochNumber, repositoriesRoot, sourceLock); err != nil {
		return 0, "", "", err
	}
	return epochNumber, sourceConfig, repositoriesRoot, nil
}

// runSourceCheck exposes the same preflight without starting a measurement.
func runSourceCheck(opts docopt.Opts) {
	epochNumber, sourceConfig, repositoriesRoot, err := checkConfiguredSource(opts)
	if err != nil {
		fatalf("source epoch preflight: %s", err)
	}
	if optBool(opts, "--json") {
		manifest, err := loadSourceManifest(sourceConfig)
		if err != nil {
			fatalf("source epoch config: %s", err)
		}
		epoch, err := manifest.epoch(epochNumber)
		if err != nil {
			fatalf("source epoch config: %s", err)
		}
		result := struct {
			G2VolumePolicy                model.CompetitionG2VolumePolicy      `json:"g2_volume_policy,omitempty"`
			WorkCoveragePolicy            *model.CompetitionWorkCoveragePolicy `json:"work_coverage_policy,omitempty"`
			Schema                        int                                  `json:"schema"`
			Staging                       bool                                 `json:"staging,omitempty"`
			Branch                        string                               `json:"branch"`
			Epoch                         int                                  `json:"epoch"`
			SignificantImprovementPercent float64                              `json:"significant_improvement_percent"`
		}{
			G2VolumePolicy:                epoch.G2VolumePolicy,
			WorkCoveragePolicy:            epoch.WorkCoveragePolicy,
			Schema:                        1,
			Staging:                       manifest.Staging,
			Branch:                        manifest.EvaluationSource.Branch,
			Epoch:                         epochNumber,
			SignificantImprovementPercent: epoch.SignificantImprovementPercent,
		}
		resultBytes, err := json.Marshal(result)
		if err != nil {
			fatalf("encode source epoch: %s", err)
		}
		fmt.Printf("%s\n", resultBytes)
		return
	}
	fmt.Printf("source epoch %d verified: config=%s repositories=%s\n", epochNumber, sourceConfig, repositoriesRoot)
}

// runSourceRecord reads the ledger and verifies that every configured commit
// is reachable from the remote sim-latency branch. Local product worktrees are
// discovery-only and may be dirty, detached, or on unrelated branches.
func runSourceRecord(opts docopt.Opts) {
	epochNumber, err := configuredEpoch(opts)
	if err != nil {
		fatalf("source record epoch: %s", err)
	}
	staging := optBool(opts, "--staging")
	sourceConfig, repositoriesRoot, sourceLock, err := configuredSourcePathsForMode(opts, staging)
	if err != nil {
		fatalf("source record paths: %s", err)
	}
	if sourceLock != "" {
		fatalf("source record is host-only and cannot use an evaluator source lock")
	}
	ctx, cancel := signalContext()
	defer cancel()
	// Every evaluator base image release starts here (build-base.sh).
	if err := requireRoundReleaseReady(ctx, filepath.Join(repositoriesRoot, "server"), competitionRoundPreparationOpen); err != nil {
		fatalf("source record round release: %s", err)
	}
	manifest, err := loadSourceManifest(sourceConfig)
	if err != nil {
		fatalf("source record config: %s", err)
	}
	if manifest.Staging != staging {
		fatalf("source record requires explicit mode to match the frozen manifest")
	}
	if err := verifyRemoteSourceEpoch(manifest, epochNumber, repositoriesRoot); err != nil {
		fatalf("source record remote verification: %s", err)
	}
	epoch, err := manifest.epoch(epochNumber)
	if err != nil {
		fatalf("source record config: %s", err)
	}
	if err := verifyFrozenSourceGraphForMode(ctx, filepath.Join(repositoriesRoot, "server"), epoch.Repositories.Server.Commit, manifest.Staging); err != nil {
		fatalf("source record measured dependency graph: %s", err)
	}
	result := sourceRecord{
		G2VolumePolicy:                epoch.G2VolumePolicy,
		WorkCoveragePolicy:            epoch.WorkCoveragePolicy,
		Schema:                        1,
		Staging:                       manifest.Staging,
		Epoch:                         epochNumber,
		Branch:                        manifest.EvaluationSource.Branch,
		SignificantImprovementPercent: epoch.SignificantImprovementPercent,
		Repositories:                  epoch.Repositories.commitsForMode(manifest.Staging),
	}
	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		fatalf("encode source record: %s", err)
	}
	fmt.Printf("%s\n", encoded)
}

// runStagingSourceCheck proves that every legacy pre-production source branch is an
// exact immutable alias of baseline epoch zero. It reads remote refs without
// requiring or modifying any long-lived operator checkout.
func runStagingSourceCheck(opts docopt.Opts) {
	epochNumber, err := configuredEpoch(opts)
	if err != nil || epochNumber != 0 {
		fatalf("staging source epoch must be 0")
	}
	sourceConfig, repositoriesRoot, sourceLock, err := configuredSourcePaths(opts)
	if err != nil {
		fatalf("staging source paths: %s", err)
	}
	if sourceLock != "" {
		fatalf("staging source check is host-only and cannot use an evaluator source lock")
	}
	manifest, err := loadSourceManifest(sourceConfig)
	if err != nil {
		fatalf("staging source config: %s", err)
	}
	if err := verifyRemoteSourceEpochBranchHead(
		manifest,
		epochNumber,
		repositoriesRoot,
		stagingEvaluationSourceBranch,
	); err != nil {
		fatalf("staging source remote verification: %s", err)
	}
	epoch, err := manifest.epoch(epochNumber)
	if err != nil {
		fatalf("staging source config: %s", err)
	}
	result := sourceRecord{
		G2VolumePolicy:                epoch.G2VolumePolicy,
		WorkCoveragePolicy:            epoch.WorkCoveragePolicy,
		Schema:                        1,
		Epoch:                         epochNumber,
		Branch:                        stagingEvaluationSourceBranch,
		SignificantImprovementPercent: epoch.SignificantImprovementPercent,
		Repositories:                  epoch.Repositories.commits(),
	}
	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		fatalf("encode staging source record: %s", err)
	}
	fmt.Printf("%s\n", encoded)
}
