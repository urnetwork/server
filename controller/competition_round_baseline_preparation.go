// Round controls are prepared once before the first real job's execution clock.
// A durable reservation names that still-queued job; only a fenced transaction
// may start it and attach the completed control. Public API and schema stay unchanged.
package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Preparation is not a submission attempt and never resets a submission timer.
// Every timeout, retry and evidence bound belongs to this independent owner.
type roundBaselinePreparationSettings struct {
	TotalTimeout, CleanupTimeout, FenceInterval, ArchiveBackoff     time.Duration
	MaximumRecordBytes                                              int64
	MaximumDiagnosticBytes                                          int64
	MaximumManifestBytes, MaximumEvidenceBytes, MaximumRawFileBytes int64
	MaximumArtifacts                                                int
	ArchiveAttempts                                                 int
	Now                                                             func() time.Time
	// Nil uses the production interval; tests drive explicit fence edges.
	FenceNotify <-chan time.Time
}

// Three hours cover control production and retained success; cancellation has
// its own bounded cleanup grace. Candidate execution keeps its full three hours.
func defaultRoundBaselinePreparationSettings() roundBaselinePreparationSettings {
	return roundBaselinePreparationSettings{TotalTimeout: 3 * time.Hour, CleanupTimeout: 2 * time.Minute,
		FenceInterval: 5 * time.Second, ArchiveBackoff: time.Second, MaximumRecordBytes: 8 * 1024 * 1024, MaximumDiagnosticBytes: 4 * 1024 * 1024,
		MaximumManifestBytes: 8 * 1024 * 1024, MaximumEvidenceBytes: 4 * 1024 * 1024 * 1024,
		MaximumRawFileBytes: 512 * 1024 * 1024, MaximumArtifacts: 4096,
		ArchiveAttempts: 3, Now: server.NowUtc}
}

// Only a root-pinned worker CLI configuration can enable this additional role.
// It is intentionally absent from the API settings and frozen round wire schema.
type roundBaselinePreparationPin struct {
	Path   string `json:"path"`
	Sha256 string `json:"sha256"`
}

type roundBaselinePreparationConfig struct {
	ReleaseKind        string                               `json:"release_kind,omitempty"`
	G2VolumePolicy     model.CompetitionG2VolumePolicy      `json:"g2_volume_policy,omitempty"`
	WorkCoveragePolicy *model.CompetitionWorkCoveragePolicy `json:"work_coverage_policy,omitempty"`
	SourceGraphPolicy  model.CompetitionSourceGraphPolicy   `json:"source_graph_policy,omitempty"`
	Schema             int                                  `json:"schema"`
	Kind               string                               `json:"kind"`
	Program            roundBaselinePreparationPin          `json:"program"`
	Dependencies       []roundBaselinePreparationPin        `json:"dependencies"`
	ZeroSampleRecovery *roundBaselinePreparationPin         `json:"zero_sample_recovery,omitempty"`
}

// Runtime-only policy survives source/frozen-settings copies without changing
// the API configuration, manifests or evaluator request format.
type roundBaselinePreparationProfile struct {
	Config   roundBaselinePreparationConfig
	Settings roundBaselinePreparationSettings
	Recovery *roundBaselineRecoveryCapability
}

// Facts from the sealed metadata-preflight v3 producer, not configurable policy.
// The v4 role adds only its independently qualified entry script beside these.
func roundBaselinePreparationDependencyDigests() map[string]string {
	return map[string]string{
		"evaluator.sh":                   "0cccda1d1dcc227f30fda800ddb9bbb28e29dd48cc62885da637fcd4eb4eb00b",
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
}

// Coverage preparation is a new protected release. Historical producer pins
// remain unchanged and cannot authenticate these changed source bytes.
func roundBaselineWorkCoverageDependencyDigests() map[string]string {
	dependencies := roundBaselinePreparationDependencyDigests()
	delete(dependencies, "evaluator.sh")
	// The qualified release is the tree's file, the bytes
	// prepare-round-baseline-work-coverage.sh checks (QD-875, owner decision
	// 267). It is 5d2d9bef since main's epoch 2 release came in, whose producer
	// holds every trusted coverage helper to the validator's own list
	// (connect/sim-latency/launch/EPOCH2-BASELINE-PRODUCER-PREPARATION-2026-11-10.json),
	// and whose bytes the owner had restored (2026-12-08: "Restore sealed
	// bytes"). This entry had been left at d2ad9dc8, as before that at
	// 484a9e2e. No other historical pin changed.
	dependencies["evaluator-work-coverage.sh"] = "5d2d9bef902944eb6db166628dd8bc8adc57ce668f118efd493319af63aa8802"
	return dependencies
}

// A new producer has its own immutable release. The historical program and
// dependency fingerprints above continue to authenticate version-one controls.
func roundBaselinePreparationPolicyDependencies(policy model.CompetitionG2VolumePolicy, coveragePolicies ...*model.CompetitionWorkCoveragePolicy) (map[string]string, string, error) {
	if len(coveragePolicies) == 1 && coveragePolicies[0] != nil {
		if _, err := model.CompetitionScorerVersionForWorkCoverage(policy, coveragePolicies[0]); err != nil {
			return nil, "", err
		}
		return roundBaselineWorkCoverageDependencyDigests(), "prepare-round-baseline-work-coverage.sh", nil
	}
	dependencies := roundBaselinePreparationDependencyDigests()
	switch policy {
	case model.CompetitionG2VolumePolicyLegacy:
		return dependencies, "prepare-round-baseline.sh", nil
	case model.CompetitionG2VolumePolicyMinimumWork:
		delete(dependencies, "evaluator.sh")
		dependencies["evaluator-minimum-work.sh"] = "7780930d44ebc1df5d8f775a75c37aadb2048fc1b9386027615f3ce6b5fe56d4"
		return dependencies, "prepare-round-baseline-minimum-work.sh", nil
	default:
		return nil, "", errors.New("unsupported baseline preparation g2 volume policy")
	}
}

// The releases of the twelve-repository source graph (QD-769, QD-1393), one for
// each scoring policy: a producer whose repository list ends in sidecar and
// operator-core, and the preparation program that pins it. The three historical
// producers above keep their own programs and pins and never authenticate these
// bytes.
func roundBaselineSidecarProducer(policy model.CompetitionG2VolumePolicy, coverage *model.CompetitionWorkCoveragePolicy) (producer string, digest string, program string, err error) {
	if coverage != nil {
		if _, err := model.CompetitionScorerVersionForWorkCoverage(policy, coverage); err != nil {
			return "", "", "", err
		}
		return "evaluator-work-coverage-sidecar.sh", "90285d2ffaadd618118c643d03e7a15ed0c9c039e9e293809230136ba3feaa13", "prepare-round-baseline-work-coverage-sidecar.sh", nil
	}
	switch policy {
	case model.CompetitionG2VolumePolicyLegacy:
		return "evaluator-sidecar.sh", "c789fa3ba4f889c5530116e30002a69a758e0ce8cd5a3aa2fd284cb9315fa2e9", "prepare-round-baseline-sidecar.sh", nil
	case model.CompetitionG2VolumePolicyMinimumWork:
		return "evaluator-minimum-work-sidecar.sh", "22fe793bcf833df42cb341f64ea4f9afeca0fbcd57409f5823a91813fbba8a7e", "prepare-round-baseline-minimum-work-sidecar.sh", nil
	default:
		return "", "", "", errors.New("unsupported baseline preparation g2 volume policy")
	}
}

// The files a producer of the twelve-repository graph runs beside, at the
// bytes of the release this tree holds. It shares no digest map with the
// sealed v3 release: the three helpers that carry the repository list differ,
// and the helpers of this tree read their Docker scope from
// subevaluation-ownership.sh, which the v3 release did not hold.
//
// The patch validator is a compiled binary, built and pinned when the release
// is qualified on the evaluator hosts. Its two digests are empty until then,
// and roundBaselinePreparationReleaseDependencies refuses a release with an
// empty digest, so no configuration can name this release before that.
func roundBaselineSidecarDependencyDigests() map[string]string {
	return map[string]string{
		"network-boundary.sh":            "ab08d9d480600c931e058756fc0c961e3ad1cb36df3d3fd7ea5ad063607f3c6d",
		"compose.yml":                    "f4ca3a5eedfd5f081fbb507fc0102fa03ce11c095b406bcc0f7dc0119b5e0464",
		"hash-local-mount.sh":            "94ee94b9cc42dfe2f7236d49cc24e26b7bd79e9b63c5d582315b7fd1878dcb86",
		"docker-id-map.sh":               "aa65c93074a1694e4c5c84d238cf75f00adef68deb8ba9a343cd5b14c7288658",
		"resource-boundary.sh":           "2d8fee49fff639f7c44d0e865d299cf020e062f6c1fa35933e30d5fb6710db5a",
		"retain-failure-evidence.sh":     "3564892405032dc26eece29854a2b7b3a24e96e939b61f1850d1fceabe2b9829",
		"postgres-init.sh":               "653b81b0fcf2fdaf4a3f4421a252a582484581e3a03463c0fad03186ee14d77c",
		"timeout-budget.sh":              "7f3298edaca3bd31f4e5a02d17fd88ccb66f961e9d8493d9b047426d8fab476d",
		"entrypoint.sh":                  "efbfe1a8dd8fb58b4fef8e57bea205e819dfdf21a85ec31d71d85365cf467758",
		"build-submission.sh":            "20908f266f0a8e433f63d7648f3e8d068d64607f9c8be42078235899f0372710",
		"submission-builder-identity.sh": "97281a179b680778c416f708b2d0abb95810eaa84ed15b87d2644b4467a86c49",
		"prepare-evaluation-source.sh":   "ab38cfc4163c91856f598cb8a194b5a44e5c760a69913ead2d5322b9307386c8",
		"subevaluation-ownership.sh":     "530360de7721995ee4dcf830a5ad1c3355562b6803d968475ed684771f4eca84",
		"Dockerfile.submission":          "a12d9e60e48f8e42a644b49dc82e43c7e43d2853eeae465a9278e6e1372a671f",
		"competitionpatch":               "",
		"competitionpatch.sha256":        "",
	}
}

// The source graph selects the release before the scoring policy selects its
// producer. Omission is the historical graph and its unchanged releases; a
// graph no release was cut for, and a release with a dependency whose digest
// has not been recorded, are refused.
func roundBaselinePreparationReleaseDependencies(graph model.CompetitionSourceGraphPolicy, policy model.CompetitionG2VolumePolicy, coverage *model.CompetitionWorkCoveragePolicy) (map[string]string, string, error) {
	switch graph {
	case model.CompetitionSourceGraphPolicyLegacy:
		return roundBaselinePreparationPolicyDependencies(policy, coverage)
	case model.CompetitionSourceGraphPolicySidecar:
		producer, digest, program, err := roundBaselineSidecarProducer(policy, coverage)
		if err != nil {
			return nil, "", err
		}
		dependencies := roundBaselineSidecarDependencyDigests()
		dependencies[producer] = digest
		for _, pinned := range dependencies {
			if !sha256Pattern.MatchString(pinned) {
				return nil, "", errors.New("the sidecar source graph release is not qualified: a dependency has no recorded digest")
			}
		}
		return dependencies, program, nil
	default:
		return nil, "", errors.New("unsupported baseline preparation source graph policy")
	}
}

// A reservation is append-only database evidence, not a claimed/running job.
// Its identity contains no seed, providers, credentials or caller-selected command.
type roundBaselinePreparation struct {
	Schema        int                              `json:"schema"`
	Kind          string                           `json:"kind"`
	Owner         string                           `json:"owner"`
	WorkerId      string                           `json:"worker_id"`
	JobId         server.Id                        `json:"job_id"`
	RoundId       server.Id                        `json:"round_id"`
	PatchSha256   string                           `json:"patch_sha256"`
	ContextSha256 string                           `json:"context_sha256"`
	WorkerImage   string                           `json:"worker_image_digest"`
	StartedAt     time.Time                        `json:"started_at"`
	Deadline      time.Time                        `json:"deadline"`
	SourceJob     *queuedJob                       `json:"-"`
	Recovery      *roundBaselineRecoveryTransition `json:"-"`
}

// The producer must finish and archive before publication. The archive is a
// baseline-preparation document, never a successful candidate attempt or score.
type preparedRoundBaseline struct {
	BaselineJson           []byte
	BaselineSha256         string
	ArtifactManifest       json.RawMessage
	ArtifactManifestSha256 string
}

// Holds expose only bounded provenance, not stderr, providers or hidden inputs.
type roundBaselinePreparationHold struct {
	Stage                   string `json:"stage"`
	ArtifactManifestSha256  string `json:"artifact_manifest_sha256,omitempty"`
	ArtifactArchiveRetained bool   `json:"artifact_archive_retained"`
}

// Optional private interfaces keep historical workers and Store mocks intact.
// An enabled production worker refuses a store/producer missing this capability.
type roundBaselinePreparationStore interface {
	ReserveRoundBaseline(context.Context, *Settings, string, string) (*roundBaselinePreparation, error)
	CheckRoundBaselinePreparation(context.Context, *Settings, *roundBaselinePreparation) error
	HoldRoundBaselinePreparation(context.Context, *Settings, *roundBaselinePreparation, roundBaselinePreparationHold) error
	ClaimPreparedRoundBaseline(context.Context, *Settings, *roundBaselinePreparation, *preparedRoundBaseline) (*queuedJob, error)
	ReleaseRoundBaselinePreparation(context.Context, *roundBaselinePreparation) error
}

type roundBaselinePreparer interface {
	PrepareRoundBaseline(context.Context, *Settings, *roundBaselinePreparation) (*preparedRoundBaseline, error)
}

var errRoundBaselinePreparationHeld = errors.New("round baseline preparation is held; reconcile original evidence, do not resample")

// A future CLI option may never replace the current startup profile, even if
// the operator accidentally supplies a valid legacy configuration at that path.
func ConfigureCompetitionFutureRoundBaselinePreparation(settings *Settings, path, expected string) error {
	if settings == nil || settings.FutureEpochPolicy == nil {
		return errors.New("future preparation requires an approved future epoch policy")
	}
	copy := *settings
	copy.futureBaselinePreparation = nil
	if err := ConfigureCompetitionRoundBaselinePreparation(&copy, path, expected); err != nil {
		return err
	}
	if copy.futureBaselinePreparation == nil || copy.futureBaselinePreparation.Config.G2VolumePolicy != settings.FutureEpochPolicy.G2VolumePolicy || !reflect.DeepEqual(copy.futureBaselinePreparation.Config.WorkCoveragePolicy, settings.FutureEpochPolicy.WorkCoveragePolicy) ||
		copy.futureBaselinePreparation.Config.SourceGraphPolicy != settings.futureSourceGraphPolicy() {
		return errors.New("future preparation config does not name the separately staged policy")
	}
	settings.futureBaselinePreparation = copy.futureBaselinePreparation
	return nil
}

// Hashes bind the exact frozen round/source/workload and real queued job while
// leaving the hidden seed out of durable reservation/event payloads.
func roundBaselinePreparationContext(settings *Settings, job *queuedJob) (string, error) {
	if settings == nil || job == nil || job.JobId == (server.Id{}) || job.RoundId != job.Round.RoundId {
		return "", errors.New("baseline preparation requires an exact round/job identity")
	}
	var correctedQualificationSha256 string
	if qualification := competitionBaselineQualification(settings, job.RoundId); qualification != settings.EvaluationPolicy.HostQualificationSha256 {
		if job.WorkerImageDigest != settings.epochThreeRuntimeCorrection.WorkerImageDigest {
			return "", errors.New("baseline producer image differs from the approved runtime correction")
		}
		correctedQualificationSha256 = qualification
	}
	content, err := json.Marshal(struct {
		JobId, RoundId                                                              server.Id
		PatchSha256, ProvidersSha256, Commitment, BaseSha, Image, Evaluator, Worker string
		Policy                                                                      json.RawMessage
		CorrectedQualificationSha256                                                string `json:",omitempty"`
	}{JobId: job.JobId, RoundId: job.RoundId, PatchSha256: job.PatchSha256,
		ProvidersSha256: job.Round.ProvidersSha256, Commitment: job.Round.WorkloadCommitment,
		BaseSha: settings.BaseSha, Image: settings.EvaluatorImageDigest,
		Evaluator: settings.EvaluatorCommandSha256, Worker: job.WorkerImageDigest, Policy: job.Round.PolicyJson,
		CorrectedQualificationSha256: correctedQualificationSha256})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:]), nil
}

// A configuration selects a release only by naming its program and every one of
// its pins exactly: a changed seal is no release, and an unqualified release has
// no pins to name.
func checkRoundBaselinePreparationRelease(config roundBaselinePreparationConfig) error {
	expectedDependencies, expectedProgram, err := roundBaselinePreparationConfiguredDependencies(config)
	if err != nil {
		return err
	}
	if config.Schema != 1 || config.Kind != "sim-latency-round-baseline-preparation-config" ||
		filepath.Base(config.Program.Path) != expectedProgram || len(config.Dependencies) != len(expectedDependencies) {
		return errors.New("baseline preparation configuration identity is invalid")
	}
	for _, pin := range config.Dependencies {
		if expectedDependencies[filepath.Base(pin.Path)] != pin.Sha256 {
			return errors.New("baseline preparation changed a sealed v3 dependency")
		}
	}
	return nil
}

// Called only by the worker CLI. All transitive host helpers are immutable root
// files; no API deployment or caller-controlled request field enables this path.
func ConfigureCompetitionRoundBaselinePreparation(settings *Settings, path, expected string) error {
	if settings == nil || !sha256Pattern.MatchString(expected) {
		return errors.New("baseline preparation config requires an exact SHA-256")
	}
	if err := competitionQualificationRootPath(path, false); err != nil {
		return err
	}
	content, err := readCompetitionPreparationFile(path, 64*1024, false)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(content)
	if hex.EncodeToString(digest[:]) != expected {
		return errors.New("baseline preparation configuration digest mismatch")
	}
	var config roundBaselinePreparationConfig
	if err := decodeCompetitionPreparationJson(bytes.NewReader(content), 64*1024, &config); err != nil {
		return err
	}
	current := config.G2VolumePolicy == settings.EvaluationPolicy.G2VolumePolicy && reflect.DeepEqual(config.WorkCoveragePolicy, settings.EvaluationPolicy.WorkCoveragePolicy) &&
		config.SourceGraphPolicy == settings.EvaluationPolicy.SourceGraphPolicy
	if !current &&
		(settings.FutureEpochPolicy == nil || config.G2VolumePolicy != settings.FutureEpochPolicy.G2VolumePolicy || !reflect.DeepEqual(config.WorkCoveragePolicy, settings.FutureEpochPolicy.WorkCoveragePolicy) ||
			config.SourceGraphPolicy != settings.futureSourceGraphPolicy()) {
		return errors.New("baseline preparation policy is neither current nor explicitly staged for a future epoch")
	}
	if err := checkRoundBaselinePreparationRelease(config); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, pin := range append([]roundBaselinePreparationPin{config.Program}, config.Dependencies...) {
		if seen[pin.Path] || !sha256Pattern.MatchString(pin.Sha256) || filepath.Dir(pin.Path) != filepath.Dir(config.Program.Path) {
			return errors.New("baseline preparation dependency is duplicated or outside its release")
		}
		seen[pin.Path] = true
		if err := competitionQualificationRootPath(pin.Path, false); err != nil {
			return err
		}
		actual, _, err := hashRegularFile(pin.Path)
		if err != nil || actual != pin.Sha256 {
			return errors.New("baseline preparation dependency digest mismatch")
		}
		info, err := os.Stat(pin.Path)
		if err != nil || info.Mode().Perm()&0o222 != 0 {
			return errors.New("baseline preparation dependency is writable")
		}
	}
	if err := verifyPinnedExecutable(config.Program.Path, config.Program.Sha256); err != nil {
		return err
	}
	root, err := openFailureArtifactPath(settings.ArtifactRoot, "", true)
	if err != nil {
		return errors.New("baseline preparation requires a provisioned private artifact root before queue admission")
	}
	info, statErr := root.Stat()
	closeErr := root.Close()
	if statErr != nil || closeErr != nil || info.Mode().Perm()&0o022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errors.New("baseline preparation artifact root is not owned by the worker or is externally writable")
	}
	profile := &roundBaselinePreparationProfile{Config: config, Settings: defaultRoundBaselinePreparationSettings()}
	if err := configureRoundBaselineRecovery(settings, profile); err != nil {
		return err
	}
	if current {
		settings.roundBaselinePreparation = profile
	} else {
		settings.futureBaselinePreparation = profile
	}
	return nil
}

// The ordinary Claim starts the submission clock. A cold round instead owns
// one separate producer first; publication and the real first Claim are atomic.
func (self *Worker) claimWithPreparedRoundBaseline(ctx context.Context, host HostSelfCheck) (*queuedJob, error) {
	return self.claimWithPreparedRoundBaselineOwned(ctx, host, nil, nil)
}

// A configured profile alone never resets idle liveness. Only a real reserved
// producer transfers and joins the idle owner before its own heartbeat begins.
func (self *Worker) claimWithPreparedRoundBaselineOwned(ctx context.Context, host HostSelfCheck, idle *competitionIdleHostHeartbeat, beforeProducer func() (HostSelfCheck, error)) (*queuedJob, error) {
	if competitionDistributedEnabled(self.settings) {
		// Qualification proves this runtime class, not that an earlier remote
		// run has joined. Read physical custody before every fresh FIFO claim;
		// busy hosts may only reconcile their already-started execution.
		availability, ok := self.evaluator.(competitionExecutorAvailability)
		if !ok {
			return nil, errors.New("distributed evaluator cannot observe physical slot custody")
		}
		var acknowledged uint64
		if idle != nil {
			acknowledged = idle.freshClaimWindow().acknowledgement
		}
		available, err := availability.Available(ctx)
		if err != nil {
			return nil, err
		}
		selected := *self.settings
		selected.executorReconcileOnly = !available
		selected.executorFreshOnly = competitionExistingControlEnabled(self.settings)
		// The first running heartbeat cannot dispatch at or past the host
		// expiry. Availability cannot replace a registered authenticated check.
		expiry, idleJoined := self.confirmedHostLeaseExpiresAt, true
		if idle != nil {
			window := idle.freshClaimWindow()
			expiry, idleJoined = window.expiry, window.joined && window.acknowledgement == acknowledged
		}
		selected.executorFreshClaimBefore = expiry.Add(-time.Duration(self.settings.WorkerHeartbeatSeconds) * time.Second)
		if !idleJoined || !self.heartbeatNow().Before(selected.executorFreshClaimBefore) {
			selected.executorReconcileOnly = true
		}
		if selected.executorReconcileOnly || idle == nil {
			return self.store.Claim(ctx, &selected, self.workerId, self.workerImageDigest)
		}
		// An overlapping newer ACK can wake another poll, but cannot lend its
		// extended window to the older physical response; do not probe in a tx.
		handoff := &competitionIdleFreshClaim{idle: idle, acknowledgement: acknowledged}
		resume := false
		defer func() { handoff.finish(resume) }()
		job, err := self.store.Claim(context.WithValue(ctx, competitionIdleFreshClaimKey{}, handoff), &selected, self.workerId, self.workerImageDigest)
		resume = job == nil && (err == nil || errors.Is(err, ErrAutomationHeld))
		return job, err
	}
	if self.settings.roundBaselinePreparation == nil {
		if self.settings.distributedPreparationOnly || self.settings.intakeFirstActivation != nil {
			return nil, errors.New("distributed execution requires the pinned shared-baseline preparation role")
		}
		return self.store.Claim(ctx, self.settings, self.workerId, self.workerImageDigest)
	}
	store, ok := self.store.(roundBaselinePreparationStore)
	if !ok {
		return nil, errors.New("enabled baseline preparation requires its fenced store capability")
	}
	producer, ok := self.evaluator.(roundBaselinePreparer)
	if !ok {
		return nil, errors.New("enabled baseline preparation requires its trusted producer capability")
	}
	preparation, err := store.ReserveRoundBaseline(ctx, self.settings, self.workerId, self.workerImageDigest)
	if err != nil {
		return nil, err
	}
	if preparation == nil {
		if self.settings.distributedPreparationOnly {
			return nil, nil
		}
		return self.store.Claim(ctx, self.settings, self.workerId, self.workerImageDigest)
	}
	policy := self.settings.roundBaselinePreparation.Settings
	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), policy.CleanupTimeout)
		defer cancel()
		_ = store.ReleaseRoundBaselinePreparation(cleanupCtx, preparation)
	}
	defer cleanup()
	if beforeProducer != nil {
		var err error
		host, err = beforeProducer()
		if err != nil {
			return nil, err
		}
	}
	hold := func(stage string, cause error) (*queuedJob, error) {
		holdCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), policy.CleanupTimeout)
		defer cancel()
		details := roundBaselinePreparationHold{Stage: stage}
		var failure *roundBaselinePreparationFailure
		if errors.As(cause, &failure) && failure.ManifestSha256 != "" {
			details.ArtifactManifestSha256 = failure.ManifestSha256
			details.ArtifactArchiveRetained = true
		}
		persistErr := store.HoldRoundBaselinePreparation(holdCtx, self.settings, preparation, details)
		return nil, errors.Join(errRoundBaselinePreparationHeld, &roundBaselinePreparationFailure{Cause: cause}, persistErr)
	}
	if !host.RebaselinePassed || host.RebaselineRoundId == nil || *host.RebaselineRoundId != preparation.RoundId ||
		preparation.SourceJob == nil || preparation.SourceJob.StartedAt != nil || preparation.SourceJob.AttemptCount != 0 {
		return hold("host_or_source_job_mismatch", errors.New("baseline preparation cannot borrow host readiness or a started job"))
	}
	executionDeadline := roundBaselinePreparationExecutionDeadline(preparation)
	if executionDeadline.IsZero() {
		return hold("invalid_execution_clock", ErrConflict)
	}
	operationCtx, cancel := context.WithDeadline(ctx, executionDeadline)
	defer cancel()
	operationCtx, fenceCancel := context.WithCancelCause(operationCtx)
	fenceCtx, stopFence := context.WithCancel(operationCtx)
	fenceDone := make(chan struct{})
	lastHostHeartbeat := policy.Now()
	go func() {
		defer close(fenceDone)
		for {
			next := policy.FenceNotify
			if next == nil {
				next = time.After(policy.FenceInterval)
			}
			select {
			case <-fenceCtx.Done():
				return
			case <-next:
			}
			if err := store.CheckRoundBaselinePreparation(fenceCtx, self.settings, preparation); err != nil {
				if fenceCtx.Err() == nil {
					fenceCancel(err)
				}
				return
			}
			if now := policy.Now(); now.Sub(lastHostHeartbeat) >= time.Duration(self.settings.WorkerHeartbeatSeconds)*time.Second {
				if err := self.store.RegisterHost(fenceCtx, self.settings, host); err != nil {
					if fenceCtx.Err() == nil {
						fenceCancel(err)
					}
					return
				}
				lastHostHeartbeat = now
			}
		}
	}()
	joinFence := func() { stopFence(); <-fenceDone }
	defer func() { joinFence(); fenceCancel(nil) }()
	if err := store.CheckRoundBaselinePreparation(operationCtx, self.settings, preparation); err != nil {
		return hold("initial_fence", err)
	}
	prepared, err := producer.PrepareRoundBaseline(operationCtx, self.settings, preparation)
	if err != nil {
		return hold("producer_or_archive", err)
	}
	if err := operationCtx.Err(); err != nil {
		return hold("canceled_before_publication", errors.Join(err, context.Cause(operationCtx)))
	}
	// Publication transfers the singleton to a genuine running job. Join the
	// preparation-only observer first; the SQL transaction rechecks all fences.
	joinFence()
	if err := operationCtx.Err(); err != nil {
		return hold("canceled_before_publication", errors.Join(err, context.Cause(operationCtx)))
	}
	if self.settings.distributedPreparationOnly || self.settings.intakeFirstActivation != nil {
		publisher, ok := self.store.(interface {
			PublishPreparedRoundBaseline(context.Context, *Settings, *roundBaselinePreparation, *preparedRoundBaseline) error
		})
		if !ok {
			return hold("publication_capability", errors.New("distributed shared-baseline publication capability is unavailable"))
		}
		if err := publisher.PublishPreparedRoundBaseline(operationCtx, self.settings, preparation, prepared); err != nil {
			return hold("publication_fence", err)
		}
		return nil, nil
	}
	job, err := store.ClaimPreparedRoundBaseline(operationCtx, self.settings, preparation, prepared)
	if err != nil {
		return hold("publication_fence", err)
	}
	if job == nil || job.JobId != preparation.JobId || job.StartedAt == nil || job.RoundBaseline == nil || job.LeaseOwner != self.workerId {
		return nil, fmt.Errorf("baseline publication returned an incomplete real claim: %w", errRoundBaselinePreparationHeld)
	}
	return job, nil
}
