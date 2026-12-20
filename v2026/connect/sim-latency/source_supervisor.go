// Wires the durable v2 reconciler to private Git staging and an explicitly
// pinned deployment/preparation adapter. Nothing activates by default.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"gopkg.in/yaml.v3"
)

// Keeps trusted deployment programs outside candidate workspaces. Their hashes
// are prospectively configured, never read from a submission or review bundle.
type sourceSupervisorRuntime struct {
	settings          *controller.Settings
	store             controller.PostgresStore
	stateDirectory    string
	repositoriesRoot  string
	sourceConfig      string
	workerCommand     string
	workerSha256      string
	processSettings   sourceSupervisorProcessSettings
	prepareCommand    string
	prepareSha256     string
	reviewCommand     string
	reviewSha256      string
	reviewerTokenFile string
	reviewApiUrl      string
	buildCommand      string
	buildSha256       string
}

// Current trusted control binaries exceed 64 MiB. Hash streams stay bounded.
const maximumAutomationExecutableBytes int64 = 256 * 1024 * 1024

// Runs a bounded, cancellation-aware trusted integration without a shell.
func runSourceSupervisorCommand(ctx context.Context, path, expectedDigest string, request any) error {
	_, err := runSourceSupervisorProcess(ctx, path, expectedDigest, request, nil, nil, false)
	return err
}

// The optional environment is an allowlist for isolated candidate-build
// brokers; candidate code must never inherit the main control-plane environment.
func runSourceSupervisorProgram(ctx context.Context, path, expectedDigest string, request any, environment []string) ([]byte, error) {
	return runSourceSupervisorProgramArguments(ctx, path, expectedDigest, request, environment, nil)
}

// Arguments are fixed trusted protocol selectors, never strings from a review
// or candidate. SIGTERM gives the worker time to join containment cleanup.
func runSourceSupervisorProgramArguments(ctx context.Context, path, expectedDigest string, request any, environment, arguments []string) ([]byte, error) {
	return runSourceSupervisorProcess(ctx, path, expectedDigest, request, environment, arguments, true)
}

// The worker returns status, not a machine document. Both of its log streams
// must remain drained for the full epoch, independently of retained log bounds.
func runSourceSupervisorWorkerCommand(ctx context.Context, path, expectedDigest string, request controller.CompetitionSupervisorWorkerRequest) error {
	return runSourceSupervisorWorkerCommandWithSettings(ctx, path, expectedDigest, request, defaultSourceSupervisorProcessSettings())
}

// The owning supervisor supplies the same join budget as its pinned worker role.
func runSourceSupervisorWorkerCommandWithSettings(ctx context.Context, path, expectedDigest string, request controller.CompetitionSupervisorWorkerRequest, settings sourceSupervisorProcessSettings) error {
	_, err := runSourceSupervisorProcessWithSettings(ctx, path, expectedDigest, request, nil, []string{"--supervisor-request"}, false, settings)
	return err
}

// Verify an immutable executable without running it; qualifier admission uses
// this same gate before starting expensive build work and again before launch.
func verifySourceSupervisorProgram(path, expectedDigest string) error {
	if !filepath.IsAbs(path) || !validSha256(expectedDigest) {
		return errors.New("pinned automation integration is not configured")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Mode().Perm()&0o111 == 0 || info.Size() > maximumAutomationExecutableBytes {
		return errors.New("automation integration must be a non-writable regular executable")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, hashErr := io.Copy(hash, io.LimitReader(file, maximumAutomationExecutableBytes+1))
	closeErr := file.Close()
	if hashErr != nil || closeErr != nil || hex.EncodeToString(hash.Sum(nil)) != expectedDigest {
		return errors.New("automation integration executable digest does not match")
	}
	return nil
}

// Recheck the executable immediately before every launch, including after an
// earlier preflight accepted the independently configured qualification hook.
func runSourceSupervisorProcess(ctx context.Context, path, expectedDigest string, request any, environment, arguments []string, machineOutput bool) ([]byte, error) {
	return runSourceSupervisorProcessWithSettings(ctx, path, expectedDigest, request, environment, arguments, machineOutput, defaultSourceSupervisorProcessSettings())
}

// Settings belong to this invocation, including the worker's post-cancel join.
func runSourceSupervisorProcessWithSettings(ctx context.Context, path, expectedDigest string, request any, environment, arguments []string, machineOutput bool, settings sourceSupervisorProcessSettings) ([]byte, error) {
	if err := verifySourceSupervisorProgram(path, expectedDigest); err != nil {
		return nil, err
	}
	requestBytes, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	command, err := sourceSupervisorProcessCommand(ctx, path, arguments, settings)
	if err != nil {
		return nil, err
	}
	command.Env = environment
	command.Stdin = bytes.NewReader(requestBytes)
	output := &sourceSupervisorOutput{limit: 1024 * 1024}
	diagnostics := &sourceSupervisorOutput{limit: 64 * 1024, tail: true, digest: sha256.New()}
	command.Stdout = output
	command.Stderr = diagnostics
	if err := command.Run(); err != nil {
		failure := &sourceSupervisorProcessFailure{cause: err, stdoutTruncated: output.exceeded, stderrTruncated: diagnostics.exceeded,
			stderrBytes: diagnostics.totalBytes, stderrSha256: hex.EncodeToString(diagnostics.digest.Sum(nil))}
		if len(arguments) == 1 && arguments[0] == "--supervisor-request" {
			lines := bytes.Split(diagnostics.content, []byte{'\n'})
			for index := len(lines) - 1; index >= 0; index-- {
				if report, decodeError := controller.DecodeCompetitionWorkerFailureReport(lines[index]); decodeError == nil {
					failure.workerFailure = report
					break
				}
			}
		}
		return nil, failure
	}
	if machineOutput && output.exceeded {
		return nil, errors.New("trusted automation integration output exceeds its bound")
	}
	return output.content, nil
}

// Each stream has one os/exec copy goroutine; the parent reads only after Wait
// joins it. Discarding excess bytes must not produce SIGPIPE in a trusted child.
type sourceSupervisorOutput struct {
	limit      int
	content    []byte
	exceeded   bool
	tail       bool
	digest     hash.Hash
	totalBytes uint64
}

// Retains a bounded prefix but acknowledges every byte so draining continues.
func (self *sourceSupervisorOutput) Write(content []byte) (int, error) {
	self.totalBytes += uint64(len(content))
	if self.digest != nil {
		_, _ = self.digest.Write(content)
	}
	if self.tail {
		self.exceeded = self.exceeded || len(self.content)+len(content) > self.limit
		if len(content) >= self.limit {
			self.content = append(self.content[:0], content[len(content)-self.limit:]...)
		} else {
			retained := min(len(self.content), self.limit-len(content))
			copy(self.content, self.content[len(self.content)-retained:])
			self.content = append(self.content[:retained], content...)
		}
		return len(content), nil
	}
	remaining := max(0, self.limit-len(self.content))
	retained := min(remaining, len(content))
	self.content = append(self.content, content[:retained]...)
	self.exceeded = self.exceeded || retained < len(content)
	return len(content), nil
}

// Error formatting exposes only process status, truncation and an opaque log
// digest. The separate validated worker document contains no raw stderr bytes.
type sourceSupervisorProcessFailure struct {
	cause                            error
	stdoutTruncated, stderrTruncated bool
	stderrBytes                      uint64
	stderrSha256                     string
	workerFailure                    *controller.CompetitionWorkerFailureReport
}

// Preserve the actual child status without reflecting any private log line.
func (self *sourceSupervisorProcessFailure) Error() string {
	return fmt.Sprintf("trusted automation integration failed: %v (stdout_truncated=%t stderr_truncated=%t stderr_bytes=%d stderr_sha256=%s)",
		self.cause, self.stdoutTruncated, self.stderrTruncated, self.stderrBytes, self.stderrSha256)
}

// Existing callers retain exact exec and cancellation error inspection.
func (self *sourceSupervisorProcessFailure) Unwrap() error { return self.cause }

// The report formatter receives a copy; neither raw stderr nor a retained
// child-output pointer crosses this optional diagnostic interface.
func (self *sourceSupervisorProcessFailure) CompetitionWorkerFailure() *controller.CompetitionWorkerFailureReport {
	if self.workerFailure == nil {
		return nil
	}
	copy := *self.workerFailure
	if copy.WorkerFenceOwner != nil {
		owner := *copy.WorkerFenceOwner
		owner.StoreAttempts = slices.Clone(owner.StoreAttempts)
		copy.WorkerFenceOwner = &owner
	}
	return &copy
}

// Historical policy may carry at its source deadline. Elected-winner policy
// instead builds only its actual approved winner; missing readiness blocks.
func (self *sourceSupervisorRuntime) chooseSource(ctx context.Context, lease model.CompetitionSupervisorLease, snapshot *controller.CompetitionSupervisorSnapshot, transition model.CompetitionSupervisorTransition) (*model.CompetitionSourceActivation, error) {
	current := snapshot.CurrentSource
	if current == nil {
		return nil, errors.New("initial reviewed source activation must be explicitly provisioned before automation")
	}
	if err := validateSourceActivationMode(current, self.settings); err != nil {
		return nil, err
	}
	if transition.TargetEpoch == 1 {
		if current.TargetEpoch != 1 || current.State != "active" {
			return nil, errors.New("initial source pointer is not active for epoch one")
		}
		return current, nil
	}
	// A crash after the database intent but before the checkpoint resumes that
	// same intent. It does not select current remote heads or restage commits.
	existing, err := self.store.SourceActivationForTarget(ctx, self.settings, transition.TargetEpoch)
	if err == nil && existing != nil {
		if err := validateSourceActivationMode(existing, self.settings); err != nil {
			return nil, err
		}
		if existing.TargetEpoch != transition.TargetEpoch || existing.ExpectedGeneration != current.Generation {
			return nil, errors.New("pending source intent conflicts with the current successor")
		}
		return existing, nil
	}
	if err != nil && !errors.Is(err, controller.ErrNotFound) {
		return nil, err
	}
	generation, err := self.store.NextSourceActivationGeneration(ctx, self.settings)
	if err != nil {
		return nil, err
	}
	finalRoot := filepath.Join(self.stateDirectory, "source-"+strconv.FormatInt(generation, 10))
	intentPath := filepath.Join(finalRoot, "activation.json")
	if content, readErr := readSourceFile(intentPath); readErr == nil {
		var intent model.CompetitionSourceActivation
		if err := decodeStrictJSONBytes(content, &intent, "source activation recovery"); err != nil {
			return nil, err
		}
		if intent.Generation != generation || intent.TargetEpoch != transition.TargetEpoch || intent.ExpectedGeneration != current.Generation {
			return nil, errors.New("staged activation has a conflicting identity")
		}
		if err := validateSourceActivationMode(&intent, self.settings); err != nil {
			return nil, err
		}
		return &intent, nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return nil, readErr
	}
	if _, err := os.Lstat(finalRoot); err == nil {
		return nil, errors.New("incomplete private staging exists without a sealed intent; retain evidence and repair before retry")
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var electedProposal *reviewedSourceProposal
	if snapshot.WinnerReview != nil && snapshot.WinnerReview.CurrentDecision.SelectedJobId != nil {
		state := snapshot.WinnerReview
		if state.ApprovedReviewId == nil || state.ApprovedReview == nil || transition.WinnerReview == nil ||
			state.ApprovedReview.Request.JobId != *state.CurrentDecision.SelectedJobId {
			return nil, errors.New("elected winner must have genuine affirmative source approval")
		}
		if err := self.ensureWinnerProposal(ctx, state.ApprovedReviewId.String()); err != nil {
			return nil, err
		}
		electedProposal, err = self.readySourceProposalForWinner(ctx, current, time.Now().UTC(), state.ApprovedReviewId.String(), state.CurrentDecision.SelectedJobId.String())
		if err != nil {
			return nil, err
		}
		if electedProposal == nil {
			return nil, errors.New("approved elected winner has no authenticated isolated build proposal")
		}
	}
	// Unpublished incomplete attempts remain private audit material. Only a
	// complete, fsynced directory is atomically installed at the recovery path.
	root, origins, err := newSourceStage(ctx, self.stateDirectory, ".source-"+strconv.FormatInt(generation, 10)+"-", self.repositoriesRoot, self.sourceConfig, current.Staging)
	if err != nil {
		return nil, err
	}
	manifest := &sourceManifest{}
	decoder := yaml.NewDecoder(bytes.NewReader(current.Manifest))
	decoder.KnownFields(true)
	if err := decoder.Decode(manifest); err != nil {
		return nil, err
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("active source manifest has trailing yaml content")
	}
	if err := validateSourceManifest(manifest); err != nil {
		return nil, err
	}
	if manifest.Schema != 2 || manifest.Staging != current.Staging {
		return nil, errors.New("v2 supervisor requires an explicitly provisioned v2 baseline manifest")
	}
	lockedGeneration, err := manifest.generation(current.SourceGeneration)
	if err != nil || lockedGeneration.SourceLockSha256 != current.SourceLockSha256 || !sourceMarginMatches(lockedGeneration.SignificantImprovementPercent, current.Threshold) {
		return nil, errors.New("active source pointer disagrees with its immutable manifest")
	}
	reason, rewardDigest := "review_pending", ""
	if snapshot.Round != nil {
		result, err := self.store.SealAndElect(ctx, self.settings, snapshot.Round.RoundId)
		if err != nil {
			return nil, err
		}
		if len(result.Decisions) == 0 {
			return nil, errors.New("sealed round has no authoritative reward revision")
		}
		decision := result.Decisions[len(result.Decisions)-1]
		rewardDigest = decision.DecisionSha256
		if snapshot.WinnerReview != nil && rewardDigest != snapshot.WinnerReview.CurrentDecision.DecisionSha256 {
			return nil, errors.New("winner changed while staging source")
		}
		if decision.SelectedJobId == nil {
			reason = "no_reward_winner"
		}
	}
	preparedAt := time.Now().UTC()
	intent := &model.CompetitionSourceActivation{
		G2VolumePolicy: current.G2VolumePolicy, SimulatorSha256: current.SimulatorSha256, ScorerSha256: current.ScorerSha256,
		WorkCoveragePolicy: current.WorkCoveragePolicy.Clone(),
		Environment:        current.Environment, CompetitionId: current.CompetitionId, SeasonId: current.SeasonId,
		Staging: current.Staging, StagingRoundWindowSeconds: current.StagingRoundWindowSeconds, StagingPreparationSeconds: current.StagingPreparationSeconds,
		Generation: generation, ExpectedGeneration: current.Generation, SourceGeneration: current.SourceGeneration, TargetEpoch: transition.TargetEpoch,
		TargetRoundId: server.NewId(),
		Kind:          "reviewed_source_carry_forward", Reason: reason, BaseSourceLockSha256: current.SourceLockSha256, SourceLockSha256: current.SourceLockSha256,
		Commits: current.Commits, RewardDecisionDigest: rewardDigest, Threshold: current.Threshold, ThresholdEvidenceSha256: current.ThresholdEvidenceSha256,
		EvaluatorImageDigest: current.EvaluatorImageDigest, HostQualificationSha256: current.HostQualificationSha256, PreparedAt: preparedAt,
		GitRefs: map[string]model.CompetitionSourceGitRef{},
	}
	if snapshot.WinnerReview != nil {
		intent.WinnerReviewPolicy = snapshot.WinnerReview.Policy.WinnerReviewPolicy
		intent.WinnerReview = transition.WinnerReview
	}
	var proposal *reviewedSourceProposal
	if snapshot.WinnerReview != nil {
		proposal = electedProposal
	} else if transition.Reason == "safe_carry_forward_after_unpublished_promotion" {
		intent.Reason = "readiness_fallback"
	} else {
		proposal, err = self.readySourceProposal(ctx, current, transition.SourceChoiceAt)
		if err != nil {
			return nil, err
		}
	}
	selectedMargin := lockedGeneration.SignificantImprovementPercent
	if proposal != nil {
		intent.Kind, intent.Reason = "reviewed_source_promotion", "ready_reviewed_source"
		intent.SourceGeneration = current.SourceGeneration + 1
		intent.SourceLockSha256, intent.Commits = proposal.SourceLockSha256, proposal.Commits
		intent.ReviewId, intent.ReviewDecisionDigest = &proposal.ReviewId, proposal.ReviewDecisionDigest
		intent.ApprovedPatchSha256 = proposal.PatchSha256
		intent.CandidatePathBase = proposal.CandidatePathBase
		intent.EvaluatedImageDigest = proposal.EvaluatedImageDigest
		intent.EvaluatorImageDigest, intent.HostQualificationSha256 = proposal.BuildReceipt.EvaluatorImageDigest, proposal.BuildReceipt.HostQualificationSha256
		if proposal.BuildReceipt.SimulatorSha256 != "" {
			intent.SimulatorSha256, intent.ScorerSha256 = proposal.BuildReceipt.SimulatorSha256, proposal.BuildReceipt.SimulatorSha256
		}
		intent.BuildReadyAt = proposal.ReadyAt
		if !intent.Staging {
			selectedMargin = proposal.Significance.RecommendedNextEpochTakeoverMarginPercent
		}
		intent.Threshold, intent.ThresholdEvidenceSha256 = selectedMargin/100, proposal.Significance.ScoreSha256
		manifest.EvaluationSource.Generations = append(manifest.EvaluationSource.Generations, reviewedGenerationForProposal(current, proposal))
		if err := copyReviewedSourcePatch(proposal, root); err != nil {
			return nil, err
		}
	}
	stagedRoots := map[string]string{}
	for _, repository := range sourceRepositoryNamesForMode(intent.Staging) {
		stagedRoot := filepath.Join(root, repository)
		origin := origins[repository]
		cloneSource := origin
		if proposal != nil {
			cloneSource = proposal.StagedRoots[repository]
			if !filepath.IsAbs(cloneSource) {
				return nil, errors.New("reviewed proposal lost its private source clone")
			}
		}
		if _, err := sourceGitNetworkText(ctx, root, "-c", "core.fsync=all", "clone", "--template=", "--quiet", "--no-checkout", "--no-hardlinks", cloneSource, stagedRoot); err != nil {
			return nil, err
		}
		if _, err := sourceGitText(ctx, stagedRoot, "remote", "set-url", "origin", origin); err != nil {
			return nil, err
		}
		if err := os.Chmod(stagedRoot, 0o700); err != nil {
			return nil, err
		}
		if _, err := sourceGitText(ctx, stagedRoot, "checkout", "--quiet", "--detach", intent.Commits[repository]); err != nil {
			return nil, err
		}
		stagedRoots[repository] = stagedRoot
	}
	if err := self.instrumentSelectedSource(ctx, current, intent, manifest, stagedRoots); err != nil {
		return nil, err
	}
	intent.SourceDecisionDigest, err = model.CompetitionAutomationDigest(struct {
		Staging              bool      `json:"staging,omitempty"`
		Generation           int64     `json:"generation"`
		TargetEpoch          int       `json:"target_epoch"`
		SourceLockSha256     string    `json:"source_lock_sha256"`
		RewardDecisionDigest string    `json:"reward_decision_digest"`
		Kind                 string    `json:"kind"`
		TargetRoundId        server.Id `json:"target_round_id"`
	}{Staging: intent.Staging, Generation: generation, TargetEpoch: intent.TargetEpoch, SourceLockSha256: intent.SourceLockSha256, RewardDecisionDigest: rewardDigest, Kind: intent.Kind, TargetRoundId: intent.TargetRoundId})
	if err != nil {
		return nil, err
	}
	manifest.EvaluationSource.Rounds = append(manifest.EvaluationSource.Rounds, reviewedSourceRound{
		G2VolumePolicy:     intent.G2VolumePolicy,
		WorkCoveragePolicy: intent.WorkCoveragePolicy.Clone(),
		Epoch:              intent.TargetEpoch, SourceGeneration: intent.SourceGeneration, ActivationGeneration: intent.Generation,
		SourceDecisionDigest: intent.SourceDecisionDigest, Kind: intent.Kind, Reason: intent.Reason, RewardDecisionDigest: rewardDigest,
		SourceLockSha256: intent.SourceLockSha256, SignificantImprovementPercent: selectedMargin,
	})
	if err := validateSourceManifest(manifest); err != nil {
		return nil, err
	}
	manifestBytes, err := yaml.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	manifestDigest := sha256.Sum256(manifestBytes)
	intent.Manifest, intent.ManifestSha256 = manifestBytes, hex.EncodeToString(manifestDigest[:])
	publication := &sourcePublicationIntent{Schema: 2, Staging: intent.Staging, ActivationGeneration: generation, SourceDecisionDigest: intent.SourceDecisionDigest, ManifestSha256: intent.ManifestSha256, TrustedInstrument: intent.TrustedInstrument}
	if proposal != nil {
		publication.ApprovedPatchSha256, publication.ApprovedPatchPath = proposal.PatchSha256, filepath.Join(finalRoot, "canonical.patch")
		publication.CandidatePathBase = proposal.CandidatePathBase
	}
	for _, repository := range sourceRepositoryNamesForMode(intent.Staging) {
		ref := model.CompetitionSourceGitRef{Branch: sourceBranch(intent.Staging), ExpectedCommit: current.Commits[repository], Commit: intent.Commits[repository]}
		intent.GitRefs[repository] = ref
		publication.Refs = append(publication.Refs, sourcePublicationRef{Repository: repository, Branch: ref.Branch, ExpectedCommit: ref.ExpectedCommit, Commit: ref.Commit, StagedRoot: filepath.Join(finalRoot, repository)})
	}
	stagedConfig := filepath.Join(root, "config")
	intent.ConfigExpectedCommit, intent.ManifestCommit, err = stageFreshSourceConfig(ctx, origins["config"], stagedConfig, current, manifestBytes, fmt.Sprintf("competition: %s for epoch %d", intent.Kind, intent.TargetEpoch))
	if err != nil {
		return nil, err
	}
	intent.GitRefs["config"] = model.CompetitionSourceGitRef{Branch: "main", ExpectedCommit: intent.ConfigExpectedCommit, Commit: intent.ManifestCommit}
	publication.Refs = append(publication.Refs, sourcePublicationRef{Repository: "config", Branch: "main", ExpectedCommit: intent.ConfigExpectedCommit, Commit: intent.ManifestCommit, StagedRoot: filepath.Join(finalRoot, "config")})
	journalPath := filepath.Join(root, "publication.json")
	if err := saveSourcePublicationIntent(journalPath, publication); err != nil {
		return nil, err
	}
	journalBytes, err := readSourceFile(journalPath)
	if err != nil {
		return nil, err
	}
	journalDigest := sha256.Sum256(journalBytes)
	intent.PublicationJournalSha256 = hex.EncodeToString(journalDigest[:])
	intentBytes, err := json.MarshalIndent(intent, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writePrivateReviewFile(filepath.Join(root, "activation.json"), append(intentBytes, '\n')); err != nil {
		return nil, err
	}
	rootFile, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	syncErr := rootFile.Sync()
	closeErr := rootFile.Close()
	if syncErr != nil {
		return nil, syncErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if _, err := self.store.RenewAutomationLease(ctx, self.settings, lease, time.Minute); err != nil {
		return nil, err
	}
	if err := os.Rename(root, finalRoot); err != nil {
		return nil, err
	}
	stateFile, err := os.Open(self.stateDirectory)
	if err != nil {
		return nil, err
	}
	defer stateFile.Close()
	if err := stateFile.Sync(); err != nil {
		return nil, err
	}
	return intent, nil
}

// Replays exact refs and records durable local receipts. The database rechecks
// source approval each time, including after remote pushes but before activation.
func (self *sourceSupervisorRuntime) publishSource(ctx context.Context, lease model.CompetitionSupervisorLease, intent *model.CompetitionSourceActivation) error {
	if err := validateSourceActivationMode(intent, self.settings); err != nil {
		return err
	}
	if intent.State == "abandoned" {
		return errors.New("source publication intent was durably abandoned")
	}
	root := filepath.Join(self.stateDirectory, "source-"+strconv.FormatInt(intent.Generation, 10))
	publication, err := loadSourcePublicationIntent(filepath.Join(root, "publication.json"), intent.PublicationJournalSha256)
	if err != nil {
		return err
	}
	if publication.Staging != intent.Staging || publication.ActivationGeneration != intent.Generation || publication.SourceDecisionDigest != intent.SourceDecisionDigest || publication.ManifestSha256 != intent.ManifestSha256 || publication.ApprovedPatchSha256 != intent.ApprovedPatchSha256 {
		return errors.New("publication journal is not the authenticated source intent")
	}
	if publication.CandidatePathBase != intent.CandidatePathBase {
		return errors.New("publication journal candidate path base differs from its durable evaluated-source authorization")
	}
	publicationProof, proofErr := model.CompetitionAutomationDigest(publication.TrustedInstrument)
	intentProof, intentProofErr := model.CompetitionAutomationDigest(intent.TrustedInstrument)
	if proofErr != nil || intentProofErr != nil || publicationProof != intentProof {
		return errors.New("publication journal substituted trusted instrument proof")
	}
	if publication.Bootstrap != (intent.Kind == "baseline") {
		return errors.New("publication bootstrap flag differs from authorized source kind")
	}
	for _, ref := range publication.Refs {
		expected, ok := intent.GitRefs[ref.Repository]
		if !ok || expected.Branch != ref.Branch || expected.ExpectedCommit != ref.ExpectedCommit || expected.Commit != ref.Commit {
			return errors.New("publication ref differs from durable expected-ref intent")
		}
	}
	backend := &gitSourcePublicationBackend{
		patchPolicy: self.settings.PatchPolicy,
		authorize: func(ctx context.Context, _ *sourcePublicationIntent) error {
			if _, err := self.store.RenewAutomationLease(ctx, self.settings, lease, time.Minute); err != nil {
				return err
			}
			_, err := self.store.RecordSourceIntent(ctx, self.settings, lease, *intent)
			return err
		},
		receipt: func(_ context.Context, ref sourcePublicationRef, _ *sourcePublicationIntent) error {
			path := filepath.Join(root, "published-"+ref.Repository+".json")
			content, err := json.Marshal(ref)
			if err != nil {
				return err
			}
			if existing, err := os.ReadFile(path); err == nil {
				if !bytes.Equal(existing, content) {
					return errors.New("publication receipt conflicts")
				}
				return nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return writePrivateReviewFile(path, content)
		},
	}
	return reconcileSourcePublication(ctx, publication, backend)
}

// Only an entirely unpublished promotion may be abandoned. The proof is
// retained before the fenced database operation; any advanced ref leaves the
// original intent blocked/retryable and can never trigger a remote rewind.
func (self *sourceSupervisorRuntime) fallbackSource(ctx context.Context, lease model.CompetitionSupervisorLease, intent *model.CompetitionSourceActivation, reason string) (bool, error) {
	if err := validateSourceActivationMode(intent, self.settings); err != nil {
		return false, err
	}
	if intent.Kind != "reviewed_source_promotion" {
		return false, nil
	}
	if intent.State == "abandoned" {
		return true, nil
	}
	root := filepath.Join(self.stateDirectory, "source-"+strconv.FormatInt(intent.Generation, 10))
	publication, err := loadSourcePublicationIntent(filepath.Join(root, "publication.json"), intent.PublicationJournalSha256)
	if err != nil {
		return false, err
	}
	if publication.Staging != intent.Staging || publication.ActivationGeneration != intent.Generation || publication.SourceDecisionDigest != intent.SourceDecisionDigest || publication.ManifestSha256 != intent.ManifestSha256 || publication.Bootstrap {
		return false, errors.New("fallback journal differs from authenticated source intent")
	}
	for _, ref := range publication.Refs {
		expected, ok := intent.GitRefs[ref.Repository]
		if !ok || ref.ExpectedCommit != expected.ExpectedCommit || ref.Commit != expected.Commit || ref.Branch != expected.Branch {
			return false, errors.New("fallback ref differs from durable expected-ref intent")
		}
	}
	proof, err := probeUnpublishedSource(ctx, publication, &gitSourcePublicationBackend{})
	if err != nil {
		return false, err
	}
	proofPath := filepath.Join(root, "unpublished-proof.json")
	if existing, err := readSourceFile(proofPath); err == nil {
		if !bytes.Equal(existing, proof) {
			return false, errors.New("fallback proof conflicts with retained evidence")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	} else if err := writePrivateReviewFile(proofPath, proof); err != nil {
		return false, err
	}
	directory, err := os.Open(root)
	if err != nil {
		return false, err
	}
	err = directory.Sync()
	directory.Close()
	if err != nil {
		return false, err
	}
	digest := sha256.Sum256(proof)
	if err := self.store.AbandonSourceIntent(ctx, self.settings, lease, intent.Generation, reason, hex.EncodeToString(digest[:])); err != nil {
		return false, err
	}
	return true, nil
}

// Deployment/preparation must install exact runtime envelopes, obtain each API
// acknowledgment, and independently qualify the worker. Missing integration
// leaves a durable preparation_blocked checkpoint instead of opening a round.
func (self *sourceSupervisorRuntime) prepareSource(ctx context.Context, lease model.CompetitionSupervisorLease, intent *model.CompetitionSourceActivation) error {
	if err := validateSourceActivationMode(intent, self.settings); err != nil {
		return err
	}
	if _, err := self.store.RenewAutomationLease(ctx, self.settings, lease, time.Minute); err != nil {
		return err
	}
	return runSourceSupervisorCommand(ctx, self.prepareCommand, self.prepareSha256, struct {
		Operation string                             `json:"operation"`
		Intent    *model.CompetitionSourceActivation `json:"intent"`
		Lease     model.CompetitionSupervisorLease   `json:"lease"`
	}{Operation: "propagate_and_qualify", Intent: intent, Lease: lease})
}

// This purpose publishes the same exact retained envelope and obtains only
// the real API acknowledgment. Runtime qualification is a later operation of
// the independently pinned preparation broker, not a fabricated worker ACK.
func (self *sourceSupervisorRuntime) prepareIntake(ctx context.Context, lease model.CompetitionSupervisorLease, intent *model.CompetitionSourceActivation) error {
	if err := validateSourceActivationMode(intent, self.settings); err != nil {
		return err
	}
	if _, err := self.store.RenewAutomationLease(ctx, self.settings, lease, time.Minute); err != nil {
		return err
	}
	return runSourceSupervisorCommand(ctx, self.prepareCommand, self.prepareSha256, controller.CompetitionPreparationRequest{Operation: "propagate_intake", Intent: *intent, Lease: lease})
}

// Preparation-only is an explicit one-step boundary, never a continuously
// running supervisor whose later reconciliation could activate prepared source.
func sourceSupervisorPreparationMode(opts docopt.Opts) (bool, error) {
	preparationOnly := optBool(opts, "--prepare-only")
	if preparationOnly && !optBool(opts, "--once") {
		return false, errors.New("--prepare-only requires --once")
	}
	return preparationOnly, nil
}

// Starts only after explicit enablement and frozen v2 policy approval. Command
// digests are deployment settings, never content provided by a candidate.
func runSourceSupervisor(opts docopt.Opts) {
	preparationOnly, modeErr := sourceSupervisorPreparationMode(opts)
	if modeErr != nil {
		fatalf("supervisor mode: %s", modeErr)
	}
	if !optBool(opts, "--enable-automation") {
		fatalf("supervisor is disabled; explicit --enable-automation and approved v2 configuration are required")
	}
	processSettings, err := sourceSupervisorProcessSettingsFromOptions(opts)
	if err != nil {
		fatalf("supervisor process settings: %s", err)
	}
	settings, store, err := loadCompetitionControl()
	if err != nil {
		fatalf("supervisor settings: %s", err)
	}
	if !settings.AutomationPolicy.Enabled {
		fatalf("competition automation policy is disabled")
	}
	stateDirectory, err := filepath.Abs(optString(opts, "--state-dir", ""))
	if err != nil || optString(opts, "--state-dir", "") == "" {
		fatalf("supervisor requires --state-dir")
	}
	if err := os.MkdirAll(stateDirectory, 0o700); err != nil {
		fatalf("supervisor state: %s", err)
	}
	info, err := os.Lstat(stateDirectory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		fatalf("supervisor state directory must be private")
	}
	sourceConfig, repositoriesRoot, sourceLock, err := configuredSourcePathsForMode(opts, settings.AutomationPolicy.Staging)
	if err != nil || sourceLock != "" {
		fatalf("supervisor requires host-only source paths: %v", err)
	}
	runtime := &sourceSupervisorRuntime{
		settings: settings, store: store, stateDirectory: stateDirectory, repositoriesRoot: repositoriesRoot, sourceConfig: sourceConfig,
		workerCommand: optString(opts, "--worker-command", ""), workerSha256: optString(opts, "--worker-sha256", ""),
		processSettings: processSettings,
		prepareCommand:  optString(opts, "--prepare-command", ""), prepareSha256: optString(opts, "--prepare-sha256", ""),
		reviewCommand: optString(opts, "--review-command", ""), reviewSha256: optString(opts, "--review-sha256", ""),
		reviewerTokenFile: optString(opts, "--reviewer-token-file", ""), reviewApiUrl: optString(opts, "--review-api-url", "https://api.bringyour.com"),
		buildCommand: optString(opts, "--build-command", ""), buildSha256: optString(opts, "--build-sha256", ""),
	}
	if model.IsCompetitionWinnerReviewPolicy(settings.AutomationPolicy.WinnerReviewPolicy) && !preparationOnly {
		if runtime.reviewCommand == "" || !validSha256(runtime.reviewSha256) || runtime.buildCommand == "" || !validSha256(runtime.buildSha256) {
			fatalf("elected-winner supervision requires qualified pinned review and build brokers")
		}
		if _, err := readPrivateToken(runtime.reviewerTokenFile); err != nil {
			fatalf("elected-winner reviewer credential: %s", err)
		}
	}
	driver := &controller.PostgresCompetitionSupervisorDriver{Settings: settings, Store: store, Hooks: controller.CompetitionSupervisorHooks{
		ReviewWinner: runtime.reviewWinner,
		ChooseSource: runtime.chooseSource, PublishSource: runtime.publishSource, PrepareSource: runtime.prepareSource, PrepareIntake: runtime.prepareIntake, FallbackSource: runtime.fallbackSource,
		RunWorker: func(ctx context.Context, lease model.CompetitionSupervisorLease, round model.CompetitionRoundResult) error {
			return runSourceSupervisorWorkerCommandWithSettings(ctx, runtime.workerCommand, runtime.workerSha256, controller.CompetitionSupervisorWorkerRequest{Operation: "run_one_epoch", Round: round, Lease: lease}, runtime.processSettings)
		},
	}}
	var officialReviewRoundId *server.Id
	if value := optString(opts, "--official-review-round-id", ""); value != "" {
		roundId, err := server.ParseId(value)
		if err != nil || roundId == (server.Id{}) || settings.AutomationPolicy.Staging || preparationOnly {
			fatalf("official review requires an exact production round identity")
		}
		officialReviewRoundId = &roundId
	}
	supervisor := &controller.CompetitionSupervisor{Enabled: true, PreparationOnly: preparationOnly, OwnerId: optString(opts, "--owner-id", ""), Driver: driver,
		OfficialReviewRoundId: officialReviewRoundId,
		CleanupGrace:          processSettings.WorkerControlJoinTimeout + processSettings.WorkerHandoffTimeout}
	ctx, cancel := signalContext()
	defer cancel()
	report := func(state string, err error) {
		encoded, _ := controller.MarshalCompetitionSupervisorReport(state, err)
		fmt.Printf("%s\n", encoded)
	}
	if optBool(opts, "--once") {
		state, err := supervisor.Reconcile(ctx)
		report(state, err)
		if err != nil {
			fatalf("supervisor: %s", err)
		}
		return
	}
	if err := supervisor.Run(ctx, report); err != nil && !errors.Is(err, context.Canceled) {
		fatalf("supervisor: %s", err)
	}
}
