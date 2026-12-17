package controller

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/competitionagent"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

type artifactArchive interface {
	Check(context.Context) error
	ArchiveRound(context.Context, *Settings, *roundRecord, workloadArtifact) error
	ArchiveSubmission(context.Context, *Settings, server.Id, *CanonicalPatch) (*retainedArtifact, error)
	ArchiveAttempt(context.Context, *Settings, *queuedJob, string, artifactManifest) (json.RawMessage, error)
	ReadRoundWorkload(context.Context, *Settings, *roundRecord) ([]byte, error)
}

type blobArtifactArchive struct {
	store server.RetainedBlobStore
}

type retainedArtifact struct {
	Path        string    `json:"path"`
	Key         string    `json:"key"`
	Sha256      string    `json:"sha256"`
	Bytes       int64     `json:"bytes"`
	VersionId   string    `json:"version_id,omitempty"`
	Mode        string    `json:"mode"`
	RetainUntil time.Time `json:"retain_until"`
}

type artifactRetention struct {
	Backend                   string             `json:"backend"`
	Bucket                    string             `json:"bucket"`
	Prefix                    string             `json:"prefix"`
	ManifestKey               string             `json:"manifest_key"`
	RetainUntil               time.Time          `json:"retain_until"`
	ObjectCount               int                `json:"object_count"`
	Bytes                     int64              `json:"bytes"`
	HiddenSeedRequestRetained bool               `json:"hidden_seed_request_retained"`
	AuthenticatedAfterUpload  bool               `json:"authenticated_after_upload"`
	ComplianceObjectLock      bool               `json:"compliance_object_lock"`
	Objects                   []retainedArtifact `json:"objects"`
}

const defaultCompetitionArtifactBucket = "competition"

func loadArtifactArchive(bucket string) (artifactArchive, error) {
	store, ok := server.LoadBlobStore()
	if !ok {
		return nil, errors.New("competition MinIO blob store is unavailable")
	}
	if bucket = strings.TrimSpace(bucket); bucket == "" {
		bucket = defaultCompetitionArtifactBucket
	}
	env, _ := server.Env()
	if strings.HasPrefix(store.Authority(), "local:") {
		if env != "local" {
			return nil, errors.New("competition artifact retention requires MinIO outside local development")
		}
		retainedStore, retained := store.(server.RetainedBlobStore)
		if !retained {
			return nil, errors.New("competition blob store does not support immutable retention")
		}
		return &blobArtifactArchive{store: retainedStore}, nil
	}
	config, present := server.LoadBlobStoreConfig()
	if !present {
		return nil, errors.New("competition MinIO blob-store configuration is unavailable")
	}
	if !config.Local {
		config.Bucket = bucket
		var err error
		store, err = server.NewBlobStore(config)
		if err != nil {
			return nil, fmt.Errorf("competition MinIO bucket %q: %w", bucket, err)
		}
	}
	retainedStore, ok := store.(server.RetainedBlobStore)
	if !ok {
		return nil, errors.New("competition blob store does not support immutable retention")
	}
	return &blobArtifactArchive{store: retainedStore}, nil
}

func (self *blobArtifactArchive) Check(ctx context.Context) error {
	if self == nil || self.store == nil {
		return errors.New("competition artifact archive is unavailable")
	}
	return self.store.CheckRetention(ctx)
}

func (self *blobArtifactArchive) ArchiveRound(
	ctx context.Context,
	settings *Settings,
	round *roundRecord,
	workload workloadArtifact,
) error {
	if settings == nil || round == nil || workload.Path == "" ||
		!sha256Pattern.MatchString(workload.Sha256) || workload.Bytes <= 0 {
		return errors.New("round workload archive identity is invalid")
	}
	key := self.roundWorkloadKey(settings, round, workload.Sha256)
	_, err := self.retainFile(
		ctx,
		settings,
		"providers.yml",
		key,
		workload.Path,
		workload.Sha256,
		workload.Bytes,
		"application/yaml",
	)
	if err == nil {
		competitionArtifactObjects.Inc()
		competitionArtifactBytes.Add(float64(workload.Bytes))
	} else {
		competitionArtifactFailures.Inc()
	}
	return err
}

// Durably retains canonical patch bytes before the queue row becomes claimable.
// Attempts retain the patch again inside their complete evidence bundle; this
// admission copy proves that even a not-yet-evaluated submission survives
// outside the control-plane database. Enqueue calls it with no transaction or
// lock held. The key is content addressed, so a repeated upload of the same
// bytes for the same round adds a version of the same object.
func (self *blobArtifactArchive) ArchiveSubmission(
	ctx context.Context,
	settings *Settings,
	roundId server.Id,
	patch *CanonicalPatch,
) (result *retainedArtifact, resultErr error) {
	defer func() {
		if resultErr != nil {
			competitionArtifactFailures.Inc()
		}
	}()
	if settings == nil || patch == nil || roundId == (server.Id{}) ||
		len(patch.Bytes) == 0 || settings.PatchPolicy.MaxPatchBytes < len(patch.Bytes) ||
		!sha256Pattern.MatchString(patch.Sha256) {
		return nil, errors.New("submission archive identity is invalid")
	}
	digest := sha256.Sum256(patch.Bytes)
	if hex.EncodeToString(digest[:]) != patch.Sha256 {
		return nil, errors.New("submission archive patch hash mismatch")
	}
	temporary, err := os.CreateTemp("", "urnetwork-competition-submission-*.patch")
	if err != nil {
		return nil, err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return nil, err
	}
	if _, err := temporary.Write(patch.Bytes); err != nil {
		temporary.Close()
		return nil, err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return nil, err
	}
	if err := temporary.Close(); err != nil {
		return nil, err
	}
	result, err = self.retainFile(
		ctx,
		settings,
		"canonical.patch",
		self.submissionPatchKey(settings, roundId, patch.Sha256),
		temporaryPath,
		patch.Sha256,
		int64(len(patch.Bytes)),
		"text/x-diff",
	)
	if err != nil {
		return nil, err
	}
	competitionArtifactObjects.Inc()
	competitionArtifactBytes.Add(float64(len(patch.Bytes)))
	return result, nil
}

func (self *blobArtifactArchive) ArchiveAttempt(
	ctx context.Context,
	settings *Settings,
	job *queuedJob,
	attemptDirectory string,
	manifest artifactManifest,
) (result json.RawMessage, resultErr error) {
	defer func() {
		if resultErr != nil {
			competitionArtifactFailures.Inc()
		}
	}()
	if settings == nil || job == nil || manifest.JobId != job.JobId.String() ||
		manifest.RoundId != job.RoundId.String() || manifest.Attempt != job.AttemptCount ||
		manifest.EvaluatorImageDigest != job.EvaluatorImageDigest ||
		manifest.ApiImageDigest != job.ApiImageDigest ||
		manifest.WorkerImageDigest != job.WorkerImageDigest ||
		!imageDigestPattern.MatchString(manifest.EvaluatorImageDigest) ||
		!imageDigestPattern.MatchString(manifest.ApiImageDigest) ||
		!imageDigestPattern.MatchString(manifest.WorkerImageDigest) {
		return nil, errors.New("attempt archive identity is invalid")
	}
	if job.SlotFencingToken > 0 && (manifest.Executor == nil || !workerIdPattern.MatchString(job.ExecutorHostId) || job.SlotId <= 0 ||
		manifest.Executor.HostId != job.ExecutorHostId || manifest.Executor.SlotId != job.SlotId || manifest.Executor.SlotFencingToken != job.SlotFencingToken ||
		manifest.Executor.RunId != competitionagent.RunId(job.JobId.String(), job.EvaluationCycle, job.AttemptCount)) {
		return nil, errors.New("distributed archive lost its exact executor custody")
	}
	if err := validateCompetitionSecurityToolchainArchive(settings, job, manifest); err != nil {
		return nil, err
	}
	artifacts := append([]evaluationArtifact(nil), manifest.Artifacts...)
	workerArtifacts := []struct {
		path   string
		digest string
	}{
		{path: "canonical.patch", digest: manifest.PatchSha256},
		{path: "worker.stderr.log", digest: manifest.StderrSha256},
	}
	if manifest.Failure == nil || manifest.ResultSha256 != "" {
		workerArtifacts = append(workerArtifacts, struct {
			path   string
			digest string
		}{path: "worker-result.json", digest: manifest.ResultSha256})
	}
	for _, item := range workerArtifacts {
		var size int64
		if manifest.Failure != nil {
			file, err := openFailureArtifactPath(attemptDirectory, item.path, false)
			if err != nil {
				return nil, fmt.Errorf("authenticate retained %s: %w", item.path, err)
			}
			info, statErr := file.Stat()
			closeErr := file.Close()
			if err := errors.Join(statErr, closeErr); err != nil {
				return nil, err
			}
			size = info.Size()
		} else {
			var err error
			_, size, err = hashRegularFile(filepath.Join(attemptDirectory, item.path))
			if err != nil {
				return nil, fmt.Errorf("authenticate retained %s: %w", item.path, err)
			}
		}
		artifacts = append(artifacts, evaluationArtifact{Path: item.path, Sha256: item.digest, Bytes: size})
	}
	if manifest.Failure != nil {
		if validateEvaluationError(manifest.Failure) != nil || manifest.PatchSha256 != job.PatchSha256 {
			return nil, errors.New("attempt failure archive identity is invalid")
		}
		if err := authenticateFailureArchiveArtifacts(attemptDirectory, artifacts); err != nil {
			return nil, fmt.Errorf("authenticate failure archive: %w", err)
		}
	}
	sort.Slice(artifacts, func(i, j int) bool { return artifacts[i].Path < artifacts[j].Path })

	basePrefix := self.attemptPrefix(settings, job)
	retention := &artifactRetention{
		Backend: "server/blob", Bucket: self.store.Bucket(), Prefix: self.store.Prefix(),
		ManifestKey: filepath.ToSlash(filepath.Join(basePrefix, "artifact-manifest.json")),
		RetainUntil: settings.RetainUntil.UTC(), HiddenSeedRequestRetained: false,
		AuthenticatedAfterUpload: true,
		ComplianceObjectLock:     true,
	}
	seenPaths := map[string]bool{}
	for _, artifact := range artifacts {
		if artifact.Path == "" || filepath.IsAbs(artifact.Path) ||
			filepath.Clean(artifact.Path) != artifact.Path || strings.HasPrefix(artifact.Path, "..") ||
			seenPaths[artifact.Path] || !sha256Pattern.MatchString(artifact.Sha256) || artifact.Bytes < 0 {
			return nil, errors.New("attempt archive contains an unsafe artifact identity")
		}
		seenPaths[artifact.Path] = true
		key := filepath.ToSlash(filepath.Join(
			basePrefix,
			"objects",
			artifact.Sha256,
			artifact.Path,
		))
		retained, err := self.retainFile(
			ctx,
			settings,
			artifact.Path,
			key,
			filepath.Join(attemptDirectory, filepath.FromSlash(artifact.Path)),
			artifact.Sha256,
			artifact.Bytes,
			artifactContentType(artifact.Path),
		)
		if err != nil {
			return nil, err
		}
		retention.Objects = append(retention.Objects, *retained)
		retention.Bytes += retained.Bytes
		retention.ComplianceObjectLock = retention.ComplianceObjectLock && retained.Mode == "COMPLIANCE"
	}
	retention.ObjectCount = len(retention.Objects)
	competitionArtifactObjects.Add(float64(retention.ObjectCount))
	competitionArtifactBytes.Add(float64(retention.Bytes))
	manifest.Retention = retention
	if job.SlotFencingToken > 0 {
		// A lost PUT acknowledgement can finish after a later archive of the
		// same fence. Different object-version metadata must never alias the
		// latest manifest key; identical canonical bodies may safely share it.
		retention.ManifestKey = ""
		identityBytes, err := json.Marshal(manifest)
		if err != nil {
			return nil, err
		}
		identityDigest := sha256.Sum256(identityBytes)
		retention.ManifestKey = filepath.ToSlash(filepath.Join(basePrefix, "manifests", hex.EncodeToString(identityDigest[:]), "artifact-manifest.json"))
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	manifestDigest := sha256.Sum256(manifestBytes)
	temporary, err := os.CreateTemp("", "urnetwork-competition-artifact-manifest-*.json")
	if err != nil {
		return nil, err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0600); err != nil {
		temporary.Close()
		return nil, err
	}
	if _, err := temporary.Write(manifestBytes); err != nil {
		temporary.Close()
		return nil, err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return nil, err
	}
	if err := temporary.Close(); err != nil {
		return nil, err
	}
	if _, err := self.retainFile(
		ctx,
		settings,
		"artifact-manifest.json",
		retention.ManifestKey,
		temporaryPath,
		hex.EncodeToString(manifestDigest[:]),
		int64(len(manifestBytes)),
		"application/json",
	); err != nil {
		return nil, err
	}
	return manifestBytes, nil
}

func (self *blobArtifactArchive) ReadRoundWorkload(
	ctx context.Context,
	settings *Settings,
	round *roundRecord,
) ([]byte, error) {
	if settings == nil || round == nil || !sha256Pattern.MatchString(round.ProvidersSha256) {
		return nil, errors.New("round workload archive identity is invalid")
	}
	reader, err := self.store.Get(ctx, self.roundWorkloadKey(settings, round, round.ProvidersSha256))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	bytes, err := io.ReadAll(io.LimitReader(reader, maxProvidersFileSize+1))
	if err != nil || len(bytes) == 0 || maxProvidersFileSize < int64(len(bytes)) {
		clear(bytes)
		return nil, errors.New("archived round workload is empty, oversized, or unreadable")
	}
	digest := sha256.Sum256(bytes)
	if hex.EncodeToString(digest[:]) != round.ProvidersSha256 {
		clear(bytes)
		return nil, errors.New("archived round workload hash mismatch")
	}
	return bytes, nil
}

func (self *blobArtifactArchive) retainFile(
	ctx context.Context,
	settings *Settings,
	logicalPath string,
	key string,
	localPath string,
	expectedSha256 string,
	expectedBytes int64,
	contentType string,
) (*retainedArtifact, error) {
	retention, err := self.store.PutRetained(ctx, key, localPath, contentType, settings.RetainUntil)
	if err != nil {
		return nil, competitionArtifactArchivePhaseError("retain_object", err)
	}
	if retention == nil || retention.Key != key || retention.Size != expectedBytes ||
		retention.RetainUntil.Before(settings.RetainUntil.Add(-time.Second)) ||
		retention.Mode != "COMPLIANCE" && retention.Mode != "LOCAL" {
		return nil, competitionArtifactArchivePhaseError("retention_proof", errors.New("retention proof is invalid"))
	}
	reader, err := self.store.GetVersion(ctx, key, retention.VersionId)
	if err != nil {
		return nil, competitionArtifactArchivePhaseError("open_retained_version", err)
	}
	hash := sha256.New()
	readBytes, readErr := io.Copy(hash, io.LimitReader(reader, expectedBytes+1))
	closeErr := reader.Close()
	if readErr != nil {
		return nil, competitionArtifactArchivePhaseError("read_retained_version", errors.Join(readErr, closeErr))
	}
	if closeErr != nil {
		return nil, competitionArtifactArchivePhaseError("close_retained_version", closeErr)
	}
	if readBytes != expectedBytes ||
		hex.EncodeToString(hash.Sum(nil)) != expectedSha256 {
		return nil, competitionArtifactArchivePhaseError("authenticate_retained_version", errors.New("retained artifact hash or size mismatch"))
	}
	return &retainedArtifact{
		Path: logicalPath, Key: key, Sha256: expectedSha256, Bytes: expectedBytes,
		VersionId: retention.VersionId, Mode: retention.Mode,
		RetainUntil: retention.RetainUntil.UTC(),
	}, nil
}

func (self *blobArtifactArchive) roundWorkloadKey(settings *Settings, round *roundRecord, digest string) string {
	return filepath.ToSlash(filepath.Join(
		self.store.Prefix(),
		"competition",
		"v1",
		settings.CompetitionId,
		"rounds",
		round.RoundId.String(),
		"workloads",
		"sha256",
		digest+".providers.yml",
	))
}

func (self *blobArtifactArchive) submissionPatchKey(settings *Settings, roundId server.Id, digest string) string {
	return filepath.ToSlash(filepath.Join(
		self.store.Prefix(),
		"competition",
		"v1",
		settings.CompetitionId,
		"rounds",
		roundId.String(),
		"submissions",
		"sha256",
		digest,
		"canonical.patch",
	))
}

func (self *blobArtifactArchive) attemptPrefix(settings *Settings, job *queuedJob) string {
	prefix := filepath.ToSlash(filepath.Join(
		self.store.Prefix(),
		"competition",
		"v1",
		settings.CompetitionId,
		"rounds",
		job.RoundId.String(),
		"jobs",
		job.JobId.String(),
		fmt.Sprintf("attempt-%02d", job.AttemptCount),
	))
	if job.SlotFencingToken > 0 {
		prefix = filepath.ToSlash(filepath.Join(prefix, "executors", job.ExecutorHostId, fmt.Sprintf("fence-%d", job.SlotFencingToken)))
	}
	return prefix
}

func artifactContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".json":
		return "application/json"
	case ".patch", ".diff":
		return "text/x-diff"
	case ".yml", ".yaml":
		return "application/yaml"
	default:
		return "application/octet-stream"
	}
}

type Principal struct {
	Id            string
	Role          string
	Environment   string
	CompetitionId string
	SeasonId      string
	RoundId       server.Id
	JobId         server.Id
	ExpiresAt     time.Time
	tokenSha256   string
}

func Authenticate(request *http.Request, settings *Settings) (*Principal, bool) {
	return authenticateCompetitionAt(request, settings, server.NowUtc())
}

// A single authentication cut enforces scoped credential expiration without
// changing legacy credentials, which have no expiry or job-level claims.
func authenticateCompetitionAt(request *http.Request, settings *Settings, now time.Time) (*Principal, bool) {
	if settings == nil {
		return nil, false
	}
	const prefix = "Bearer "
	header := request.Header.Get("Authorization")
	if !strings.HasPrefix(header, prefix) || strings.Contains(header[len(prefix):], " ") {
		return nil, false
	}
	raw := header[len(prefix):]
	if raw == "" || len(raw) > 1024 {
		return nil, false
	}
	digest := sha256.Sum256([]byte(raw))
	var matched *Token
	matchCount := 0
	for i := range settings.Tokens {
		expected, err := hex.DecodeString(settings.Tokens[i].Sha256)
		if err != nil || len(expected) != sha256.Size {
			continue
		}
		if subtle.ConstantTimeCompare(digest[:], expected) == 1 {
			matchCount++
			matched = &settings.Tokens[i]
		}
	}
	// A revoked alias or a duplicate scope must not select a different capability
	// merely because token configuration was reordered.
	if matched == nil || matchCount != 1 || matched.Revoked || validateCompetitionTokenRole(*matched) != nil ||
		!matched.ExpiresAt.IsZero() && !now.Before(matched.ExpiresAt) {
		return nil, false
	}
	principal := &Principal{
		Id: matched.Name, Role: matched.Role, Environment: matched.Environment,
		CompetitionId: matched.CompetitionId, SeasonId: matched.SeasonId,
		RoundId: matched.RoundId, JobId: matched.JobId, ExpiresAt: matched.ExpiresAt,
	}
	if matched.Role == competitionOperatorPatchRetryRole {
		principal.tokenSha256 = matched.Sha256
	}
	return principal, true
}

const (
	ResourceName                       = "competition.yml"
	evaluationStageOverheadSeconds     = int64(600)
	submissionEvaluationTimeoutSeconds = 3 * 60 * 60
	defaultStagingRoundWindow          = 48 * time.Hour
	minimumStagingRoundWindow          = time.Minute
)

var (
	sha256Pattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitShaPattern      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	imageDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	tokenNamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	minioBucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

type Settings struct {
	securityToolchainException          *competitionSecurityToolchainException
	readinessSecurityToolchainException *competitionSecurityToolchainException
	OfficialReviewImportSha256          string `yaml:"official_review_import_sha256,omitempty"`
	reevaluationRuntime                 *model.CompetitionJobReevaluationRuntime
	reevaluationRuntimeSha256           string
	distributedReevaluationSettings     *competitionDistributedReevaluationSettings
	// Isolated fixture scope only; never configurable or loaded from a document.
	secondRecoveryJobIdForTest   server.Id
	readinessHostConfig          *CompetitionHostQualificationConfig
	AutomationPolicy             model.CompetitionAutomationPolicy       `yaml:"automation_policy"`
	Enabled                      bool                                    `yaml:"enabled"`
	CompetitionId                string                                  `yaml:"competition_id"`
	BaseSha                      string                                  `yaml:"base_sha"`
	EvaluatorImageDigest         string                                  `yaml:"evaluator_image_digest"`
	PatchPolicy                  PatchPolicy                             `yaml:"patch_policy"`
	EvaluationPolicy             EvaluationPolicy                        `yaml:"evaluation_policy"`
	FutureEpochPolicy            *CompetitionFutureEpochPolicy           `yaml:"future_epoch_policy,omitempty"`
	IntakeFirstPolicy            *model.CompetitionIntakeFirstPolicy     `yaml:"intake_first_policy,omitempty"`
	DistributedEvaluationPolicy  *CompetitionDistributedEvaluationPolicy `yaml:"-"`
	SeasonPolicy                 SeasonPolicy                            `yaml:"season_policy"`
	ArtifactRoot                 string                                  `yaml:"artifact_root"`
	ArtifactBucket               string                                  `yaml:"artifact_bucket"`
	ConfigLocalDirectory         string                                  `yaml:"config_local_directory"`
	VaultLocalDirectory          string                                  `yaml:"vault_local_directory"`
	SeasonEndsAt                 time.Time                               `yaml:"season_ends_at"`
	RetainUntil                  time.Time                               `yaml:"retain_until"`
	WorkerLeaseSeconds           int                                     `yaml:"worker_lease_seconds"`
	WorkerHeartbeatSeconds       int                                     `yaml:"worker_heartbeat_seconds"`
	HostHeartbeatMaxAgeSeconds   int                                     `yaml:"host_heartbeat_max_age_seconds"`
	MaxInfrastructureAttempts    int                                     `yaml:"max_infrastructure_attempts"`
	SimulatorCommand             string                                  `yaml:"simulator_command"`
	EvaluatorCommand             string                                  `yaml:"evaluator_command"`
	EvaluatorCommandSha256       string                                  `yaml:"evaluator_command_sha256"`
	SelfCheckCommand             string                                  `yaml:"self_check_command"`
	SelfCheckCommandSha256       string                                  `yaml:"self_check_command_sha256"`
	Tokens                       []Token                                 `yaml:"-"`
	SeedKey                      []byte                                  `yaml:"-"`
	workloadGenerator            WorkloadGenerator
	artifactArchive              artifactArchive
	automationLease              *model.CompetitionSupervisorLease
	automationRoundId            server.Id
	automationTargetRoundId      server.Id
	roundBaselinePreparation     *roundBaselinePreparationProfile
	futureBaselinePreparation    *roundBaselinePreparationProfile
	intakeAdmission              *competitionIntakeAdmission
	intakeFirstActivation        *model.CompetitionSourceIntakeActivation
	distributedCoordinator       *competitionDistributedCoordinatorProfile
	distributedRoundEpoch        int
	distributedPreparationOnly   bool
	executorHostId               string
	executorSlotId               int
	executorReconcileExpiredOnly bool
	executorReconcileOnly        bool
	// Deadline for an ordinary fresh claim, reserving one job heartbeat interval
	// under the last acknowledged host check. Not used for existing custody.
	executorFreshClaimBefore time.Time
	// Existing custody is separate from admission; only a minted, short-lived
	// native observation can authorize an attach without a fresh host check.
	executorExistingWitness       *competitionExistingRunWitness
	executorFreshOnly             bool
	distributedSourceCommits      map[string]string
	executorControlAmendment      *competitionExecutorControlAmendmentRecord
	epochThreeRuntimeCorrection   *model.CompetitionEpochThreeRuntimeCorrection
	executorExpiredControlWitness *competitionExpiredControlWitness
	executorQualificationRecovery *competitionExecutorQualificationRecoveryRecord
	// Non-serialized proof set only after exact retained runtime authentication.
	runtimeIntentSha256 string
}

type settingsFile struct {
	OfficialReviewImportSha256 string                              `yaml:"official_review_import_sha256,omitempty"`
	AutomationPolicy           model.CompetitionAutomationPolicy   `yaml:"automation_policy"`
	IntakeFirstPolicy          *model.CompetitionIntakeFirstPolicy `yaml:"intake_first_policy,omitempty"`
	Enabled                    bool                                `yaml:"enabled"`
	CompetitionId              string                              `yaml:"competition_id"`
	BaseSha                    string                              `yaml:"base_sha"`
	EvaluatorImageDigest       string                              `yaml:"evaluator_image_digest"`
	PatchPolicy                PatchPolicy                         `yaml:"patch_policy"`
	EvaluationPolicy           EvaluationPolicy                    `yaml:"evaluation_policy"`
	FutureEpochPolicy          *CompetitionFutureEpochPolicy       `yaml:"future_epoch_policy,omitempty"`
	SeasonPolicy               SeasonPolicy                        `yaml:"season_policy"`
	ArtifactRoot               string                              `yaml:"artifact_root"`
	ArtifactBucket             string                              `yaml:"artifact_bucket"`
	ConfigLocalDirectory       string                              `yaml:"config_local_directory"`
	VaultLocalDirectory        string                              `yaml:"vault_local_directory"`
	SeasonEndsAt               time.Time                           `yaml:"season_ends_at"`
	RetainUntil                time.Time                           `yaml:"retain_until"`
	WorkerLeaseSeconds         int                                 `yaml:"worker_lease_seconds"`
	WorkerHeartbeatSeconds     int                                 `yaml:"worker_heartbeat_seconds"`
	HostHeartbeatMaxAgeSeconds int                                 `yaml:"host_heartbeat_max_age_seconds"`
	MaxInfrastructureAttempts  int                                 `yaml:"max_infrastructure_attempts"`
	SimulatorCommand           string                              `yaml:"simulator_command"`
	EvaluatorCommand           string                              `yaml:"evaluator_command"`
	EvaluatorCommandSha256     string                              `yaml:"evaluator_command_sha256"`
	SelfCheckCommand           string                              `yaml:"self_check_command"`
	SelfCheckCommandSha256     string                              `yaml:"self_check_command_sha256"`
}

type secretsFile struct {
	SeedKeyBase64 string  `yaml:"seed_key_base64"`
	Tokens        []Token `yaml:"tokens"`
}

type Token struct {
	Name          string    `yaml:"name"`
	Role          string    `yaml:"role"`
	Sha256        string    `yaml:"sha256"`
	Environment   string    `yaml:"environment,omitempty"`
	CompetitionId string    `yaml:"competition_id,omitempty"`
	SeasonId      string    `yaml:"season_id,omitempty"`
	Revoked       bool      `yaml:"revoked,omitempty"`
	RoundId       server.Id `yaml:"round_id,omitempty"`
	JobId         server.Id `yaml:"job_id,omitempty"`
	ExpiresAt     time.Time `yaml:"expires_at,omitempty"`
}

func LoadSettings() (*Settings, error) {
	ordinary, err := server.Config.SimpleResource(ResourceName)
	if err != nil {
		return nil, fmt.Errorf("config %s unavailable: %w", ResourceName, err)
	}
	var public settingsFile
	if err := safeUnmarshal(ordinary, &public); err != nil {
		return nil, fmt.Errorf("config %s: %w", ResourceName, err)
	}
	secretResource, err := server.Vault.SimpleResource(ResourceName)
	if err != nil {
		return nil, fmt.Errorf("vault %s unavailable: %w", ResourceName, err)
	}
	var secret secretsFile
	if err := safeUnmarshal(secretResource, &secret); err != nil {
		return nil, fmt.Errorf("vault %s: %w", ResourceName, err)
	}
	seedKey, err := base64.StdEncoding.DecodeString(strings.TrimSpace(secret.SeedKeyBase64))
	if err != nil {
		return nil, fmt.Errorf("seed_key_base64: %w", err)
	}
	s := &Settings{
		OfficialReviewImportSha256: strings.TrimSpace(public.OfficialReviewImportSha256),
		AutomationPolicy:           public.AutomationPolicy,
		IntakeFirstPolicy:          public.IntakeFirstPolicy,
		Enabled:                    public.Enabled,
		CompetitionId:              strings.TrimSpace(public.CompetitionId),
		BaseSha:                    strings.TrimSpace(public.BaseSha),
		EvaluatorImageDigest:       strings.TrimSpace(public.EvaluatorImageDigest),
		PatchPolicy:                public.PatchPolicy,
		EvaluationPolicy:           public.EvaluationPolicy.Clone(),
		FutureEpochPolicy:          public.FutureEpochPolicy,
		SeasonPolicy:               public.SeasonPolicy,
		ArtifactRoot:               filepath.Clean(public.ArtifactRoot),
		ArtifactBucket:             strings.TrimSpace(public.ArtifactBucket),
		ConfigLocalDirectory:       filepath.Clean(public.ConfigLocalDirectory),
		VaultLocalDirectory:        filepath.Clean(public.VaultLocalDirectory),
		SeasonEndsAt:               public.SeasonEndsAt.UTC(),
		RetainUntil:                public.RetainUntil.UTC(),
		WorkerLeaseSeconds:         public.WorkerLeaseSeconds,
		WorkerHeartbeatSeconds:     public.WorkerHeartbeatSeconds,
		HostHeartbeatMaxAgeSeconds: public.HostHeartbeatMaxAgeSeconds,
		MaxInfrastructureAttempts:  public.MaxInfrastructureAttempts,
		SimulatorCommand:           filepath.Clean(public.SimulatorCommand),
		EvaluatorCommand:           filepath.Clean(public.EvaluatorCommand),
		EvaluatorCommandSha256:     strings.TrimSpace(public.EvaluatorCommandSha256),
		SelfCheckCommand:           filepath.Clean(public.SelfCheckCommand),
		SelfCheckCommandSha256:     strings.TrimSpace(public.SelfCheckCommandSha256),
		Tokens:                     secret.Tokens,
		SeedKey:                    seedKey,
	}
	s.artifactArchive, err = loadArtifactArchive(s.ArtifactBucket)
	if err != nil {
		return nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s, nil
}

func safeUnmarshal(resource *server.SimpleResource, value any) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%v", recovered)
		}
	}()
	resource.UnmarshalYaml(value)
	return nil
}

func (self *Settings) Validate() error {
	if self == nil {
		return errors.New("competition settings are nil")
	}
	if !self.Enabled {
		return errors.New("competition is disabled")
	}
	if err := model.ValidateCompetitionAutomationPolicy(self.AutomationPolicy); err != nil {
		return err
	}
	if err := model.ValidateCompetitionIntakeFirstPolicy(self.IntakeFirstPolicy); err != nil {
		return err
	}
	if self.IntakeFirstPolicy != nil && (!self.AutomationPolicy.Enabled || self.AutomationPolicy.Staging || self.AutomationPolicy.RequiredApiCapability != model.CompetitionRuntimeBlobCapability) {
		return errors.New("intake-first requires explicit production automation and authenticated runtime-blob source authority")
	}
	if self.CompetitionId == "" || len(self.CompetitionId) > 128 {
		return errors.New("competition_id must contain 1..128 characters")
	}
	if !gitShaPattern.MatchString(self.BaseSha) {
		return errors.New("base_sha must be a lowercase 40-character Git SHA")
	}
	if !imageDigestPattern.MatchString(self.EvaluatorImageDigest) {
		return errors.New("evaluator_image_digest must be a pinned sha256 digest")
	}
	if self.PatchPolicy.MaxPatchBytes <= 0 || 262144 < self.PatchPolicy.MaxPatchBytes {
		return errors.New("patch_policy.max_patch_bytes must be in 1..262144")
	}
	if len(self.PatchPolicy.AllowedPaths) == 0 || len(self.PatchPolicy.ForbiddenPaths) == 0 {
		return errors.New("patch allowlist and hard-forbidden list must both be nonempty")
	}
	if err := validatePatterns(self.PatchPolicy.AllowedPaths, "allowed_paths"); err != nil {
		return err
	}
	if err := validateCompetitionAllowedPaths(self.PatchPolicy); err != nil {
		return err
	}
	if err := validatePatterns(self.PatchPolicy.ForbiddenPaths, "forbidden_paths"); err != nil {
		return err
	}
	protectedTree := protectedSimulatorTreePattern
	if self.PatchPolicy.PathBase == competitionMonoRootPathBase {
		protectedTree = "server/" + protectedTree
	}
	if !slices.Contains(self.PatchPolicy.ForbiddenPaths, protectedTree) {
		return fmt.Errorf("patch_policy.forbidden_paths must explicitly contain %q", protectedTree)
	}
	p := self.EvaluationPolicy
	if _, err := model.CompetitionScorerVersionForWorkCoverage(p.G2VolumePolicy, p.WorkCoveragePolicy); err != nil {
		return err
	}
	if err := model.ValidateCompetitionSourceGraphPolicy(p.SourceGraphPolicy); err != nil {
		return err
	}
	if err := model.ValidateCompetitionWorkCoveragePatchPolicy(self.PatchPolicy, p.WorkCoveragePolicy); err != nil {
		return err
	}
	if err := self.validateFutureEpochPolicy(); err != nil {
		return err
	}
	if err := validateCompetitionDistributedPolicy(self.DistributedEvaluationPolicy); err != nil {
		return err
	}
	season := self.SeasonPolicy
	if model.IsCompetitionWinnerReviewPolicy(self.AutomationPolicy.WinnerReviewPolicy) && season.PreparationWindowSeconds != 0 {
		return errors.New("elected-winner closing waits for actual qualification rather than a fixed preparation delay")
	}
	if self.AutomationPolicy.Enabled && self.AutomationPolicy.Staging {
		if season.EpochCount != 6 || season.SubmissionWindowSeconds != self.AutomationPolicy.StagingRoundWindowSeconds || season.PreparationWindowSeconds != self.AutomationPolicy.StagingPreparationSeconds || season.SubmissionFeeUsd != 0 || p.TakeoverMargin != 0 || p.Replicates != 9 {
			return errors.New("staging automation must freeze six fee-free zero-margin nine-replicate epochs and its exact staging timing")
		}
	} else if season.EpochCount != 6 || season.SubmissionWindowSeconds != 7*24*60*60 ||
		season.PreparationWindowSeconds < 0 || 7*24*60*60 < season.PreparationWindowSeconds ||
		season.SubmissionFeeUsd != 20 {
		return errors.New("season_policy must freeze six seven-day submission epochs, a $20 USD submission fee, and a preparation window of at most seven days")
	}
	if p.HardwareId == "" ||
		!sha256Pattern.MatchString(p.HostQualificationSha256) ||
		!sha256Pattern.MatchString(p.ConfigLocalSha256) ||
		!sha256Pattern.MatchString(p.VaultLocalSha256) ||
		!sha256Pattern.MatchString(p.SimulatorSha256) ||
		!sha256Pattern.MatchString(p.ScorerSha256) ||
		p.DurationMs <= 0 || p.RequestTimeoutMs <= 0 {
		return errors.New("evaluation policy is not frozen")
	}
	if p.ProviderCount <= 0 || p.ClientPoolSize <= 0 || p.ArrivalsPerMinute <= 0 ||
		p.QualityWindowSize < 0 || 32 < p.QualityWindowSize ||
		p.ExchangeHosts <= 0 || 32 < p.ExchangeHosts || p.FleetShards < 0 || 32 < p.FleetShards {
		return errors.New("evaluation scale is outside its supported bounds")
	}
	host, port, err := net.SplitHostPort(p.SiteListen)
	if err != nil || port == "" || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() || p.ApiPort <= 0 || 65535 < p.ApiPort {
		return errors.New("site_listen and api_port must be valid loopback endpoints")
	}
	if p.RampMs < 0 || p.PrewarmMs < 0 || p.SettleMs < 0 ||
		p.ClientWarmupTimeoutMs <= 0 || 24*time.Hour.Milliseconds() < p.ClientWarmupTimeoutMs ||
		p.PipelineIntervalMs <= 0 || p.TestTimeoutMs <= 0 || p.AnnounceTimeoutMs <= 0 {
		return errors.New("evaluation timing policy is invalid")
	}
	if 24*time.Hour.Milliseconds() < p.DurationMs || p.DurationMs < p.RequestTimeoutMs {
		return errors.New("duration must be at most 24h and at least the request timeout")
	}
	if p.Replicates <= 0 || 9 < p.Replicates || p.Replicates%2 == 0 {
		return errors.New("evaluation_policy.replicates must be an odd number in 1..9")
	}
	if math.IsNaN(p.TakeoverMargin) || math.IsInf(p.TakeoverMargin, 0) || p.TakeoverMargin < 0 || .5 < p.TakeoverMargin || (p.TakeoverMargin == 0 && !(self.AutomationPolicy.Enabled && self.AutomationPolicy.Staging)) {
		return errors.New("evaluation_policy.takeover_margin must be finite and in (0, 0.5]")
	}
	if p.QueueLimit != 0 || p.ScoreTimeoutSeconds != submissionEvaluationTimeoutSeconds {
		return errors.New("queue_limit must be zero for unbounded epoch admission and score_timeout_seconds must equal the frozen three-hour submission limit")
	}
	if len(self.SeedKey) != 32 {
		return errors.New("seed_key_base64 must decode to exactly 32 bytes")
	}
	if !filepath.IsAbs(self.ArtifactRoot) || self.ArtifactRoot == string(filepath.Separator) || self.ArtifactRoot == "." {
		return errors.New("artifact_root must be an absolute non-root path")
	}
	if self.ArtifactBucket != "" && !minioBucketPattern.MatchString(self.ArtifactBucket) {
		return errors.New("artifact_bucket must be a valid MinIO bucket name")
	}
	if err := validateLocalMountDirectory(self.ConfigLocalDirectory, "config"); err != nil {
		return err
	}
	if err := validateLocalMountDirectory(self.VaultLocalDirectory, "vault"); err != nil {
		return err
	}
	if self.SeasonEndsAt.IsZero() || self.RetainUntil.Before(self.SeasonEndsAt) {
		return errors.New("retain_until must be at or after season_ends_at")
	}
	if self.WorkerLeaseSeconds < 30 || self.WorkerHeartbeatSeconds <= 0 || self.WorkerLeaseSeconds <= 2*self.WorkerHeartbeatSeconds {
		return errors.New("worker lease must be at least 30s and more than twice its heartbeat")
	}
	if self.HostHeartbeatMaxAgeSeconds < 2*self.WorkerHeartbeatSeconds {
		return errors.New("host heartbeat max age must cover at least two worker heartbeats")
	}
	if self.MaxInfrastructureAttempts <= 0 || 10 < self.MaxInfrastructureAttempts {
		return errors.New("max_infrastructure_attempts must be in 1..10")
	}
	if err := validatePinnedCommand(self.SimulatorCommand, p.SimulatorSha256, "simulator"); err != nil {
		return err
	}
	if err := validatePinnedCommand(self.EvaluatorCommand, self.EvaluatorCommandSha256, "evaluator"); err != nil {
		return err
	}
	if err := validatePinnedCommand(self.SelfCheckCommand, self.SelfCheckCommandSha256, "self-check"); err != nil {
		return err
	}
	roles := map[string]bool{}
	names := map[string]bool{}
	digests := map[string]bool{}
	for _, token := range self.Tokens {
		if !tokenNamePattern.MatchString(token.Name) || names[token.Name] {
			return errors.New("competition token names must be nonempty and unique")
		}
		if err := validateCompetitionTokenRole(token); err != nil {
			return err
		}
		if !sha256Pattern.MatchString(token.Sha256) {
			return fmt.Errorf("competition token %q has an invalid SHA-256", token.Name)
		}
		if digests[token.Sha256] {
			return errors.New("competition token credentials must be unique across names and scopes, including revoked tokens")
		}
		names[token.Name] = true
		digests[token.Sha256] = true
		roles[token.Role] = true
	}
	if !roles["submitter"] || !roles["operator"] {
		return errors.New("at least one submitter token and one operator token are required")
	}
	return nil
}

// Includes the frozen per-stage startup/cleanup allowance used by the trusted
// evaluator's outer TERM/KILL boundary.
func evaluationStageTimeoutSeconds(p EvaluationPolicy) int64 {
	phaseMs := p.RampMs + p.SettleMs + p.ClientWarmupTimeoutMs + p.DurationMs + p.RequestTimeoutMs
	return (phaseMs+999)/1000 + evaluationStageOverheadSeconds
}

func validateLocalMountDirectory(path, parent string) error {
	if !filepath.IsAbs(path) || filepath.Base(path) != "local" || filepath.Base(filepath.Dir(path)) != parent {
		return fmt.Errorf("%s_local_directory must be an absolute %s/local path", parent, parent)
	}
	if strings.ContainsAny(path, "\r\n\x00") {
		return fmt.Errorf("%s_local_directory contains unsafe characters", parent)
	}
	return nil
}

func validatePatterns(patterns []string, label string) error {
	seen := map[string]bool{}
	for _, pattern := range patterns {
		if pattern == "" || strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "\\") || strings.Contains(pattern, "..") {
			return fmt.Errorf("%s contains unsafe pattern %q", label, pattern)
		}
		if _, err := filepath.Match(pattern, "probe"); err != nil {
			return fmt.Errorf("%s contains invalid pattern %q: %w", label, pattern, err)
		}
		if seen[pattern] {
			return fmt.Errorf("%s contains duplicate pattern %q", label, pattern)
		}
		seen[pattern] = true
	}
	return nil
}

func validateLiteralAllowedPaths(paths []string) error {
	for _, value := range paths {
		if strings.ContainsAny(value, `*?[\\`) {
			return fmt.Errorf("allowed_paths must contain literal repository files, not pattern %q", value)
		}
		if err := validateRepositoryPath(value); err != nil {
			return fmt.Errorf("allowed_paths contains unsafe file %q: %w", value, err)
		}
		if filepath.Ext(value) != ".go" {
			return fmt.Errorf("allowed_paths contains non-Go file %q", value)
		}
		if matchAny(hardForbiddenPatchPaths, value) {
			return fmt.Errorf("allowed_paths contains protected file %q", value)
		}
	}
	return nil
}

func validatePinnedCommand(path, digest, label string) error {
	if !filepath.IsAbs(path) || path == string(filepath.Separator) {
		return fmt.Errorf("%s command must be an absolute non-root path", label)
	}
	if !sha256Pattern.MatchString(digest) {
		return fmt.Errorf("%s command SHA-256 is not pinned", label)
	}
	return nil
}

func (self *Settings) PublicInfo() InfoResult {
	result := InfoResult{
		CompetitionId:        self.CompetitionId,
		Enabled:              self.Enabled,
		ScoreSchema:          ScoreSchema,
		ScorerVersion:        self.scorerVersion(),
		BaseSha:              self.BaseSha,
		EvaluatorImageDigest: self.EvaluatorImageDigest,
		PatchPolicy:          self.PatchPolicy,
		EvaluationPolicy:     self.EvaluationPolicy.Clone(),
		SeasonPolicy:         self.SeasonPolicy,
	}
	if self.AutomationPolicy.Enabled {
		policy := self.AutomationPolicy
		result.AutomationPolicy = &policy
	}
	return result
}

func (self *Settings) TokenNames() []string {
	names := make([]string, 0, len(self.Tokens))
	for _, token := range self.Tokens {
		names = append(names, token.Name)
	}
	slices.Sort(names)
	return names
}

const roundCommitmentDomain = "urnetwork-sim-latency-round-v1\x00"

func createRoundSecret(settings *Settings, round *roundRecord) (nonce, ciphertext []byte, commitment string, err error) {
	aad, err := roundAad(settings, round)
	if err != nil {
		return nil, nil, "", err
	}
	seed := make([]byte, 32)
	if _, err = rand.Read(seed); err != nil {
		return nil, nil, "", err
	}
	block, err := aes.NewCipher(settings.SeedKey)
	if err != nil {
		return nil, nil, "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, "", err
	}
	nonce = make([]byte, gcm.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return nil, nil, "", err
	}
	ciphertext = gcm.Seal(nil, nonce, seed, aad)
	h := sha256.New()
	h.Write([]byte(roundCommitmentDomain))
	h.Write(round.RoundId.Bytes())
	h.Write(seed)
	commitment = hex.EncodeToString(h.Sum(nil))
	clear(seed)
	return nonce, ciphertext, commitment, nil
}

func revealRoundSecret(settings *Settings, round *roundRecord) (string, error) {
	aad, err := roundAad(settings, round)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(settings.SeedKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(round.SeedNonce) != gcm.NonceSize() {
		return "", fmt.Errorf("round nonce has invalid length")
	}
	seed, err := gcm.Open(nil, round.SeedNonce, round.SeedCiphertext, aad)
	if err != nil {
		return "", fmt.Errorf("decrypt round seed: %w", err)
	}
	defer clear(seed)
	if len(seed) != 32 {
		return "", fmt.Errorf("round seed has invalid length")
	}
	h := sha256.New()
	h.Write([]byte(roundCommitmentDomain))
	h.Write(round.RoundId.Bytes())
	h.Write(seed)
	if hex.EncodeToString(h.Sum(nil)) != round.WorkloadCommitment {
		return "", fmt.Errorf("round seed does not match commitment")
	}
	return hex.EncodeToString(seed), nil
}

// Reconstructs the original authenticated identity from the immutable round
// rather than mutable process configuration. The current request must still
// address the same competition as both persisted identities.
func roundAad(settings *Settings, round *roundRecord) ([]byte, error) {
	if settings == nil || round == nil || round.RoundId == (server.Id{}) {
		return nil, errors.New("round identity is missing")
	}
	policy, err := decodeRoundPolicySnapshot(round.PolicyJson)
	if err != nil {
		return nil, err
	}
	if settings.CompetitionId != round.CompetitionId || round.CompetitionId != policy.CompetitionId {
		return nil, errors.New("round competition identity does not match its request and policy")
	}
	return []byte(
		roundCommitmentDomain + policy.CompetitionId + "\x00" + round.RoundId.String() + "\x00" + policy.BaseSha,
	), nil
}

const runtimeImageDigestEnvironment = "WARP_IMAGE_DIGEST"

func runtimeImageDigest() (string, error) {
	return validateRuntimeImageDigest(os.Getenv(runtimeImageDigestEnvironment))
}

func validateRuntimeImageDigest(value string) (string, error) {
	imageDigest := strings.TrimSpace(value)
	if !imageDigestPattern.MatchString(imageDigest) {
		return "", errors.New("runtime image digest must be an exact sha256 content identity")
	}
	return imageDigest, nil
}

const (
	maxSelfCheckBytes       = 1 * 1024 * 1024
	maxEvaluatorResultBytes = 8 * 1024 * 1024
	maxRoundBaselineBytes   = 1 * 1024 * 1024
	processTermGrace        = 10 * time.Second
)

type Evaluator interface {
	SelfCheck(context.Context, *Settings) (HostSelfCheck, error)
	Evaluate(context.Context, *Settings, *queuedJob) EvaluationOutcome
}

type CommandEvaluator struct{}

type evaluatorRequest struct {
	Staging              bool             `json:"staging,omitempty"`
	Schema               int              `json:"schema"`
	JobId                string           `json:"job_id"`
	RoundId              string           `json:"round_id"`
	SourceEpoch          int              `json:"source_epoch"`
	Attempt              int              `json:"attempt"`
	CompetitionId        string           `json:"competition_id"`
	BaseSha              string           `json:"base_sha"`
	EvaluatorImageDigest string           `json:"evaluator_image_digest"`
	ApiImageDigest       string           `json:"api_image_digest"`
	WorkerImageDigest    string           `json:"worker_image_digest"`
	ScorerVersion        string           `json:"scorer_version"`
	RoundSeedHex         string           `json:"round_seed_hex"`
	ProvidersPath        string           `json:"providers_path"`
	ProvidersSha256      string           `json:"providers_sha256"`
	RoundBaselinePath    string           `json:"round_baseline_path"`
	RoundBaselineSha256  string           `json:"round_baseline_sha256"`
	PatchPath            string           `json:"patch_path"`
	PatchSha256          string           `json:"patch_sha256"`
	ArtifactDirectory    string           `json:"artifact_directory"`
	ConfigLocalDirectory string           `json:"config_local_directory"`
	VaultLocalDirectory  string           `json:"vault_local_directory"`
	PatchPolicy          PatchPolicy      `json:"patch_policy"`
	EvaluationPolicy     EvaluationPolicy `json:"evaluation_policy"`
}

// This is the strict subset of baseline.json independently authenticated by
// the worker before it freezes or redistributes the scorer-owned document.
type roundBaselineManifest struct {
	G2VolumePolicy     model.CompetitionG2VolumePolicy      `json:"g2_volume_policy,omitempty"`
	WorkCoveragePolicy *model.CompetitionWorkCoveragePolicy `json:"work_coverage_policy,omitempty"`
	ScoreSchema        int                                  `json:"score_schema"`
	Kind               string                               `json:"kind"`
	ScorerVersion      string                               `json:"scorer_version"`
	RoundId            string                               `json:"round_id"`
	ConfigSha256       string                               `json:"config_sha256"`
	RequestTimeoutMs   int64                                `json:"request_timeout_ms"`
	RunFlags           map[string]string                    `json:"run_flags"`
	TakeoverMargin     float64                              `json:"takeover_margin"`
	Replicates         []roundBaselineReplicate             `json:"replicates"`
}

// Carries the recomputed score inputs and public live telemetry for one
// trusted control run.
type roundBaselineReplicate struct {
	WorkCoverage                    *model.CompetitionWorkCoverageSummary `json:"work_coverage,omitempty"`
	RawScore                        float64                               `json:"raw_score"`
	SuccessRate                     float64                               `json:"success_rate"`
	RequestCount                    int64                                 `json:"request_count"`
	ReceivedBytes                   int64                                 `json:"received_bytes"`
	FindProvidersLoadP95Ms          float64                               `json:"findproviders_load_p95_ms"`
	FindProvidersPoolP05            float64                               `json:"findproviders_pool_p05"`
	FindProvidersSampleSpanFraction float64                               `json:"findproviders_sample_span_fraction"`
	LiveMetrics                     map[string]roundBaselineMetricSummary `json:"live_metrics"`
}

// Carries one public metric and its within-run uncertainty.
type roundBaselineMetricSummary struct {
	Value   float64 `json:"value"`
	N       int     `json:"n"`
	BlockSe float64 `json:"block_se,omitempty"`
}

type evaluatorResult struct {
	Schema    int                  `json:"schema"`
	JobId     string               `json:"job_id"`
	Score     *ScoreResult         `json:"score"`
	EvalError *CompetitionError    `json:"eval_error"`
	Security  evaluationSecurity   `json:"security"`
	Artifacts []evaluationArtifact `json:"artifacts"`
}

type evaluationSecurity struct {
	TemplateDatabaseReset      bool   `json:"template_database_reset"`
	RedisReset                 bool   `json:"redis_reset"`
	CgroupContained            bool   `json:"cgroup_contained"`
	ResourceLimits             bool   `json:"resource_limits"`
	ManagementCpuReserved      bool   `json:"management_cpu_reserved"`
	ManagementMemoryReserved   bool   `json:"management_memory_reserved"`
	DefaultDenyNetwork         bool   `json:"default_deny_network"`
	OfflineBuild               bool   `json:"offline_build"`
	OfflineBuildResourceLimits bool   `json:"offline_build_resource_limits"`
	NoProductionSecrets        bool   `json:"no_production_secrets"`
	StructuralPatchCheck       bool   `json:"structural_patch_check"`
	AccountingComplete         bool   `json:"accounting_complete"`
	ResourceReportComplete     bool   `json:"resource_report_complete"`
	CleanupComplete            bool   `json:"cleanup_complete"`
	ImmutableReports           bool   `json:"immutable_reports"`
	CgroupId                   string `json:"cgroup_id"`
	TemplateDatabaseId         string `json:"template_database_id"`
	RedisGenerationId          string `json:"redis_generation_id"`
}

func (self evaluationSecurity) passedFor(evalError *CompetitionError) bool {
	buildBoundary := self.DefaultDenyNetwork && self.OfflineBuild &&
		self.OfflineBuildResourceLimits && self.ManagementCpuReserved &&
		self.ManagementMemoryReserved &&
		self.NoProductionSecrets && self.StructuralPatchCheck &&
		self.CleanupComplete && self.ImmutableReports
	if isCompetitionBuildRejection(evalError) {
		return buildBoundary
	}
	return buildBoundary && self.TemplateDatabaseReset && self.RedisReset &&
		self.CgroupContained && self.ResourceLimits && self.AccountingComplete &&
		self.ResourceReportComplete && self.CgroupId != "" &&
		self.TemplateDatabaseId != "" && self.RedisGenerationId != ""
}

type evaluationArtifact struct {
	Path   string `json:"path"`
	Sha256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type artifactManifest struct {
	SecurityToolchainException    *competitionSecurityToolchainException `json:"security_toolchain_exception,omitempty"`
	ExecutionEvaluatorImageDigest string                                 `json:"execution_evaluator_image_digest,omitempty"`
	Executor                      *competitionExecutorArtifactIdentity   `json:"executor,omitempty"`
	Schema                        int                                    `json:"schema"`
	JobId                         string                                 `json:"job_id"`
	RoundId                       string                                 `json:"round_id"`
	SourceEpoch                   int                                    `json:"source_epoch"`
	Attempt                       int                                    `json:"attempt"`
	EvaluatorImageDigest          string                                 `json:"evaluator_image_digest"`
	ApiImageDigest                string                                 `json:"api_image_digest"`
	WorkerImageDigest             string                                 `json:"worker_image_digest"`
	EvaluatorCommandSha256        string                                 `json:"evaluator_command_sha256"`
	RequestSha256                 string                                 `json:"request_sha256"`
	PatchSha256                   string                                 `json:"patch_sha256"`
	StderrSha256                  string                                 `json:"stderr_sha256"`
	ResultSha256                  string                                 `json:"result_sha256"`
	Security                      evaluationSecurity                     `json:"security"`
	Artifacts                     []evaluationArtifact                   `json:"artifacts"`
	Failure                       *CompetitionError                      `json:"failure,omitempty"`
	Retention                     *artifactRetention                     `json:"retention,omitempty"`
}

func (self CommandEvaluator) SelfCheck(ctx context.Context, settings *Settings) (HostSelfCheck, error) {
	if settings.readinessHostConfig != nil {
		config := settings.readinessHostConfig
		local := *settings
		local.SelfCheckCommand, local.SelfCheckCommandSha256 = config.HostCheckCommand, config.HostCheckSha256
		return qualificationHostSelfCheck(ctx, &local, config.HostConfig)
	}
	return runCompetitionHostSelfCheck(ctx, settings, []string{"--json"}, 30*time.Second)
}

func runCompetitionHostSelfCheck(ctx context.Context, settings *Settings, args []string, timeout time.Duration) (HostSelfCheck, error) {
	if err := verifyPinnedExecutable(settings.SelfCheckCommand, settings.SelfCheckCommandSha256); err != nil {
		return HostSelfCheck{}, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stdout := &boundedBuffer{limit: maxSelfCheckBytes}
	stderr := &boundedBuffer{limit: maxSelfCheckBytes}
	exitCode, err := runContainedCommand(checkCtx, settings.ArtifactRoot, settings.SelfCheckCommand, args, stdout, stderr)
	if err != nil {
		return HostSelfCheck{}, fmt.Errorf("self-check command: %w", err)
	}
	result, err := decodeHostSelfCheck(stdout.Bytes())
	if err != nil {
		return HostSelfCheck{}, fmt.Errorf("decode self-check: %w", err)
	}
	if exitCode != 0 {
		return result, fmt.Errorf("self-check exited %d", exitCode)
	}
	if !result.Eligible(settings) {
		return result, errors.New("evaluator host did not pass every containment and re-baseline check")
	}
	return result, nil
}

func (self CommandEvaluator) Evaluate(ctx context.Context, settings *Settings, job *queuedJob) (outcome EvaluationOutcome) {
	infrastructureFailure := func(code, message string) EvaluationOutcome {
		return EvaluationOutcome{Error: infrastructureError(code, message)}
	}
	if err := verifyPinnedExecutable(settings.EvaluatorCommand, settings.EvaluatorCommandSha256); err != nil {
		return infrastructureFailure("evaluator_identity_mismatch", "pinned evaluator identity check failed")
	}
	roundSettings, err := settingsForFrozenRound(settings, &job.Round)
	if err != nil {
		return infrastructureFailure("round_policy_mismatch", "round policy does not match the frozen evaluator policy")
	}
	settings = roundSettings
	if job.Round.Staging && job.Round.Epoch < 0 ||
		!job.Round.Staging && (job.Round.Epoch < 1 || settings.SeasonPolicy.EpochCount < job.Round.Epoch) {
		return infrastructureFailure("source_epoch_invalid", "round does not map to a configured measured-source epoch")
	}
	for _, local := range []struct {
		path     string
		expected string
	}{
		{settings.ConfigLocalDirectory, settings.EvaluationPolicy.ConfigLocalSha256},
		{settings.VaultLocalDirectory, settings.EvaluationPolicy.VaultLocalSha256},
	} {
		digest, err := hashLocalMountDirectory(local.path)
		if err != nil || digest != local.expected {
			return infrastructureFailure("local_configuration_mismatch", "frozen local configuration failed authentication")
		}
	}
	providers, err := readRoundWorkload(ctx, settings, &job.Round)
	if err != nil {
		return infrastructureFailure("round_workload_unavailable", "committed round workload failed authentication")
	}
	defer clear(providers)
	seed, err := revealRoundSecret(settings, &job.Round)
	if err != nil {
		return infrastructureFailure("round_seed_unavailable", "hidden round seed could not be authenticated")
	}
	attemptDir, err := createAttemptDirectory(settings.ArtifactRoot, job.JobId.String(), job.AttemptCount)
	if err != nil {
		return infrastructureFailure("artifact_create_failed", "job artifact directory could not be created")
	}
	defer func() { _ = sealArtifactDirectory(attemptDir) }()
	requestPath := filepath.Join(attemptDir, "worker-request.json")
	patchPath := filepath.Join(attemptDir, "canonical.patch")
	resultPath := filepath.Join(attemptDir, "worker-result.json")
	stderrPath := filepath.Join(attemptDir, "worker.stderr.log")
	stopProgressMetrics := startEvaluationProgressMetrics(
		ctx,
		filepath.Join(attemptDir, evaluationProgressFileName),
		job.JobId.String(),
		job.RoundId.String(),
		settings.EvaluationPolicy.Replicates,
	)
	defer stopProgressMetrics()
	providersPath, err := materializeRoundWorkload(attemptDir, providers)
	if err != nil {
		return infrastructureFailure("artifact_create_failed", "round workload artifact could not be written")
	}
	if job.RoundBaseline != nil {
		if err := validateRoundBaselineRecord(settings, &job.Round, job.RoundBaseline); err != nil {
			return infrastructureFailure("round_baseline_mismatch", "frozen round baseline failed authentication")
		}
		if err := writeExclusiveFile(
			filepath.Join(attemptDir, "round-baseline.json"),
			job.RoundBaseline.Json,
			0400,
		); err != nil {
			return infrastructureFailure("artifact_create_failed", "frozen round baseline could not be materialized")
		}
	}
	if err := writeExclusiveFile(patchPath, job.Patch, 0400); err != nil {
		return infrastructureFailure("artifact_create_failed", "canonical patch artifact could not be written")
	}
	request := evaluatorRequestForJob(settings, job, seed, attemptDir, patchPath, providersPath)
	requestBytes, err := json.Marshal(request)
	request.RoundSeedHex = ""
	seed = ""
	if err != nil || writeExclusiveFile(requestPath, append(requestBytes, '\n'), 0400) != nil {
		clear(requestBytes)
		return infrastructureFailure("artifact_create_failed", "evaluator request artifact could not be written")
	}
	requestDigest := sha256.Sum256(append(requestBytes, '\n'))
	clear(requestBytes)
	stderrFile, err := os.OpenFile(stderrPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
	if err != nil {
		return infrastructureFailure("artifact_create_failed", "evaluator stderr artifact could not be created")
	}
	evalCtx, cancel := context.WithTimeout(ctx, time.Duration(settings.EvaluationPolicy.ScoreTimeoutSeconds)*time.Second)
	stdout := &boundedBuffer{limit: maxSelfCheckBytes}
	exitCode, runErr := runContainedCommand(evalCtx, attemptDir, settings.EvaluatorCommand,
		[]string{"--request", requestPath, "--result", resultPath}, stdout, stderrFile)
	evaluationCanceled := evalCtx.Err() != nil
	cancel()
	closeErr := stderrFile.Close()
	archiveFailure := true
	defer func() {
		if archiveFailure && outcome.Error != nil {
			outcome = archiveFailedEvaluation(
				ctx, settings, job, attemptDir, hex.EncodeToString(requestDigest[:]), outcome.Error,
				candidateStageFailureEligible(evaluationCanceled, exitCode, runErr, closeErr),
			)
		}
	}()
	if runErr != nil || closeErr != nil {
		return infrastructureFailure("evaluator_process_failed", "evaluator process could not be completed and reaped")
	}
	if exitCode != 0 {
		return infrastructureFailure("evaluator_exit", fmt.Sprintf("evaluator exited with status %d", exitCode))
	}
	resultBytes, err := readRegularFile(resultPath, maxEvaluatorResultBytes)
	if err != nil {
		return infrastructureFailure("evaluator_result_missing", "evaluator result is missing or malformed")
	}
	var result evaluatorResult
	decoder := json.NewDecoder(bytes.NewReader(resultBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || result.Schema != 1 || result.JobId != job.JobId.String() {
		return infrastructureFailure("evaluator_result_invalid", "evaluator result identity or schema is invalid")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return infrastructureFailure("evaluator_result_invalid", "evaluator result contains trailing data")
	}
	if (result.Score == nil) == (result.EvalError == nil) {
		return infrastructureFailure("evaluator_result_invalid", "evaluator must return exactly one of score or eval_error")
	}
	if result.Score != nil {
		if err := validateScore(result.Score); err != nil {
			return EvaluationOutcome{
				Error: terminalInfrastructureError(
					"score_result_invalid",
					"pinned scorer returned an invalid result",
				),
			}
		}
		if !scoreMatchesFrozenMargin(result.Score, settings.EvaluationPolicy.TakeoverMargin) ||
			!scoreMatchesFrozenG2Policy(result.Score, settings.EvaluationPolicy.G2VolumePolicy, settings.EvaluationPolicy.WorkCoveragePolicy) {
			return EvaluationOutcome{Error: terminalInfrastructureError(
				"score_result_invalid", "pinned scorer used a policy different from the frozen round",
			)}
		}
	}
	if result.EvalError != nil {
		if err := validateEvaluationError(result.EvalError); err != nil {
			return infrastructureFailure("evaluator_result_invalid", "evaluator returned an invalid typed error")
		}
	}
	if !result.Security.passedFor(result.EvalError) {
		return infrastructureFailure("containment_gate_failed", "evaluator did not prove every security gate required for its completed phase")
	}
	artifacts, err := authenticateResultArtifacts(attemptDir, result.Artifacts, result.EvalError)
	if err != nil {
		return infrastructureFailure("artifact_authentication_failed", "retained evaluator artifacts failed authentication")
	}
	var roundBaselineJson []byte
	var roundBaselineSha256 string
	roundBaselineJson, err = readRegularFile(filepath.Join(attemptDir, "baseline.json"), maxRoundBaselineBytes)
	if err != nil {
		return infrastructureFailure("round_baseline_missing", "evaluator did not return its authenticated round baseline")
	}
	roundBaselineSha256, err = validateRoundBaselineJson(settings, &job.Round, roundBaselineJson)
	if err != nil {
		clear(roundBaselineJson)
		return infrastructureFailure("round_baseline_invalid", "evaluator returned an invalid round baseline")
	}
	if job.RoundBaseline != nil &&
		(job.RoundBaseline.Sha256 != roundBaselineSha256 || !bytes.Equal(job.RoundBaseline.Json, roundBaselineJson)) {
		clear(roundBaselineJson)
		return infrastructureFailure("round_baseline_changed", "evaluator changed the frozen round baseline")
	}
	if result.Score != nil {
		baselineSha256, ok := result.Score.Diagnostics["baseline_sha256"].(string)
		if !ok || baselineSha256 != roundBaselineSha256 {
			clear(roundBaselineJson)
			return infrastructureFailure("score_baseline_mismatch", "score does not identify the frozen round baseline")
		}
	}
	resultHash := sha256.Sum256(resultBytes)
	requestHash, _, requestHashErr := hashRegularFile(requestPath)
	patchHash, _, patchHashErr := hashRegularFile(patchPath)
	stderrHash, _, stderrHashErr := hashRegularFile(stderrPath)
	if requestHashErr != nil || patchHashErr != nil || stderrHashErr != nil || patchHash != job.PatchSha256 {
		return infrastructureFailure("artifact_authentication_failed", "trusted worker artifacts failed authentication")
	}
	manifest := artifactManifest{
		Schema: 1, JobId: job.JobId.String(), RoundId: job.RoundId.String(),
		SourceEpoch: evaluationSourceEpoch(&job.Round),
		Attempt:     job.AttemptCount, EvaluatorImageDigest: job.EvaluatorImageDigest,
		ApiImageDigest: job.ApiImageDigest, WorkerImageDigest: job.WorkerImageDigest,
		EvaluatorCommandSha256: settings.EvaluatorCommandSha256,
		RequestSha256:          requestHash, PatchSha256: patchHash, StderrSha256: stderrHash,
		ResultSha256: hex.EncodeToString(resultHash[:]), Security: result.Security,
		Artifacts: artifacts,
	}
	if _, err := json.Marshal(manifest); err != nil {
		return infrastructureFailure("artifact_manifest_failed", "artifact manifest could not be encoded")
	}
	if err := sealArtifactDirectory(attemptDir); err != nil {
		return infrastructureFailure("artifact_seal_failed", "artifact directory could not be sealed read-only")
	}
	archiveFailure = false
	if settings.artifactArchive == nil {
		return infrastructureFailure("artifact_archive_unavailable", "durable artifact retention is unavailable")
	}
	archivedManifest, err := settings.artifactArchive.ArchiveAttempt(
		ctx,
		settings,
		job,
		attemptDir,
		manifest,
	)
	if err != nil {
		outcome := infrastructureFailure("artifact_archive_failed", "durable artifact retention failed")
		outcome.archiveFailure = competitionArtifactArchiveFailureDetails("archive_attempt", err)
		return outcome
	}
	return EvaluationOutcome{
		Score: result.Score, Error: result.EvalError,
		ArtifactManifest: archivedManifest, RoundBaselineJson: roundBaselineJson,
		RoundBaselineSha256: roundBaselineSha256,
	}
}

// Build the complete immutable handoff from the claimed queue row.
func evaluatorRequestForJob(settings *Settings, job *queuedJob, seed, attemptDir, patchPath, providersPath string) evaluatorRequest {
	roundBaselinePath := ""
	roundBaselineSha256 := ""
	if job.RoundBaseline != nil {
		roundBaselinePath = filepath.Join(attemptDir, "round-baseline.json")
		roundBaselineSha256 = job.RoundBaseline.Sha256
	}
	return evaluatorRequest{
		Staging: job.Round.Staging && settings.AutomationPolicy.Enabled && settings.AutomationPolicy.Staging,
		Schema:  1, JobId: job.JobId.String(), RoundId: job.RoundId.String(),
		SourceEpoch: evaluationSourceEpoch(&job.Round),
		Attempt:     job.AttemptCount, CompetitionId: settings.CompetitionId,
		BaseSha: settings.BaseSha, EvaluatorImageDigest: job.EvaluatorImageDigest,
		ApiImageDigest: job.ApiImageDigest, WorkerImageDigest: job.WorkerImageDigest,
		ScorerVersion: settings.scorerVersion(), RoundSeedHex: seed, PatchPath: patchPath,
		PatchSha256:   job.PatchSha256,
		ProvidersPath: providersPath, ProvidersSha256: job.Round.ProvidersSha256,
		RoundBaselinePath: roundBaselinePath, RoundBaselineSha256: roundBaselineSha256,
		ArtifactDirectory:    attemptDir,
		ConfigLocalDirectory: settings.ConfigLocalDirectory,
		VaultLocalDirectory:  settings.VaultLocalDirectory,
		PatchPolicy:          settings.PatchPolicy,
		EvaluationPolicy:     settings.EvaluationPolicy.Clone(),
	}
}

// This fixed allowlist prevents a scorer document from smuggling an expanded
// telemetry surface through the control-plane database.
var roundBaselineLiveMetrics = map[string]bool{
	"ttfb_p50_ms":                true,
	"ttfb_p95_ms":                true,
	"throughput_p50_bytes_per_s": true,
	"throughput_p95_bytes_per_s": true,
}

// Verifies the exact scorer document and returns the digest that becomes the
// immutable round control identity.
func validateRoundBaselineJson(settings *Settings, round *roundRecord, content []byte) (string, error) {
	if settings == nil || round == nil || len(content) == 0 || maxRoundBaselineBytes < len(content) {
		return "", errors.New("round baseline is empty, oversized, or unbound")
	}
	manifest := &roundBaselineManifest{}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(manifest); err != nil {
		return "", err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return "", errors.New("round baseline contains trailing data")
	}
	policy, err := decodeRoundPolicySnapshot(round.PolicyJson)
	if err != nil {
		return "", err
	}
	if manifest.ScoreSchema != ScoreSchema || manifest.Kind != "sim-latency-score-baseline" ||
		manifest.ScorerVersion != settings.scorerVersion() || manifest.ScorerVersion != policy.ScorerVersion ||
		manifest.G2VolumePolicy != settings.EvaluationPolicy.G2VolumePolicy || manifest.G2VolumePolicy != policy.EvaluationPolicy.G2VolumePolicy ||
		!reflect.DeepEqual(manifest.WorkCoveragePolicy, settings.EvaluationPolicy.WorkCoveragePolicy) || !reflect.DeepEqual(manifest.WorkCoveragePolicy, policy.EvaluationPolicy.WorkCoveragePolicy) ||
		manifest.RoundId != round.RoundId.String() ||
		manifest.ConfigSha256 != round.ProvidersSha256 ||
		manifest.RequestTimeoutMs != settings.EvaluationPolicy.RequestTimeoutMs ||
		manifest.TakeoverMargin != settings.EvaluationPolicy.TakeoverMargin ||
		len(manifest.RunFlags) == 0 || len(manifest.Replicates) != settings.EvaluationPolicy.Replicates ||
		policy.EvaluationPolicy.RequestTimeoutMs != manifest.RequestTimeoutMs ||
		policy.EvaluationPolicy.TakeoverMargin != manifest.TakeoverMargin {
		return "", errors.New("round baseline identity does not match the frozen round")
	}
	finite := func(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }
	finitePositive := func(value float64) bool { return finite(value) && 0 < value }
	finiteNonnegative := func(value float64) bool { return finite(value) && 0 <= value }
	for _, replicate := range manifest.Replicates {
		if manifest.WorkCoveragePolicy != nil {
			coverage := replicate.WorkCoverage
			if model.ValidateCompetitionWorkCoverageSummary(coverage) != nil || coverage.CompletedPages <= 0 || coverage.CompletedBytes <= 0 ||
				manifest.Replicates[0].WorkCoverage == nil || coverage.PlanSha256 != manifest.Replicates[0].WorkCoverage.PlanSha256 {
				return "", errors.New("round baseline lacks a nondegenerate independent work coverage qualification")
			}
		} else if replicate.WorkCoverage != nil {
			return "", errors.New("historical round baseline contains prospective coverage")
		}
		if !finitePositive(replicate.RawScore) ||
			float64(manifest.RequestTimeoutMs) < replicate.RawScore ||
			!finite(replicate.SuccessRate) || replicate.SuccessRate < 0.97 || 1 < replicate.SuccessRate ||
			replicate.RequestCount <= 0 || replicate.ReceivedBytes <= 0 ||
			!finiteNonnegative(replicate.FindProvidersLoadP95Ms) ||
			!finitePositive(replicate.FindProvidersPoolP05) ||
			!finite(replicate.FindProvidersSampleSpanFraction) ||
			replicate.FindProvidersSampleSpanFraction < 0.90 || 1 < replicate.FindProvidersSampleSpanFraction ||
			len(replicate.LiveMetrics) != len(roundBaselineLiveMetrics) {
			return "", errors.New("round baseline replicate is invalid")
		}
		for name, metric := range replicate.LiveMetrics {
			if !roundBaselineLiveMetrics[name] || !finiteNonnegative(metric.Value) ||
				metric.N <= 0 || !finiteNonnegative(metric.BlockSe) {
				return "", errors.New("round baseline live metric is invalid")
			}
		}
	}
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:]), nil
}

// Binds stored bytes to the exact source, workload, evaluator, and qualified
// hardware identities required by the current worker.
func validateRoundBaselineRecord(settings *Settings, round *roundRecord, baseline *roundBaselineRecord) error {
	if baseline == nil || baseline.RoundId != round.RoundId ||
		!sha256Pattern.MatchString(baseline.Sha256) ||
		baseline.BaseSha != settings.BaseSha || baseline.ProvidersSha256 != round.ProvidersSha256 ||
		baseline.EvaluatorImageDigest != settings.EvaluatorImageDigest ||
		baseline.ScorerVersion != settings.scorerVersion() ||
		baseline.HardwareId != settings.EvaluationPolicy.HardwareId ||
		baseline.HostQualificationSha256 != competitionBaselineQualification(settings, round.RoundId) ||
		baseline.SourceJobId == (server.Id{}) || baseline.SourceAttempt <= 0 ||
		!sha256Pattern.MatchString(baseline.SourceArtifactManifestSha256) || baseline.CreatedAt.IsZero() {
		return errors.New("round baseline record identity is invalid")
	}
	digest, err := validateRoundBaselineJson(settings, round, baseline.Json)
	if err != nil {
		return err
	}
	if digest != baseline.Sha256 {
		return errors.New("round baseline record digest does not match its bytes")
	}
	return nil
}

// Staging rounds always exercise the frozen season baseline, regardless of
// their staging-era sequence number. Production epoch N evaluates the source
// promoted from epoch N-1.
func evaluationSourceEpoch(round *roundRecord) int {
	if policy, err := decodeRoundPolicySnapshot(round.PolicyJson); err == nil && policy.AutomationPolicy != nil && policy.AutomationPolicy.Enabled {
		return policy.AutomationPolicy.SourceGeneration
	}
	if round.Staging {
		return 0
	}
	return round.Epoch - 1
}

// hashLocalMountDirectory authenticates the exact regular files exposed by a
// direct config/local or vault/local bind. The manifest format is one sorted
// "SHA256<two spaces>relative-path" record per file, including its newline.
// Paths with control characters and every non-regular entry are rejected so
// the host shell gate can compute the same digest without ambiguous escaping.
func hashLocalMountDirectory(root string) (string, error) {
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("local mount root is not a regular directory")
	}
	var paths []string
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("local mount contains a symbolic link")
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("local mount contains a non-regular entry")
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == "." || strings.ContainsAny(relative, "\r\n\x00") {
			return errors.New("local mount contains an unsafe path")
		}
		paths = append(paths, filepath.ToSlash(relative))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	manifest := sha256.New()
	for _, relative := range paths {
		digest, _, err := hashRegularFile(filepath.Join(root, filepath.FromSlash(relative)))
		if err != nil {
			return "", err
		}
		if _, err := fmt.Fprintf(manifest, "%s  %s\n", digest, relative); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(manifest.Sum(nil)), nil
}

// New rounds freeze the complete host command identity. Legacy rounds retain
// their schema-one policy during the rolling upgrade; they never had that pin.
func storedPolicyMatches(settings *Settings, stored json.RawMessage) bool {
	actual, err := decodeRoundPolicySnapshot(stored)
	if err != nil {
		return false
	}
	expectedBytes, err := policySnapshot(settings)
	if err != nil {
		return false
	}
	if actual.Schema == 1 {
		var expected roundPolicySnapshot
		if err := json.Unmarshal(expectedBytes, &expected); err != nil {
			return false
		}
		expected.Schema = 1
		expected.EvaluatorCommand = ""
		expected.EvaluatorCommandSha256 = ""
		expectedBytes, err = json.Marshal(expected)
		if err != nil {
			return false
		}
	}
	actualBytes, err := json.Marshal(actual)
	return err == nil && bytes.Equal(actualBytes, expectedBytes)
}

// Staging rounds created after the no-margin change freeze zero in their own
// policy snapshot. Historical staging rounds retain their original margin;
// neither case changes the production policy in process configuration.
func settingsForFrozenRound(settings *Settings, round *roundRecord) (*Settings, error) {
	if settings == nil || round == nil {
		return nil, errors.New("round policy is missing")
	}
	copy := *settings
	copy.EvaluationPolicy = settings.EvaluationPolicy.Clone()
	policy, err := decodeRoundPolicySnapshot(round.PolicyJson)
	if err != nil {
		return nil, err
	}
	// A staged future policy is never inherited by an already frozen round.
	// Its image and command pins must still match the immutable snapshot below.
	copy.EvaluationPolicy.G2VolumePolicy = policy.EvaluationPolicy.G2VolumePolicy
	copy.EvaluationPolicy.WorkCoveragePolicy = policy.EvaluationPolicy.WorkCoveragePolicy
	copy.EvaluationPolicy.SourceGraphPolicy = policy.EvaluationPolicy.SourceGraphPolicy
	copy.DistributedEvaluationPolicy = policy.DistributedEvaluationPolicy
	copy.distributedRoundEpoch = round.Epoch
	if policy.DistributedEvaluationPolicy != nil {
		if round.Staging || round.Epoch < policy.DistributedEvaluationPolicy.FromEpoch || settings.FutureEpochPolicy == nil ||
			!sameCompetitionDistributedPolicy(policy.DistributedEvaluationPolicy, settings.FutureEpochPolicy.DistributedEvaluationPolicy) {
			return nil, errors.New("distributed execution is not approved for this exact frozen round")
		}
	}
	if round.Staging {
		if policy.AutomationPolicy == nil || !policy.AutomationPolicy.Enabled {
			copy.AutomationPolicy = model.CompetitionAutomationPolicy{}
		} else if !policy.AutomationPolicy.Staging || !settings.AutomationPolicy.Staging {
			return nil, ErrConflict
		}
		if policy.EvaluationPolicy.TakeoverMargin == 0 {
			copy.EvaluationPolicy.TakeoverMargin = 0
		}
	}
	if !storedPolicyMatches(&copy, round.PolicyJson) {
		return nil, errors.New("round policy does not match the frozen evaluator policy")
	}
	return &copy, nil
}

func validateEvaluationError(evalError *CompetitionError) error {
	if evalError == nil || evalError.Code == "" || evalError.Message == "" || 1024 < len(evalError.Message) {
		return errors.New("incomplete evaluation error")
	}
	if evalError.Kind != "submission" && evalError.Kind != "infrastructure" {
		return errors.New("invalid evaluation error kind")
	}
	if evalError.Kind == "submission" && evalError.Retriable {
		return errors.New("submission errors cannot be retriable")
	}
	return nil
}

func verifyPinnedExecutable(path, expected string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return errors.New("pinned command is not a regular executable")
	}
	digest, _, err := hashRegularFile(path)
	if err != nil {
		return err
	}
	if digest != expected {
		return errors.New("pinned command SHA-256 mismatch")
	}
	return nil
}

func createAttemptDirectory(root, jobId string, attempt int) (string, error) {
	if !filepath.IsAbs(root) || root == string(filepath.Separator) {
		return "", errors.New("unsafe artifact root")
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&0022 != 0 {
		return "", errors.New("artifact root must be an existing non-group/world-writable directory")
	}
	jobDir := filepath.Join(root, jobId)
	if err := os.Mkdir(jobDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	jobInfo, err := os.Lstat(jobDir)
	if err != nil || !jobInfo.IsDir() || jobInfo.Mode()&0022 != 0 {
		return "", errors.New("unsafe job artifact directory")
	}
	attemptDir := filepath.Join(jobDir, fmt.Sprintf("attempt-%02d", attempt))
	if err := os.Mkdir(attemptDir, 0700); err != nil {
		return "", err
	}
	return attemptDir, nil
}

// The control API and evaluator worker may run on different hosts. Always
// materialize the authenticated workload inside the private attempt directory
// instead of handing the sandbox a control-plane-local path.
func materializeRoundWorkload(attemptDir string, providers []byte) (string, error) {
	providersPath := filepath.Join(attemptDir, "providers.yml")
	if err := writeExclusiveFile(providersPath, providers, 0400); err != nil {
		return "", err
	}
	return providersPath, nil
}

func writeExclusiveFile(path string, value []byte, mode os.FileMode) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		file.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if _, err := file.Write(value); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func readRegularFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || limit < info.Size() {
		return nil, errors.New("file is absent, non-regular, empty, or oversized")
	}
	return os.ReadFile(path)
}

func authenticateArtifacts(root string, declared []evaluationArtifact) ([]evaluationArtifact, error) {
	return authenticateArtifactsRequired(root, declared, map[string]bool{
		"accounting.json": false, "baseline.json": false, "resources.json": false,
		"score.json": false, "evaluation.complete.json": false,
	})
}

// A refusal before candidate execution has authenticated build evidence, but
// cannot have measurement artifacts or a completed evaluation score.
func isCompetitionBuildRejection(evalError *CompetitionError) bool {
	return evalError != nil && evalError.Kind == "submission" &&
		(evalError.Code == "candidate_build_failed" || evalError.Code == "patch_does_not_apply")
}

func authenticateResultArtifacts(root string, declared []evaluationArtifact, evalError *CompetitionError) ([]evaluationArtifact, error) {
	if isCompetitionBuildRejection(evalError) {
		return authenticateArtifactsRequired(root, declared, map[string]bool{
			"baseline.json": false, "submission-error.json": false, "evaluation.complete.json": false,
		})
	}
	return authenticateArtifacts(root, declared)
}

func authenticateArtifactsRequired(root string, declared []evaluationArtifact, required map[string]bool) ([]evaluationArtifact, error) {
	if len(declared) == 0 {
		return nil, errors.New("no artifacts declared")
	}
	result := append([]evaluationArtifact(nil), declared...)
	sort.Slice(result, func(i, j int) bool { return result[i].Path < result[j].Path })
	seen := map[string]bool{}
	for i := range result {
		item := &result[i]
		if item.Path == "" || filepath.IsAbs(item.Path) || filepath.Clean(item.Path) != item.Path || strings.HasPrefix(item.Path, "..") || seen[item.Path] {
			return nil, errors.New("unsafe or duplicate artifact path")
		}
		seen[item.Path] = true
		full := filepath.Join(root, item.Path)
		rel, err := filepath.Rel(root, full)
		if err != nil || strings.HasPrefix(rel, "..") {
			return nil, errors.New("artifact escapes job directory")
		}
		digest, size, err := hashRegularFile(full)
		if err != nil || digest != item.Sha256 || size != item.Bytes {
			return nil, errors.New("artifact size or hash mismatch")
		}
		if _, ok := required[item.Path]; ok {
			required[item.Path] = true
		}
	}
	for _, present := range required {
		if !present {
			return nil, errors.New("mandatory artifact missing")
		}
	}
	return result, nil
}

func hashRegularFile(path string) (string, int64, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, errors.New("artifact is not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	h := sha256.New()
	n, err := io.Copy(h, file)
	if err != nil || n != info.Size() {
		return "", 0, errors.New("artifact changed while hashing")
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func sealArtifactDirectory(root string) error {
	var directories []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() && !info.IsDir() {
			return errors.New("artifact tree contains a non-regular entry")
		}
		if info.IsDir() {
			directories = append(directories, path)
			return nil
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		err = file.Sync()
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		return os.Chmod(path, 0400)
	})
	if err != nil {
		return err
	}
	for i := len(directories) - 1; 0 <= i; i-- {
		if err := os.Chmod(directories[i], 0500); err != nil {
			return err
		}
	}
	return nil
}

// Own the process group through termination, including descendants that outlive
// its leader. Bound inherited output pipes and ignore already-dead zombies.
func runContainedCommand(ctx context.Context, directory, command string, args []string, stdout, stderr io.Writer) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	cmd := exec.Command(command, args...)
	cmd.Dir = directory
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C", "TZ=UTC"}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = processTermGrace
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		timer := time.NewTimer(processTermGrace)
		leaderWaited := false
		select {
		case waitErr = <-done:
			leaderWaited = true
		case <-timer.C:
		}
		timer.Stop()
		// A cooperative leader is not proof that its whole group stopped.
		terminateErr := terminateContainedProcessGroup(cmd.Process.Pid)
		if !leaderWaited {
			waitErr = <-done
		}
		return cmd.ProcessState.ExitCode(), errors.Join(ctx.Err(), terminateErr)
	}

	if running, err := containedProcessGroupRunning(cmd.Process.Pid); err != nil || running {
		terminateErr := terminateContainedProcessGroup(cmd.Process.Pid)
		return cmd.ProcessState.ExitCode(), errors.Join(errors.New("evaluator left a descendant process running"), err, terminateErr)
	}
	if waitErr != nil {
		var exitError *exec.ExitError
		if errors.As(waitErr, &exitError) {
			return exitError.ExitCode(), nil
		}
		return -1, waitErr
	}
	return 0, nil
}

// Reap responsibility can outlive termination; only live members keep the wait active.
func terminateContainedProcessGroup(processGroupId int) error {
	control := containedProcessGroupControl{
		signal:  syscall.Kill,
		running: containedProcessGroupRunning,
	}
	return control.terminate(processGroupId)
}

// Native signaling and inspection are separate observations of a changing
// group. Keeping these operations paired permits exact exit-ordering tests
// without altering the production clock, deadline, or polling interval.
type containedProcessGroupControl struct {
	signal  func(int, syscall.Signal) error
	running func(int) (bool, error)
}

// The caller owns this group; every signal and inspection keeps that identity.
// Darwin can refuse signals while an exiting member is not yet a zombie.
// Keep joining that state within the original deadline, never treating a
// signal result alone as proof that descriptors and descendants are gone.
func (self containedProcessGroupControl) terminate(processGroupId int) error {
	deadline := time.Now().Add(processTermGrace)
	for {
		var signalErr error
		if err := self.signal(-processGroupId, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			signalErr = fmt.Errorf("kill evaluator process group: %w", err)
			if !errors.Is(err, syscall.EPERM) {
				return signalErr
			}
		}
		running, inspectErr := self.running(processGroupId)
		if inspectErr != nil {
			return errors.Join(signalErr, inspectErr)
		}
		if !running {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.Join(signalErr, errors.New("evaluator process group did not terminate"))
		}
		// An orphaned zombie may await the host reaper indefinitely. Only
		// live group members, not kill(pid, 0) alone, keep this wait active.
		<-time.After(10 * time.Millisecond)
	}
}

func exitStatus(err error) int {
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		return exitError.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

type boundedBuffer struct {
	mu       sync.Mutex
	buffer   bytes.Buffer
	limit    int
	exceeded bool
}

func (self *boundedBuffer) Write(value []byte) (int, error) {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.exceeded || self.limit < self.buffer.Len()+len(value) {
		self.exceeded = true
		return 0, errors.New("command output exceeded limit")
	}
	return self.buffer.Write(value)
}

func (self *boundedBuffer) Bytes() []byte {
	self.mu.Lock()
	defer self.mu.Unlock()
	return bytes.Clone(self.buffer.Bytes())
}

const hardRequestBodyLimit = 2 * 1024 * 1024

func HealthHandler(w http.ResponseWriter, r *http.Request) {
	writeCompetitionJson(w, http.StatusOK, DefaultService().Health())
}

func ReadyHandler(w http.ResponseWriter, r *http.Request) {
	service := DefaultService()
	principal, ok := requirePrincipal(w, r, service, true)
	if !ok || principal == nil {
		return
	}
	result, evalError := service.Ready(r.Context())
	if evalError != nil {
		writeCompetitionJson(w, http.StatusServiceUnavailable, evalError)
		return
	}
	writeCompetitionJson(w, http.StatusOK, result)
}

func InfoHandler(w http.ResponseWriter, r *http.Request) {
	result, evalError := DefaultService().Info(r.Context())
	if evalError != nil {
		writeCompetitionJson(w, http.StatusServiceUnavailable, evalError)
		return
	}
	writeCompetitionJson(w, http.StatusOK, result)
}

func LeaderboardHandler(w http.ResponseWriter, r *http.Request) {
	includeStaging, queryError := leaderboardIncludeStaging(r)
	if queryError != nil {
		writeCompetitionJson(w, http.StatusBadRequest, queryError)
		return
	}
	result, evalError := DefaultService().Leaderboards(r.Context(), includeStaging)
	if evalError != nil {
		writeCompetitionJson(w, http.StatusServiceUnavailable, evalError)
		return
	}
	writeCompetitionJson(w, http.StatusOK, result)
}

// Keeps the public production view as the default while admitting one strict
// opt-in used to reconcile the fee-free staging lifecycle.
func leaderboardIncludeStaging(r *http.Request) (bool, *CompetitionError) {
	values, present := r.URL.Query()["include_staging"]
	if !present {
		return false, nil
	}
	if len(values) != 1 || (values[0] != "true" && values[0] != "false") {
		return false, submissionError(
			"invalid_include_staging",
			"include_staging must appear once with value true or false",
		)
	}
	return values[0] == "true", nil
}

func GetRoundWorkloadHandler(w http.ResponseWriter, r *http.Request) {
	values := router.GetPathValues(r)
	if len(values) != 1 {
		writeCompetitionJson(w, http.StatusBadRequest, submissionError("invalid_round_id", "round id is missing"))
		return
	}
	roundId, err := server.ParseId(values[0])
	if err != nil {
		writeCompetitionJson(w, http.StatusBadRequest, submissionError("invalid_round_id", "round id is malformed"))
		return
	}
	providers, digest, status, evalError := DefaultService().GetRoundWorkload(r.Context(), roundId)
	if evalError != nil {
		writeCompetitionJson(w, status, evalError)
		return
	}
	defer clear(providers)
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="providers.yml"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(providers)))
	w.Header().Set("ETag", `"`+digest+`"`)
	w.Header().Set("X-Content-SHA256", digest)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(providers)
}

func GenerateRoundHandler(w http.ResponseWriter, r *http.Request) {
	service := DefaultService()
	if _, ok := requirePrincipal(w, r, service, true); !ok {
		return
	}
	var args GenerateRoundArgs
	if evalError := decodeCompetitionBody(w, r, &args, 16*1024); evalError != nil {
		writeCompetitionJson(w, http.StatusBadRequest, evalError)
		return
	}
	result, evalError := service.GenerateRound(r.Context(), args)
	if evalError != nil {
		status := http.StatusBadRequest
		if evalError.Code == "round_overlap" || evalError.Code == "staging_evaluation_running" {
			status = http.StatusConflict
		} else if evalError.Kind == "infrastructure" {
			status = http.StatusServiceUnavailable
		}
		writeCompetitionJson(w, status, evalError)
		return
	}
	writeCompetitionJson(w, http.StatusCreated, result)
}

// Creates or explicitly replaces one staging-era epoch. An empty body keeps
// the original operator call compatible and selects the bounded default
// window; supplied timestamps allow shorter integration cycles.
func GenerateStagingRoundHandler(w http.ResponseWriter, r *http.Request) {
	service := DefaultService()
	if _, ok := requirePrincipal(w, r, service, true); !ok {
		return
	}
	var args GenerateStagingRoundArgs
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		if evalError := decodeCompetitionBody(w, r, &args, 16*1024); evalError != nil {
			writeCompetitionJson(w, http.StatusBadRequest, evalError)
			return
		}
	}
	result, evalError := service.GenerateStagingRound(r.Context(), args)
	if evalError != nil {
		status := http.StatusBadRequest
		if evalError.Code == "staging_round_open" || evalError.Code == "staging_evaluation_running" || evalError.Code == "season_started" {
			status = http.StatusConflict
		} else if evalError.Kind == "infrastructure" {
			status = http.StatusServiceUnavailable
		}
		writeCompetitionJson(w, status, evalError)
		return
	}
	writeCompetitionJson(w, http.StatusCreated, result)
}

// CloseStagingRoundHandler stops new staging admissions without canceling any
// accepted work. The worker remains responsible for draining and finalizing.
func CloseStagingRoundHandler(w http.ResponseWriter, r *http.Request) {
	service := DefaultService()
	if _, ok := requirePrincipal(w, r, service, true); !ok {
		return
	}
	result, evalError := service.CloseStagingRound(r.Context())
	if evalError != nil {
		status := http.StatusConflict
		if evalError.Kind == "infrastructure" {
			status = http.StatusServiceUnavailable
		}
		writeCompetitionJson(w, status, evalError)
		return
	}
	writeCompetitionJson(w, http.StatusOK, result)
}

func SubmitScoreHandler(w http.ResponseWriter, r *http.Request) {
	service := DefaultService()
	principal, ok := requirePrincipal(w, r, service, false)
	if !ok {
		return
	}
	var args ScoreArgs
	limit := int64(hardRequestBodyLimit)
	if service.settings != nil && service.settings.PatchPolicy.MaxPatchBytes*6+4096 < hardRequestBodyLimit {

		limit = int64(service.settings.PatchPolicy.MaxPatchBytes*6 + 4096)
	}
	if evalError := decodeCompetitionBody(w, r, &args, limit); evalError != nil {
		status := http.StatusBadRequest
		if evalError.Code == "request_too_large" {
			status = http.StatusRequestEntityTooLarge
		}
		writeCompetitionJson(w, status, evalError)
		return
	}
	result, status, evalError := service.Submit(r.Context(), args, principal)
	if evalError != nil {
		writeCompetitionJson(w, status, evalError)
		return
	}
	writeCompetitionJson(w, status, result)
}

func GetScoreHandler(w http.ResponseWriter, r *http.Request) {
	service := DefaultService()
	principal, ok := requirePrincipal(w, r, service, false)
	if !ok {
		return
	}
	values := router.GetPathValues(r)
	if len(values) != 1 {
		writeCompetitionJson(w, http.StatusBadRequest, submissionError("invalid_job_id", "job id is missing"))
		return
	}
	jobId, err := server.ParseId(values[0])
	if err != nil {
		writeCompetitionJson(w, http.StatusBadRequest, submissionError("invalid_job_id", "job id is malformed"))
		return
	}
	result, status, evalError := service.GetScore(r.Context(), jobId, principal)
	if evalError != nil {
		writeCompetitionJson(w, status, evalError)
		return
	}
	writeCompetitionJson(w, status, result)
}

func requirePrincipal(w http.ResponseWriter, r *http.Request, service *Service, operator bool) (*Principal, bool) {
	settings, err := service.Settings()
	if err != nil {
		writeCompetitionJson(w, http.StatusServiceUnavailable, infrastructureError("configuration_unavailable", "competition configuration is not ready"))
		return nil, false
	}
	principal, ok := Authenticate(r, settings)
	if !ok || operator && principal.Role != "operator" ||
		!operator && principal.Role != "operator" && principal.Role != "submitter" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="competition"`)
		writeCompetitionJson(w, http.StatusUnauthorized, &CompetitionError{
			Kind: "auth", Code: "unauthorized", Message: "missing or invalid competition bearer token", Retriable: false,
		})
		return nil, false
	}
	return principal, true
}

func decodeCompetitionBody(w http.ResponseWriter, r *http.Request, value any, limit int64) *CompetitionError {
	if contentType := r.Header.Get("Content-Type"); contentType != "" && !strings.HasPrefix(strings.ToLower(contentType), "application/json") {
		return submissionError("invalid_content_type", "Content-Type must be application/json")
	}
	if r.Body == nil {
		return submissionError("invalid_json", "request body is required")
	}
	reader := http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(reader)
	if err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			return submissionError("request_too_large", "request body exceeds the published limit")
		}
		return submissionError("invalid_json", "request body could not be read")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return submissionError("invalid_json", "request body is not valid for this endpoint")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return submissionError("invalid_json", "request body must contain one JSON value")
	}
	return nil
}

func writeCompetitionJson(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(true)
	if err := encoder.Encode(value); err != nil {
		return
	}
}

const (
	evaluationProgressFileName  = "evaluation-progress.json"
	maxEvaluationProgressBytes  = 256 * 1024
	evaluationProgressPollEvery = time.Second
)

var competitionLiveEvaluationMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork", Subsystem: "competition", Name: "live_evaluation_metric_value",
	Help: "Completed baseline and candidate replicate p50/p95 values for the current internal evaluation.",
}, []string{"job_id", "round_id", "role", "replicate", "metric", "quantile", "significance"})

func init() {
	prometheus.MustRegister(competitionLiveEvaluationMetric)
}

type evaluationProgress struct {
	Schema             int                        `json:"schema"`
	Kind               string                     `json:"kind"`
	JobId              string                     `json:"job_id"`
	RoundId            string                     `json:"round_id"`
	Phase              string                     `json:"phase"`
	ReplicateCount     int                        `json:"replicate_count"`
	BaselineCompleted  int                        `json:"baseline_completed"`
	CandidateCompleted int                        `json:"candidate_completed"`
	UpdatedUnixMs      int64                      `json:"updated_unix_ms"`
	Metrics            []evaluationProgressMetric `json:"metrics"`
}

type evaluationProgressMetric struct {
	Role         string   `json:"role"`
	Replicate    int      `json:"replicate"`
	Metric       string   `json:"metric"`
	Quantile     string   `json:"quantile"`
	Value        float64  `json:"value"`
	PImprovement *float64 `json:"p_improvement"`
	PRegression  *float64 `json:"p_regression"`
	Significance string   `json:"significance"`
}

var evaluationProgressMetrics = map[string]string{
	"ttfb_p50_ms":                "p50",
	"ttfb_p95_ms":                "p95",
	"throughput_p50_bytes_per_s": "p50",
	"throughput_p95_bytes_per_s": "p95",
}

// startEvaluationProgressMetrics watches the trusted evaluator's atomically
// replaced progress document. It is deliberately internal telemetry: the
// public score API continues to reveal results only after epoch finalization.
func startEvaluationProgressMetrics(
	ctx context.Context,
	path string,
	jobId string,
	roundId string,
	replicateCount int,
) func() {
	competitionLiveEvaluationMetric.Reset()
	watchCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	lastUpdate := int64(0)
	lastError := ""
	refresh := func() {
		progress, err := readEvaluationProgress(path, jobId, roundId, replicateCount)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) && err.Error() != lastError {
				glog.Infof("[competition]live evaluation progress ignored: %s\n", err)
			}
			lastError = err.Error()
			return
		}
		lastError = ""
		if progress.UpdatedUnixMs <= lastUpdate {
			return
		}
		applyEvaluationProgress(progress)
		lastUpdate = progress.UpdatedUnixMs
	}
	refresh()
	go func() {
		defer close(done)
		ticker := time.NewTicker(evaluationProgressPollEvery)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
	return func() {
		cancel()
		<-done

		refresh()
	}
}

func readEvaluationProgress(
	path string,
	jobId string,
	roundId string,
	replicateCount int,
) (*evaluationProgress, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || maxEvaluationProgressBytes < info.Size() {
		return nil, errors.New("evaluation progress is empty, oversized, or non-regular")
	}
	decoder := json.NewDecoder(io.LimitReader(file, maxEvaluationProgressBytes+1))
	decoder.DisallowUnknownFields()
	progress := &evaluationProgress{}
	if err := decoder.Decode(progress); err != nil {
		return nil, fmt.Errorf("decode evaluation progress: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("evaluation progress has trailing content")
	}
	if err := validateEvaluationProgress(progress, jobId, roundId, replicateCount); err != nil {
		return nil, err
	}
	return progress, nil
}

func validateEvaluationProgress(
	progress *evaluationProgress,
	jobId string,
	roundId string,
	replicateCount int,
) error {
	if progress == nil || progress.Schema != 1 ||
		progress.Kind != "sim-latency-evaluation-progress" ||
		progress.JobId != jobId || progress.RoundId != roundId ||
		progress.ReplicateCount != replicateCount ||
		replicateCount < 1 || 9 < replicateCount || replicateCount%2 == 0 ||
		progress.UpdatedUnixMs <= 0 {
		return errors.New("evaluation progress identity is invalid")
	}
	validPhase := map[string]bool{
		"preparing": true, "building": true, "baseline": true,
		"candidate": true, "scoring": true, "complete": true, "failed": true,
	}
	if !validPhase[progress.Phase] || progress.BaselineCompleted < 0 ||
		replicateCount < progress.BaselineCompleted || progress.CandidateCompleted < 0 ||
		replicateCount < progress.CandidateCompleted {
		return errors.New("evaluation progress phase or counts are invalid")
	}
	seen := map[string]bool{}
	roleCounts := map[string]int{"baseline": 0, "candidate": 0}
	for _, metric := range progress.Metrics {
		quantile, ok := evaluationProgressMetrics[metric.Metric]
		if !ok || metric.Quantile != quantile ||
			(metric.Role != "baseline" && metric.Role != "candidate") ||
			metric.Replicate < 1 || replicateCount < metric.Replicate ||
			math.IsNaN(metric.Value) || math.IsInf(metric.Value, 0) || metric.Value < 0 {
			return errors.New("evaluation progress metric identity or value is invalid")
		}
		completed := progress.BaselineCompleted
		if metric.Role == "candidate" {
			completed = progress.CandidateCompleted
		}
		if completed < metric.Replicate {
			return errors.New("evaluation progress metric exceeds its completed count")
		}
		key := fmt.Sprintf("%s/%d/%s", metric.Role, metric.Replicate, metric.Metric)
		if seen[key] {
			return errors.New("evaluation progress contains a duplicate metric")
		}
		seen[key] = true
		roleCounts[metric.Role]++
		if !validProbability(metric.PImprovement) || !validProbability(metric.PRegression) {
			return errors.New("evaluation progress p-value is invalid")
		}
		if metric.Role == "baseline" {
			if metric.Significance != "baseline" || metric.PImprovement != nil || metric.PRegression != nil {
				return errors.New("baseline progress claims candidate significance")
			}
			continue
		}
		switch metric.Significance {
		case "not_testable":
			if metric.PImprovement != nil || metric.PRegression != nil {
				return errors.New("untestable progress includes a p-value")
			}
		case "not_significant":
			if metric.PImprovement == nil || metric.PRegression == nil ||
				*metric.PImprovement <= 0.05 || *metric.PRegression <= 0.05 {
				return errors.New("nonsignificant progress contradicts its p-values")
			}
		case "improved":
			if metric.PImprovement == nil || 0.05 < *metric.PImprovement {
				return errors.New("improved progress lacks statistical support")
			}
		case "regressed":
			if metric.PRegression == nil || 0.05 < *metric.PRegression {
				return errors.New("regressed progress lacks statistical support")
			}
		default:
			return errors.New("evaluation progress significance is invalid")
		}
	}
	for role, completed := range map[string]int{
		"baseline":  progress.BaselineCompleted,
		"candidate": progress.CandidateCompleted,
	} {
		if roleCounts[role] != completed*len(evaluationProgressMetrics) {
			return errors.New("evaluation progress does not contain every completed metric")
		}
	}
	return nil
}

func validProbability(value *float64) bool {
	return value == nil || !math.IsNaN(*value) && !math.IsInf(*value, 0) && 0 <= *value && *value <= 1
}

func applyEvaluationProgress(progress *evaluationProgress) {
	competitionLiveEvaluationMetric.Reset()
	for _, metric := range progress.Metrics {
		competitionLiveEvaluationMetric.WithLabelValues(
			progress.JobId,
			progress.RoundId,
			metric.Role,
			strconv.Itoa(metric.Replicate),
			metric.Metric,
			metric.Quantile,
			metric.Significance,
		).Set(metric.Value)
	}
}

const runnerHeartbeatInterval = 15 * time.Second

var (
	competitionConfigured = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "configured",
		Help: "1 when the process loaded a valid enabled competition configuration.",
	})
	competitionJobs = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "jobs",
		Help: "Durable competition jobs by state.",
	}, []string{"state"})
	competitionOldestJobAge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "oldest_job_age_seconds",
		Help: "Age in seconds of the oldest competition job in each state.",
	}, []string{"state"})
	competitionWorkerHeartbeatAge = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "worker_heartbeat_age_seconds",
		Help: "Age of the singleton worker-slot heartbeat, or -1 when absent.",
	})
	competitionRunnerHeartbeatTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "runner_heartbeat_timestamp_seconds",
		Help: "Unix timestamp of the latest heartbeat emitted by the sim-latency runner process.",
	})
	competitionSubmissionQueueSize = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "submission_queue_size",
		Help: "Number of submissions waiting in the durable FIFO queue.",
	})
	competitionCurrentEvaluationInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "current_evaluation_info",
		Help: "Identity of the submission currently being evaluated; the value is always one.",
	}, []string{"job_id", "round_id", "patch_sha256", "attempt"})
	competitionCurrentEvaluationElapsed = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "current_evaluation_elapsed_seconds",
		Help: "Elapsed wall time of the submission currently being evaluated, or zero when idle.",
	})
	competitionSignificantSubmissionFound = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "significant_submission_found",
		Help: "1 when any completed submission in the latest epoch is statistically significant.",
	})
	competitionEvaluationDurationEstimate = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "evaluation_duration_estimate_seconds",
		Help: "Estimated duration of one submission from the recent p75, falling back to the evaluation time limit.",
	})
	competitionSubmissionBacklogEstimate = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "submission_backlog_estimated_seconds",
		Help: "Estimated wall time until the running submission and durable FIFO queue are drained.",
	})
	competitionCurrentEpoch = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "current_epoch",
		Help: "Latest durable epoch number, or zero before the first epoch.",
	})
	competitionCurrentRoundStaging = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "current_round_staging",
		Help: "1 when the latest current round belongs to the pre-production staging era.",
	})
	competitionRoundPhase = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "round_phase",
		Help: "One-hot phase of the latest competition epoch.",
	}, []string{"phase"})
	competitionArtifactArchiveReady = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "artifact_archive_ready",
		Help: "1 when the retained blob backend proves versioning and object-lock readiness.",
	})
	competitionMetricRefreshErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "metric_refresh_errors_total",
		Help: "Operational metric refresh failures.",
	})
	competitionSubmissions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "submissions_total",
		Help: "Score submission requests by bounded outcome.",
	}, []string{"outcome"})
	competitionEvaluations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "evaluations_total",
		Help: "Evaluator attempts by terminal or retry outcome.",
	}, []string{"outcome"})
	competitionEvaluationSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "evaluation_seconds",
		Help:    "Wall time of one evaluator attempt.",
		Buckets: []float64{60, 300, 900, 3600, 7200, 14400, 28800, 57600},
	})
	competitionRoundEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "round_events_total",
		Help: "Epoch lifecycle events.",
	}, []string{"event"})
	competitionArtifactObjects = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "artifact_objects_total",
		Help: "Authenticated retained competition objects, excluding the enclosing manifest.",
	})
	competitionArtifactBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "artifact_bytes_total",
		Help: "Authenticated retained competition artifact bytes, excluding the enclosing manifest.",
	})
	competitionArtifactFailures = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "competition", Name: "artifact_failures_total",
		Help: "Retained artifact upload or post-upload authentication failures.",
	})
)

func init() {
	prometheus.MustRegister(
		competitionConfigured,
		competitionJobs,
		competitionOldestJobAge,
		competitionWorkerHeartbeatAge,
		competitionRunnerHeartbeatTimestamp,
		competitionSubmissionQueueSize,
		competitionCurrentEvaluationInfo,
		competitionCurrentEvaluationElapsed,
		competitionSignificantSubmissionFound,
		competitionEvaluationDurationEstimate,
		competitionSubmissionBacklogEstimate,
		competitionCurrentEpoch,
		competitionCurrentRoundStaging,
		competitionRoundPhase,
		competitionArtifactArchiveReady,
		competitionMetricRefreshErrors,
		competitionSubmissions,
		competitionEvaluations,
		competitionEvaluationSeconds,
		competitionRoundEvents,
		competitionArtifactObjects,
		competitionArtifactBytes,
		competitionArtifactFailures,
	)
}

// StartRunnerHeartbeat emits the runner-process liveness signal immediately
// and every 15 seconds until ctx is canceled. Start this only in the dedicated
// competition worker; API processes deliberately leave the signal untouched.
func StartRunnerHeartbeat(ctx context.Context) {
	recordRunnerHeartbeat(server.NowUtc())
	go func() {
		ticker := time.NewTicker(runnerHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				recordRunnerHeartbeat(now.UTC())
			}
		}
	}()
}

func recordRunnerHeartbeat(now time.Time) {
	competitionRunnerHeartbeatTimestamp.Set(float64(now.UnixNano()) / float64(time.Second))
}

// StartMetrics refreshes database-derived gauges for the existing main Grafana
// pipeline. Counters are updated synchronously at their durable boundaries.
// An unconfigured competition leaves a truthful configured=0 and no goroutine.
func StartMetrics(ctx context.Context) {
	settings, err := DefaultService().Settings()
	if err != nil {
		competitionConfigured.Set(0)
		return
	}
	competitionConfigured.Set(1)
	submissionMetricSettings := defaultCompetitionSubmissionMetricSettings()
	var submissionMetrics *competitionSubmissionMetricCollector
	if settings.AutomationPolicy.Enabled {
		submissionMetrics = newCompetitionSubmissionMetricCollector(submissionMetricSettings, fetchCompetitionSubmissionMetricSnapshot)
		if err := prometheus.Register(submissionMetrics); err != nil {
			competitionMetricRefreshErrors.Inc()
			submissionMetrics = nil
		}
	}
	refresh := func() {
		if err := refreshOperationalMetrics(ctx, settings); err != nil {
			competitionMetricRefreshErrors.Inc()
			glog.Infof("[competition]metric refresh failed: %s\n", err)
		}
		if submissionMetrics != nil {
			if err := submissionMetrics.refresh(ctx, settings); err != nil {
				competitionMetricRefreshErrors.Inc()
			}
		}
	}
	refresh()
	go func() {
		ticker := time.NewTicker(submissionMetricSettings.RefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
}

func refreshOperationalMetrics(ctx context.Context, settings *Settings) error {
	now := server.NowUtc()
	queuedCount := 0
	reviewPending := false
	currentEvaluationElapsed := 0.0
	evaluationDurationEstimate := float64(settings.EvaluationPolicy.ScoreTimeoutSeconds)
	for _, state := range []string{"queued", "running", "succeeded", "failed", "canceled"} {
		competitionJobs.WithLabelValues(state).Set(0)
		competitionOldestJobAge.WithLabelValues(state).Set(0)
	}
	competitionWorkerHeartbeatAge.Set(-1)
	competitionSubmissionQueueSize.Set(0)
	competitionCurrentEvaluationInfo.Reset()
	competitionCurrentEvaluationElapsed.Set(0)
	competitionSignificantSubmissionFound.Set(0)
	competitionEvaluationDurationEstimate.Set(evaluationDurationEstimate)
	competitionSubmissionBacklogEstimate.Set(0)
	competitionCurrentRoundStaging.Set(0)
	err := captureDatabaseError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			rows, queryErr := conn.Query(ctx, `
				SELECT job.state, count(*),
				       COALESCE(extract(epoch FROM ($2::timestamp - min(CASE WHEN job.evaluation_cycle>0 AND job.state='queued'
				         THEN job.available_at ELSE job.submitted_at END))), 0)
				FROM competition_job AS job
				JOIN competition_round AS round ON round.round_id = job.round_id
				WHERE round.competition_id = $1
				GROUP BY job.state
			`, settings.CompetitionId, now)
			server.WithPgResult(rows, queryErr, func() {
				for rows.Next() {
					var state string
					var count int
					var age float64
					server.Raise(rows.Scan(&state, &count, &age))
					competitionJobs.WithLabelValues(state).Set(float64(count))
					competitionOldestJobAge.WithLabelValues(state).Set(age)
					if state == "queued" {
						queuedCount = count
					}
				}
			})
			var heartbeat *time.Time
			server.Raise(conn.QueryRow(ctx, `
				SELECT heartbeat_at FROM competition_worker_slot WHERE slot_id = 1
			`).Scan(&heartbeat))
			if heartbeat != nil {
				competitionWorkerHeartbeatAge.Set(math.Max(0, now.Sub(*heartbeat).Seconds()))
			}
			server.Raise(conn.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM competition_round AS round
					WHERE round.competition_id = $1 AND round.canceled = false AND round.staging = false
					  AND round.epoch_number = (
					      SELECT max(latest.epoch_number)
					      FROM competition_round AS latest
					      WHERE latest.competition_id = $1 AND latest.canceled = false AND latest.staging = false
					  )
					  AND round.closes_at <= $2 AND round.finalized_at IS NULL
					  AND NOT EXISTS (
					      SELECT 1 FROM competition_job AS active
					      WHERE active.round_id = round.round_id
					        AND active.state IN ('queued', 'running')
					  )
				)
			`, settings.CompetitionId, now).Scan(&reviewPending))

			var jobId string
			var roundId string
			var patchSha256 string
			var attempt int
			var startedAt time.Time
			scanErr := conn.QueryRow(ctx, `
				SELECT job.job_id::text, job.round_id::text, job.patch_sha256,
				       job.attempt_count, COALESCE(job.cycle_started_at,job.started_at)
				FROM competition_job AS job
				JOIN competition_round AS round ON round.round_id = job.round_id
				WHERE round.competition_id = $1
				  AND job.state = 'running'
				  AND job.started_at IS NOT NULL
				ORDER BY COALESCE(job.cycle_started_at,job.started_at), job.job_id
				LIMIT 1
			`, settings.CompetitionId).Scan(
				&jobId, &roundId, &patchSha256, &attempt, &startedAt,
			)
			if scanErr == nil {
				currentEvaluationElapsed = math.Max(0, now.Sub(startedAt).Seconds())
				competitionCurrentEvaluationInfo.WithLabelValues(
					jobId, roundId, patchSha256, strconv.Itoa(attempt),
				).Set(1)
			} else if !errors.Is(scanErr, pgx.ErrNoRows) {
				server.Raise(scanErr)
			}

			var significant bool
			server.Raise(conn.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM competition_job AS job
					JOIN competition_round AS round ON round.round_id = job.round_id
					WHERE round.competition_id = $1
					  AND round.round_id = (
					      SELECT latest.round_id
					      FROM competition_round AS latest
					      WHERE latest.competition_id = $1 AND latest.canceled = false
					      ORDER BY latest.staging, latest.epoch_number DESC
					      LIMIT 1
					  )
					  AND job.state = 'succeeded'
					  AND job.score_json @> '{"significance":{"statistically_significant":true}}'::jsonb
				)
			`, settings.CompetitionId).Scan(&significant))
			if significant {
				competitionSignificantSubmissionFound.Set(1)
			}

			server.Raise(conn.QueryRow(ctx, `
				SELECT COALESCE(
					percentile_cont(0.75) WITHIN GROUP (ORDER BY recent.duration_seconds),
					$2::double precision
				)
				FROM (
					SELECT extract(epoch FROM (job.completed_at - COALESCE(job.cycle_started_at,job.started_at)))::double precision AS duration_seconds
					FROM competition_job AS job
					JOIN competition_round AS round ON round.round_id = job.round_id
					WHERE round.competition_id = $1
					  AND job.state = 'succeeded'
					  AND job.started_at IS NOT NULL
					  AND job.completed_at >= COALESCE(job.cycle_started_at,job.started_at)
					ORDER BY job.completed_at DESC
					LIMIT 20
				) AS recent
			`, settings.CompetitionId, evaluationDurationEstimate).Scan(&evaluationDurationEstimate))
		})
	})
	if err != nil {
		return err
	}
	competitionSubmissionQueueSize.Set(float64(queuedCount))
	competitionCurrentEvaluationElapsed.Set(currentEvaluationElapsed)
	competitionEvaluationDurationEstimate.Set(evaluationDurationEstimate)
	backlogEstimate := float64(queuedCount) * evaluationDurationEstimate
	if 0 < currentEvaluationElapsed {
		backlogEstimate += math.Max(0, evaluationDurationEstimate-currentEvaluationElapsed)
	}
	competitionSubmissionBacklogEstimate.Set(backlogEstimate)
	for _, phase := range []string{"none", "scheduled", "open", "grading", "review", "finalized", "canceled"} {
		competitionRoundPhase.WithLabelValues(phase).Set(0)
	}
	round, err := (PostgresStore{}).CurrentRound(ctx, settings)
	if err != nil {
		return err
	}
	if round == nil {
		round, err = (PostgresStore{}).CurrentStagingRound(ctx, settings)
		if err != nil {
			return err
		}
	}
	if round == nil {
		competitionCurrentEpoch.Set(0)
		competitionCurrentRoundStaging.Set(0)
		competitionRoundPhase.WithLabelValues("none").Set(1)
	} else {
		competitionCurrentEpoch.Set(float64(round.Epoch))
		if round.Staging {
			competitionCurrentRoundStaging.Set(1)
		} else {
			competitionCurrentRoundStaging.Set(0)
		}
		phase := round.Status
		if phase == "grading" && reviewPending {
			phase = "review"
		}
		competitionRoundPhase.WithLabelValues(phase).Set(1)
	}
	archiveReady := settings.artifactArchive != nil && settings.artifactArchive.Check(ctx) == nil
	if archiveReady {
		competitionArtifactArchiveReady.Set(1)
	} else {
		competitionArtifactArchiveReady.Set(0)
	}
	if err := refreshCompetitionDistributedMetrics(ctx, settings, now); err != nil {
		return err
	}
	return refreshAutomationOperationalMetrics(ctx, settings, now)
}

var (
	hunkHeaderPattern = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@(?: .*)?$`)
	indexLinePattern  = regexp.MustCompile(`^index ([0-9a-f]{7,64})\.\.([0-9a-f]{7,64})(?: (100644|100755))?$`)
)

const protectedSimulatorTreePattern = "connect/sim-latency/**"

var hardForbiddenPatchPaths = []string{
	".git/**",
	".github/**",
	"**/go.mod",
	"**/go.sum",
	"go.mod",
	"go.sum",
	"vendor/**",
	"api/**",
	"cli/**",
	"competition/**",
	"config/**",
	"vault/**",
	"site/**",
	"db_migrations.go",
	"db_migrations_*.go",
	protectedSimulatorTreePattern,
	"stats/**",
}

// Exact authenticated bytes and paths; additions are parsed once so consumers
// cannot infer absent base files from failed Git reads or a second diff parser.
type CanonicalPatch struct {
	Bytes          []byte
	Sha256         string
	Paths          []string
	AddedPaths     []string
	FileOperations map[string]CompetitionPatchFileOperation
}

// Validates canonical text without rewriting its receipt-bound bytes. Explicit
// mono-root mode additionally permits regular text/empty creation and deletion.
func ValidateAndCanonicalizePatch(raw string, policy PatchPolicy) (*CanonicalPatch, *CompetitionError) {
	if policy.PathBase != "" && policy.PathBase != competitionMonoRootPathBase {
		return nil, submissionError("unsupported_patch_policy", "patch path base is not supported")
	}
	bytes := []byte(raw)
	if len(bytes) == 0 {
		return nil, submissionError("empty_patch", "patch must not be empty")
	}
	if policy.MaxPatchBytes < len(bytes) {
		return nil, submissionError("patch_too_large", fmt.Sprintf("patch exceeds %d bytes", policy.MaxPatchBytes))
	}
	if !utf8.Valid(bytes) || strings.IndexByte(raw, 0) >= 0 {
		return nil, submissionError("invalid_patch_encoding", "patch must be valid UTF-8 text without NUL bytes")
	}
	if strings.Contains(raw, "\r") {
		return nil, submissionError("noncanonical_patch", "patch must use LF line endings")
	}
	if !strings.HasSuffix(raw, "\n") {
		return nil, submissionError("noncanonical_patch", "patch must end with exactly one LF")
	}
	if strings.HasSuffix(raw, "\n\n") {
		return nil, submissionError("noncanonical_patch", "patch must not contain extra trailing blank lines")
	}
	for _, r := range raw {
		if r < 0x20 && r != '\n' && r != '\t' {
			return nil, submissionError("invalid_patch_encoding", "patch contains a disallowed control character")
		}
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "diff --git ") {
		return nil, submissionError("invalid_patch_structure", "patch must start with a diff --git header")
	}
	paths := []string{}
	addedPaths := []string{}
	fileOperations := map[string]CompetitionPatchFileOperation{}
	seen := map[string]bool{}
	currentPath := ""
	const (
		modifyFile = "modify"
		createFile = "create"
		deleteFile = "delete"
	)
	fileOperation := modifyFile
	fileMode, indexMode := "", ""
	indexSeen, emptyFileIndex := false, false
	oldHeaderSeen, newHeaderSeen, hunkSeen := false, false, false
	oldRemaining, newRemaining := 0, 0
	lastHunkContent := false
	finishSection := func() *CompetitionError {
		// Standard Git empty-file operations contain only mode and index metadata.
		emptyOperation := fileOperation != modifyFile && emptyFileIndex && !oldHeaderSeen && !newHeaderSeen && !hunkSeen
		if currentPath != "" && (!oldHeaderSeen || !newHeaderSeen || !hunkSeen) && !emptyOperation {
			return submissionError("invalid_patch_structure", fmt.Sprintf("path %q is missing canonical file headers or a hunk", currentPath))
		}
		if hunkSeen && (oldRemaining != 0 || newRemaining != 0) {
			return submissionError("invalid_patch_structure", fmt.Sprintf("path %q has a hunk whose declared line counts do not match its body", currentPath))
		}
		if currentPath != "" && fileOperation == createFile {
			addedPaths = append(addedPaths, currentPath)
		}
		if currentPath != "" {
			mode := fileMode
			if fileOperation == modifyFile {
				mode = indexMode
			}
			fileOperations[currentPath] = CompetitionPatchFileOperation{Operation: fileOperation, Mode: mode}
		}
		return nil
	}
	for i, line := range lines {
		lower := strings.ToLower(line)
		switch {
		case strings.HasPrefix(line, "diff --git "):
			if sectionErr := finishSection(); sectionErr != nil {
				return nil, sectionErr
			}
			filePath, err := parseDiffHeader(line)
			if err != nil {
				return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: %s", i+1, err))
			}
			if seen[filePath] {
				return nil, submissionError("duplicate_patch_path", fmt.Sprintf("path %q appears more than once", filePath))
			}
			if !pathAllowed(filePath, policy) {
				return nil, submissionError("path_not_allowed", fmt.Sprintf("path %q is outside the editable surface", filePath))
			}
			seen[filePath] = true
			paths = append(paths, filePath)
			currentPath = filePath
			fileOperation = modifyFile
			fileMode, indexMode = "", ""
			indexSeen, emptyFileIndex = false, false
			oldHeaderSeen, newHeaderSeen, hunkSeen = false, false, false
		case strings.HasPrefix(line, "diff "):
			return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: only diff --git file headers are accepted", i+1))
		case !hunkSeen && strings.HasPrefix(line, "--- "):
			expected := "--- a/" + currentPath
			if fileOperation == createFile {
				expected = "--- /dev/null"
			}
			if currentPath == "" || oldHeaderSeen || line != expected {
				return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: old-file header does not match diff path", i+1))
			}
			oldHeaderSeen = true
		case !hunkSeen && strings.HasPrefix(line, "+++ "):
			expected := "+++ b/" + currentPath
			if fileOperation == deleteFile {
				expected = "+++ /dev/null"
			}
			if currentPath == "" || !oldHeaderSeen || newHeaderSeen || line != expected {
				return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: new-file header does not match diff path", i+1))
			}
			newHeaderSeen = true
		case strings.HasPrefix(line, "@@ "):
			if currentPath == "" || !oldHeaderSeen || !newHeaderSeen {
				return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: hunk appears before canonical file headers", i+1))
			}
			if hunkSeen && (oldRemaining != 0 || newRemaining != 0) {
				return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: previous hunk line counts do not match its body", i+1))
			}
			var err error
			oldRemaining, newRemaining, err = parseHunkHeader(line)
			if err != nil {
				return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: %s", i+1, err))
			}
			if fileOperation != modifyFile {
				coordinates := hunkHeaderPattern.FindStringSubmatch(line)
				if hunkSeen || emptyFileIndex ||
					fileOperation == createFile && (oldRemaining != 0 || newRemaining <= 0 || coordinates[1] != "0" || coordinates[3] != "1") ||
					fileOperation == deleteFile && (newRemaining != 0 || oldRemaining <= 0 || coordinates[1] != "1" || coordinates[3] != "0") {
					return nil, submissionError("invalid_patch_structure", "new/deleted text files require one complete hunk with canonical zero-side coordinates")
				}
			}
			hunkSeen = true
			lastHunkContent = false
		case strings.HasPrefix(line, "@@@"):
			return nil, submissionError("invalid_patch_structure", "combined diffs are not accepted")
		case !hunkSeen && strings.HasPrefix(line, "index "):
			index := indexLinePattern.FindStringSubmatch(line)
			if currentPath == "" || index == nil || policy.PathBase == "" && index[3] == "100755" {
				return nil, submissionError("unsupported_patch_operation", "only regular source-file indexes are accepted")
			}
			indexMode = index[3]
			if policy.PathBase == competitionMonoRootPathBase {
				if indexSeen || oldHeaderSeen || newHeaderSeen {
					return nil, submissionError("unsupported_patch_operation", "duplicate or misplaced file indexes are not accepted")
				}
				if fileOperation != modifyFile {
					if indexMode != "" && indexMode != fileMode {
						return nil, submissionError("unsupported_patch_operation", "file index mode contradicts its declared creation/deletion mode")
					}
					absent, present := index[1], index[2]
					if fileOperation == deleteFile {
						absent, present = present, absent
					}
					if len(absent) != len(present) || 40 < len(present) || strings.Trim(absent, "0") != "" || strings.Trim(present, "0") == "" {
						return nil, submissionError("unsupported_patch_operation", "new/deleted file indexes must identify exactly one absent SHA-1 blob")
					}
					const emptyBlobSha1 = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
					emptyFileIndex = strings.HasPrefix(emptyBlobSha1, present)
				}
			}
			indexSeen = true
		case !hunkSeen && strings.HasPrefix(line, "Binary files "), line == "GIT binary patch":
			return nil, submissionError("binary_patch", "binary patches are not accepted")
		case !hunkSeen && (strings.HasPrefix(line, "new file mode ") || strings.HasPrefix(line, "deleted file mode ")):
			if policy.PathBase != competitionMonoRootPathBase {
				return nil, submissionError("unsupported_patch_operation", "new/deleted files, renames, copies, and mode changes are not accepted")
			}
			if currentPath == "" || fileOperation != modifyFile || indexSeen || oldHeaderSeen || newHeaderSeen ||
				line != "new file mode 100644" && line != "deleted file mode 100644" && line != "new file mode 100755" && line != "deleted file mode 100755" {
				return nil, submissionError("unsupported_patch_operation", "new/deleted files require one canonical regular mode before file headers")
			}
			fileMode = strings.TrimPrefix(strings.TrimPrefix(line, "new file mode "), "deleted file mode ")
			if strings.HasPrefix(line, "new file mode ") {
				fileOperation = createFile
			} else {
				fileOperation = deleteFile
			}
		case !hunkSeen && (strings.HasPrefix(line, "old mode ") || strings.HasPrefix(line, "new mode ") ||
			strings.HasPrefix(line, "rename from ") || strings.HasPrefix(line, "rename to ") ||
			strings.HasPrefix(line, "copy from ") || strings.HasPrefix(line, "copy to ") ||
			strings.HasPrefix(line, "similarity index ") || strings.HasPrefix(line, "dissimilarity index ")):
			return nil, submissionError("unsupported_patch_operation", "renames, copies, and mode changes are not accepted")
		case strings.Contains(lower, "subproject commit"):
			return nil, submissionError("submodule_patch", "submodule changes are not accepted")
		case policy.PathBase == "" && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")) &&
			(strings.HasPrefix(strings.TrimSpace(line[1:]), "//go:build") || strings.HasPrefix(strings.TrimSpace(line[1:]), "// +build")):
			return nil, submissionError("build_tag_patch", "build constraint changes are not accepted")
		case hunkSeen:
			switch {
			case strings.HasPrefix(line, " "):
				oldRemaining--
				newRemaining--
				lastHunkContent = true
			case strings.HasPrefix(line, "+"):
				newRemaining--
				lastHunkContent = true
			case strings.HasPrefix(line, "-"):
				oldRemaining--
				lastHunkContent = true
			case line == `\ No newline at end of file` && lastHunkContent:
				lastHunkContent = false
			default:
				return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: invalid unified-diff hunk line", i+1))
			}
			if oldRemaining < 0 || newRemaining < 0 {
				return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: hunk body exceeds its declared line counts", i+1))
			}
		default:
			return nil, submissionError("invalid_patch_structure", fmt.Sprintf("line %d: unexpected file metadata", i+1))
		}
	}
	if sectionErr := finishSection(); sectionErr != nil {
		return nil, sectionErr
	}
	if len(paths) == 0 {
		return nil, submissionError("invalid_patch_structure", "patch contains no diff --git file header")
	}
	if !sort.StringsAreSorted(paths) {
		return nil, submissionError("noncanonical_patch", "file sections must be sorted by path")
	}
	hash := sha256.Sum256(bytes)
	return &CanonicalPatch{Bytes: bytes, Sha256: hex.EncodeToString(hash[:]), Paths: paths, AddedPaths: addedPaths, FileOperations: fileOperations}, nil
}

func parseHunkHeader(line string) (int, int, error) {
	match := hunkHeaderPattern.FindStringSubmatch(line)
	if match == nil {
		return 0, 0, fmt.Errorf("malformed hunk header")
	}
	count := func(value string) (int, error) {
		if value == "" {
			return 1, nil
		}
		return strconv.Atoi(value)
	}
	oldCount, err := count(match[2])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid old-file hunk count")
	}
	newCount, err := count(match[4])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid new-file hunk count")
	}
	return oldCount, newCount, nil
}

func parseDiffHeader(line string) (string, error) {
	fields := strings.Fields(line)
	if len(fields) != 4 || fields[0] != "diff" || fields[1] != "--git" {
		return "", fmt.Errorf("malformed diff header")
	}
	if strings.ContainsAny(fields[2]+fields[3], `"'\\`) || !strings.HasPrefix(fields[2], "a/") || !strings.HasPrefix(fields[3], "b/") {
		return "", fmt.Errorf("quoted, escaped, or non-canonical paths are not accepted")
	}
	a, b := strings.TrimPrefix(fields[2], "a/"), strings.TrimPrefix(fields[3], "b/")
	if a != b {
		return "", fmt.Errorf("rename-like diff header is not accepted")
	}
	if err := validateRepositoryPath(a); err != nil {
		return "", err
	}
	return a, nil
}

func validateRepositoryPath(value string) error {
	if value == "" || strings.HasPrefix(value, "/") || strings.Contains(value, "\\") || strings.Contains(value, "//") {
		return fmt.Errorf("unsafe repository path")
	}
	clean := path.Clean(value)
	if clean != value || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("path traversal is not accepted")
	}
	for _, segment := range strings.Split(clean, "/") {
		if segment == ".git" || segment == ".." || segment == "." {
			return fmt.Errorf("repository metadata path is not accepted")
		}
	}
	return nil
}

func pathAllowed(value string, policy PatchPolicy) bool {
	if competitionWorkCoveragePathProtected(value, policy) {
		return false
	}
	if policy.PathBase == competitionMonoRootPathBase {
		if _, _, err := competitionRepositoryPath(value); err != nil || matchAny(policy.ForbiddenPaths, value) {
			return false
		}
		return matchAny(policy.AllowedPaths, value)
	}
	if policy.PathBase != "" {
		return false
	}
	forbidden := append(append([]string{}, hardForbiddenPatchPaths...), policy.ForbiddenPaths...)
	if matchAny(forbidden, value) {
		return false
	}
	return matchAny(policy.AllowedPaths, value)
}

func matchAny(patterns []string, value string) bool {
	for _, pattern := range patterns {

		if strings.HasSuffix(pattern, "/**") {
			prefix := strings.TrimSuffix(pattern, "**")
			if strings.HasPrefix(value, prefix) {
				return true
			}
		}
		if matched, _ := filepath.Match(pattern, value); matched {
			return true
		}
	}
	return false
}

func submissionError(code, message string) *CompetitionError {
	return &CompetitionError{Kind: "submission", Code: code, Message: message, Retriable: false}
}

// Epoch admission is start-inclusive and end-exclusive. Keep this predicate
// shared by API admission and durable queue defenses so boundary behavior
// cannot drift between them.
func submissionWithinEpoch(round *roundRecord, submittedAt time.Time) bool {
	return round != nil && round.AdmissionClosedAt == nil &&
		!submittedAt.Before(round.OpensAt) && submittedAt.Before(round.ClosesAt)
}

// PostgreSQL remains the authority for job state, FIFO order, leases, and
// finalization. This Redis list is a rebuildable dispatch index: losing it can
// add at most one worker poll interval because Claim always falls back to the
// authoritative ordered SQL query.
func competitionFifoKeys(settings *Settings) (string, string) {
	digest := sha256.Sum256([]byte(settings.CompetitionId))
	prefix := "competition:{" + hex.EncodeToString(digest[:]) + "}:fifo:v1"
	return prefix + ":list", prefix + ":members"
}

// Adds a queued job at most once. The set is only an O(1) deduplication sidecar;
// the list is the FIFO. Both keys share one Redis Cluster hash slot and mutate
// in one script. A stale or missing index remains recoverable from PostgreSQL.
func enqueueCompetitionJob(ctx context.Context, settings *Settings, jobId server.Id) error {
	const enqueueScript = `
if redis.call('SADD', KEYS[2], ARGV[1]) == 1 then
  redis.call('RPUSH', KEYS[1], ARGV[1])
  return 1
end
return 0
`
	listKey, memberKey := competitionFifoKeys(settings)
	return captureRedisError(func() {
		server.Redis(ctx, func(client server.RedisClient) {
			server.Raise(client.Eval(
				ctx,
				enqueueScript,
				[]string{listKey, memberKey},
				jobId.String(),
			).Err())
		})
	})
}

func dequeueCompetitionJob(ctx context.Context, settings *Settings) (*server.Id, error) {
	const dequeueScript = `
local value = redis.call('LPOP', KEYS[1])
if value then
  redis.call('SREM', KEYS[2], value)
end
return value
`
	listKey, memberKey := competitionFifoKeys(settings)
	var encoded string
	err := captureRedisError(func() {
		server.RedisDoOnce(ctx, func(client server.RedisClient) {
			value, popErr := client.Eval(ctx, dequeueScript, []string{listKey, memberKey}).Text()
			if errors.Is(popErr, server.RedisNil) {
				return
			}
			server.Raise(popErr)
			encoded = value
		})
	})
	if err != nil || encoded == "" {
		return nil, err
	}
	jobId, err := server.ParseId(encoded)
	if err != nil {

		return nil, nil
	}
	return &jobId, nil
}

func removeCompetitionJobSignal(ctx context.Context, settings *Settings, jobId server.Id) error {
	const removeScript = `
redis.call('LREM', KEYS[1], 0, ARGV[1])
redis.call('SREM', KEYS[2], ARGV[1])
return 1
`
	listKey, memberKey := competitionFifoKeys(settings)
	return captureRedisError(func() {
		server.Redis(ctx, func(client server.RedisClient) {
			server.Raise(client.Eval(
				ctx,
				removeScript,
				[]string{listKey, memberKey},
				jobId.String(),
			).Err())
		})
	})
}

func checkCompetitionFifo(ctx context.Context, settings *Settings) error {
	listKey, _ := competitionFifoKeys(settings)
	return captureRedisError(func() {
		server.Redis(ctx, func(client server.RedisClient) {
			server.Raise(client.LLen(ctx, listKey).Err())
		})
	})
}

func captureRedisError(run func()) error {
	if recovered := server.HandleError(run); recovered != nil {
		if err, ok := recovered.(error); ok {
			return err
		}
		return fmt.Errorf("%v", recovered)
	}
	return nil
}

type Service struct {
	settings                        *Settings
	settingsErr                     error
	store                           Store
	apiImageDigest                  string
	apiImageIdentityErr             error
	intakeAuthority                 competitionIntakeAuthority
	calibrationMaintenanceAuthority competitionCalibrationMaintenanceAuthority
}

func NewService(settings *Settings, store Store) *Service {
	apiImageDigest, apiImageIdentityErr := runtimeImageDigest()
	return newServiceWithImageDigest(settings, store, apiImageDigest, apiImageIdentityErr)
}

func newServiceWithImageDigest(settings *Settings, store Store, apiImageDigest string, identityErr error) *Service {
	service := &Service{
		settings: settings, store: store, apiImageDigest: apiImageDigest,
		apiImageIdentityErr:             identityErr,
		intakeAuthority:                 approvedCompetitionIntakeAuthority(),
		calibrationMaintenanceAuthority: approvedCompetitionCalibrationMaintenanceAuthority(),
	}
	if settings == nil {
		service.settingsErr = errors.New("competition settings unavailable")
	} else if err := settings.Validate(); err != nil {
		service.settingsErr = err
	}
	if store == nil {
		service.settingsErr = errors.New("competition store unavailable")
	}
	return service
}

var defaultService = sync.OnceValue(func() *Service {
	settings, err := LoadSettings()
	if err != nil {
		return &Service{settingsErr: err, store: PostgresStore{}}
	}
	return NewService(settings, PostgresStore{})
})

func DefaultService() *Service { return defaultService() }

func (self *Service) Settings() (*Settings, error) {
	if self == nil || self.settingsErr != nil {
		if self == nil {
			return nil, errors.New("competition service unavailable")
		}
		return nil, self.settingsErr
	}
	return self.settings, nil
}

func (self *Service) Health() HealthResult {
	version, err := server.Version()
	if err != nil {
		version = "unknown"
	}
	return HealthResult{Status: "alive", Version: version, Time: server.NowUtc()}
}

func (self *Service) Ready(ctx context.Context) (ReadinessResult, *CompetitionError) {
	result := ReadinessResult{Ready: false, Checks: map[string]bool{}, CheckedAt: server.NowUtc()}
	settings, err := self.Settings()
	if err != nil {
		result.Checks["configuration"] = false
		evalError := infrastructureError("configuration_unavailable", "competition configuration is not ready")
		evalError.Readiness = &result
		return result, evalError
	}
	round, err := competitionConfiguredCurrentRound(ctx, settings, self.store)
	if err != nil {
		result.Checks["database"] = false
		evalError := infrastructureError("readiness_failed", "competition round identity is unavailable")
		evalError.Readiness = &result
		return result, evalError
	}
	if round == nil && settings.AutomationPolicy.Enabled && settings.AutomationPolicy.RequiredApiCapability == model.CompetitionRuntimeBlobCapability {
		result.Checks["frozen_source_activation"] = false
		evalError := infrastructureError("source_not_ready", "no activated runtime source round is installed")
		evalError.Readiness = &result
		return result, evalError
	}
	if competitionRoundUsesV2(round) {
		settings, err = settingsForCompetitionApiRound(ctx, settings, self.store, round)
		if err != nil {
			result.Checks["frozen_source_activation"] = false
			evalError := infrastructureError("source_not_ready", "the current round's approved source and frozen policy do not match runtime readiness")
			evalError.Readiness = &result
			return result, evalError
		}
	}
	checks, err := self.readinessChecks(ctx, settings)
	result.Checks = checks
	if err != nil {
		glog.Infof("[competition]readiness checks failed: %s\n", competitionLogError(err))
		result.Checks["database"] = false
		evalError := infrastructureError("readiness_failed", "competition dependencies did not pass readiness")
		evalError.Readiness = &result
		return result, evalError
	}
	result.Ready = allChecks(checks)
	result.RuntimeStatus, err = self.competitionRuntimeStatus(ctx, settings, round, checks)
	if err != nil {
		glog.Infof("[competition]readiness hold status unavailable: %s\n", competitionLogError(err))
		result.Ready = false
		result.Checks["automation_hold_status"] = false
		evalError := infrastructureError("readiness_failed", "competition hold status is unavailable")
		evalError.Readiness = &result
		return result, evalError
	}
	if result.RuntimeStatus != nil {
		// Intake-only discovery can remain available while the evaluator is
		// offline; this readiness result must still expose that real failure.
		result.Ready = result.RuntimeStatus.IntakeReady && allChecks(checks)
	}
	if !result.Ready {
		evalError := infrastructureError("not_ready", "competition evaluator is not ready")
		evalError.Readiness = &result
		return result, evalError
	}
	return result, nil
}

func (self *Service) readinessChecks(ctx context.Context, settings *Settings) (map[string]bool, error) {
	checks, err := self.store.Readiness(ctx, settings)
	if checks == nil {
		checks = map[string]bool{}
	}
	checks["api_image_identity"] = self.apiImageIdentityErr == nil && imageDigestPattern.MatchString(self.apiImageDigest)
	if err != nil {
		return checks, err
	}
	checks["artifact_archive"] = settings.artifactArchive != nil && settings.artifactArchive.Check(ctx) == nil
	return checks, nil
}

func allChecks(checks map[string]bool) bool {
	if len(checks) == 0 {
		return false
	}
	for _, passed := range checks {
		if !passed {
			return false
		}
	}
	return true
}

func secureEvaluatorChecksPass(checks map[string]bool) bool {
	return allChecks(checks)
}

func roundGenerationChecksPass(checks map[string]bool) bool {
	if len(checks) == 0 {
		return false
	}
	for name, passed := range checks {
		if name != "host_rebaseline" && !passed {
			return false
		}
	}
	return true
}

func (self *Service) requireSecureEvaluator(ctx context.Context, settings *Settings) *CompetitionError {
	checks, err := self.readinessChecks(ctx, settings)
	if err != nil || !secureEvaluatorChecksPass(checks) {
		return infrastructureError("not_ready", "competition evaluator containment is not ready")
	}
	return nil
}

func (self *Service) requireRoundGenerationInfrastructure(ctx context.Context, settings *Settings) *CompetitionError {
	checks, err := self.readinessChecks(ctx, settings)
	if err != nil || !roundGenerationChecksPass(checks) {
		evalError := infrastructureError("not_ready", "competition evaluator infrastructure is not ready for round generation")
		evalError.Readiness = &ReadinessResult{
			Ready: false, Checks: checks, CheckedAt: server.NowUtc(),
		}
		return evalError
	}
	return nil
}

func (self *Service) requireStagingRoundInfrastructure(ctx context.Context, settings *Settings) *CompetitionError {
	checks, err := self.readinessChecks(ctx, settings)
	if err != nil {
		evalError := infrastructureError("not_ready", "competition staging infrastructure is not ready")
		evalError.Readiness = &ReadinessResult{
			Ready: false, Checks: checks, CheckedAt: server.NowUtc(),
		}
		return evalError
	}
	for _, name := range []string{
		"configuration",
		"frozen_policy",
		"retention_window",
		"database",
		"artifact_archive",
		"api_image_identity",
	} {
		if !checks[name] {
			evalError := infrastructureError("not_ready", "competition staging infrastructure is not ready")
			evalError.Readiness = &ReadinessResult{
				Ready: false, Checks: checks, CheckedAt: server.NowUtc(),
			}
			return evalError
		}
	}
	return nil
}

func (self *Service) Info(ctx context.Context) (*InfoResult, *CompetitionError) {
	settings, err := self.Settings()
	if err != nil {
		return nil, infrastructureError("configuration_unavailable", "competition configuration is not ready")
	}
	if err := requireConfiguredCompetitionApiRuntime(ctx, settings, self.store); err != nil {
		return nil, infrastructureError("source_not_ready", "the exact runtime source envelope is unavailable")
	}
	result := settings.PublicInfo()
	applyRuntimeStatus := func(round *roundRecord) *CompetitionError {
		if !settings.AutomationPolicy.Enabled {
			return nil
		}
		effective := settings
		if competitionRoundUsesV2(round) {
			var sourceErr error
			effective, sourceErr = settingsForCompetitionApiRound(ctx, settings, self.store, round)
			if sourceErr != nil {
				return infrastructureError("source_not_ready", "the exact frozen round source is unavailable")
			}
		}
		checks, checkErr := self.readinessChecks(ctx, effective)
		if checkErr != nil {
			glog.Infof("[competition]intake readiness checks failed: %s\n", competitionLogError(checkErr))
			return infrastructureError("readiness_failed", "competition intake status is unavailable")
		}
		result.RuntimeStatus, err = self.competitionRuntimeStatus(ctx, effective, round, checks)
		if err != nil {
			glog.Infof("[competition]intake hold status unavailable: %s\n", competitionLogError(err))
			return infrastructureError("readiness_failed", "competition hold status is unavailable")
		}
		return nil
	}
	if settings.AutomationPolicy.Enabled && settings.AutomationPolicy.Staging {
		round, loadErr := competitionConfiguredCurrentRound(ctx, settings, self.store)
		if loadErr != nil {
			return nil, infrastructureError("storage_unavailable", "the configured automated staging season is unavailable")
		}
		if round != nil {
			view, revealErr := self.roundViewContext(ctx, round)
			if revealErr != nil {
				return nil, revealErr
			}
			result.StagingRound = view
			if err := applyFrozenRoundPublicPolicy(&result, round); err != nil {
				return nil, infrastructureError("round_policy_mismatch", "staging round policy could not be authenticated")
			}
		}
		if evalError := applyRuntimeStatus(round); evalError != nil {
			return nil, evalError
		}
		return &result, nil
	}
	round, err := self.store.CurrentRound(ctx, settings)
	if err != nil {
		return nil, infrastructureError("storage_unavailable", "competition round storage is unavailable")
	}
	if round != nil {
		view, revealErr := self.roundViewContext(ctx, round)
		if revealErr != nil {
			return nil, revealErr
		}
		result.ActiveRound = view
		if err := applyFrozenRoundPublicPolicy(&result, round); err != nil {
			return nil, infrastructureError("round_policy_mismatch", "active round policy could not be authenticated")
		}
	}
	stagingRound, err := self.store.CurrentStagingRound(ctx, settings)
	if err != nil {
		return nil, infrastructureError("storage_unavailable", "competition staging-round storage is unavailable")
	}
	if stagingRound != nil {
		view, revealErr := self.roundViewContext(ctx, stagingRound)
		if revealErr != nil {
			return nil, revealErr
		}
		result.StagingRound = view
		if round == nil {
			if err := applyFrozenRoundPublicPolicy(&result, stagingRound); err != nil {
				return nil, infrastructureError("round_policy_mismatch", "staging round policy could not be authenticated")
			}
		}
	}
	statusRound := round
	if statusRound == nil {
		statusRound = stagingRound
	}
	if evalError := applyRuntimeStatus(statusRound); evalError != nil {
		return nil, evalError
	}
	return &result, nil
}

func applyFrozenRoundPublicPolicy(result *InfoResult, round *roundRecord) error {
	policy, err := decodeRoundPolicySnapshot(round.PolicyJson)
	if err != nil || policy.CompetitionId != result.CompetitionId {
		return errors.New("round policy identity is invalid")
	}
	result.BaseSha = policy.BaseSha
	result.ScoreSchema, result.ScorerVersion = policy.ScoreSchema, policy.ScorerVersion
	result.EvaluatorImageDigest = policy.EvaluatorImageDigest
	result.PatchPolicy = policy.PatchPolicy
	result.EvaluationPolicy = policy.EvaluationPolicy.Clone()
	result.SeasonPolicy = policy.SeasonPolicy
	result.AutomationPolicy = nil
	if policy.AutomationPolicy != nil && policy.AutomationPolicy.Enabled {
		copied := *policy.AutomationPolicy
		result.AutomationPolicy = &copied
	}
	applyCompetitionDecisionDiscovery(result, round)
	return nil
}

// Creates the next fee-free evaluated round before production begins. A
// non-finalized predecessor is preserved unless the operator explicitly asks
// to replace it.
func (self *Service) GenerateStagingRound(
	ctx context.Context,
	args GenerateStagingRoundArgs,
) (*RoundResult, *CompetitionError) {
	settings, err := self.Settings()
	if err != nil {
		return nil, infrastructureError("configuration_unavailable", "competition configuration is not ready")
	}
	now := server.NowUtc()
	if !now.Before(settings.SeasonEndsAt) {
		return nil, submissionError("season_complete", "the configured competition season has ended")
	}
	roundArgs, evalError := normalizeStagingRoundArgs(settings, args, now)
	if evalError != nil {
		return nil, evalError
	}
	productionRound, err := self.store.CurrentRound(ctx, settings)
	if err != nil {
		return nil, infrastructureError("storage_unavailable", "competition round storage is unavailable")
	}
	if productionRound != nil {
		return nil, &CompetitionError{Kind: "submission", Code: "season_started", Message: "a staging round cannot be created after epoch one is committed", Retriable: false}
	}
	stagingRound, err := self.store.CurrentStagingRound(ctx, settings)
	if err != nil {
		return nil, infrastructureError("storage_unavailable", "competition staging-round storage is unavailable")
	}
	if stagingRound != nil && stagingRound.FinalizedAt == nil && !args.ReplaceCurrent {
		return nil, &CompetitionError{Kind: "submission", Code: "staging_round_open", Message: "the current staging round must finalize or be explicitly replaced", Retriable: false}
	}
	if readyErr := self.requireStagingRoundInfrastructure(ctx, settings); readyErr != nil {
		return nil, readyErr
	}
	round, err := self.store.CreateStagingRound(ctx, settings, roundArgs, args.ReplaceCurrent)
	if errors.Is(err, ErrConflict) {
		return nil, &CompetitionError{Kind: "submission", Code: "staging_round_open", Message: "the current staging round must finalize or be explicitly replaced", Retriable: false}
	}
	if errors.Is(err, ErrEvaluationRunning) {
		return nil, &CompetitionError{Kind: "submission", Code: "staging_evaluation_running", Message: "the current staging evaluation must finish before replacement", Retriable: false}
	}
	if errors.Is(err, ErrSeasonStarted) {
		return nil, &CompetitionError{Kind: "submission", Code: "season_started", Message: "a staging round cannot be created after epoch one is committed", Retriable: false}
	}
	if errors.Is(err, ErrSeasonComplete) {
		return nil, &CompetitionError{Kind: "submission", Code: "season_complete", Message: "the configured competition season has ended", Retriable: false}
	}
	if err != nil {
		return nil, infrastructureError("staging_round_create_failed", "staging round could not be committed")
	}
	return &round.RoundResult, nil
}

// CloseStagingRound atomically closes staging admission while preserving its
// FIFO. It is idempotent once a round is grading or finalized.
func (self *Service) CloseStagingRound(ctx context.Context) (*RoundResult, *CompetitionError) {
	settings, err := self.Settings()
	if err != nil {
		return nil, infrastructureError("configuration_unavailable", "competition configuration is not ready")
	}
	round, err := self.store.CloseStagingRound(ctx, settings)
	if errors.Is(err, ErrNotFound) {
		return nil, submissionError("staging_round_not_found", "there is no current staging round")
	}
	if errors.Is(err, ErrRoundNotOpen) {
		return nil, submissionError("staging_round_not_open", "the current staging round has not opened")
	}
	if err != nil {
		return nil, infrastructureError("staging_round_close_failed", "staging admission could not be closed")
	}
	return &round.RoundResult, nil
}

// Applies the staging-era timing policy without weakening the frozen
// seven-day production cadence. Caller-selected staging windows are bounded so
// a forgotten test round cannot outlive one production admission window.
func normalizeStagingRoundArgs(
	settings *Settings,
	args GenerateStagingRoundArgs,
	now time.Time,
) (GenerateRoundArgs, *CompetitionError) {
	now = now.UTC()
	allTimesOmitted := args.OpensAt.IsZero() && args.ClosesAt.IsZero() && args.RevealAt.IsZero()
	if allTimesOmitted {
		closesAt := now.Add(defaultStagingRoundWindow)
		if settings.SeasonEndsAt.Before(closesAt) {
			closesAt = settings.SeasonEndsAt
		}
		if closesAt.Sub(now) < minimumStagingRoundWindow {
			return GenerateRoundArgs{}, submissionError("season_complete", "the configured competition season has no staging window remaining")
		}
		return GenerateRoundArgs{OpensAt: now, ClosesAt: closesAt, RevealAt: closesAt}, nil
	}
	if args.OpensAt.IsZero() || args.ClosesAt.IsZero() || args.RevealAt.IsZero() {
		return GenerateRoundArgs{}, submissionError("invalid_staging_round_times", "staging round timestamps must be supplied together")
	}
	opensAt, closesAt, revealAt := args.OpensAt.UTC(), args.ClosesAt.UTC(), args.RevealAt.UTC()
	window := closesAt.Sub(opensAt)
	maximumWindow := time.Duration(settings.SeasonPolicy.SubmissionWindowSeconds) * time.Second
	if !opensAt.Before(closesAt) || !revealAt.Equal(closesAt) ||
		window < minimumStagingRoundWindow || maximumWindow < window {
		return GenerateRoundArgs{}, submissionError("invalid_staging_round_times", "staging round must last from one minute through seven days with reveal_at equal to closes_at")
	}
	if opensAt.Before(now.Add(-time.Minute)) {
		return GenerateRoundArgs{}, submissionError("invalid_staging_round_times", "opens_at may not be in the past")
	}
	if settings.SeasonEndsAt.Before(closesAt) || settings.RetainUntil.Before(revealAt) {
		return GenerateRoundArgs{}, submissionError("invalid_staging_round_times", "staging round close/reveal exceeds the season retention window")
	}
	return GenerateRoundArgs{OpensAt: opensAt, ClosesAt: closesAt, RevealAt: revealAt}, nil
}

func (self *Service) GenerateRound(ctx context.Context, args GenerateRoundArgs) (*RoundResult, *CompetitionError) {
	settings, err := self.Settings()
	if err != nil {
		return nil, infrastructureError("configuration_unavailable", "competition configuration is not ready")
	}
	args.OpensAt, args.ClosesAt, args.RevealAt = args.OpensAt.UTC(), args.ClosesAt.UTC(), args.RevealAt.UTC()
	if args.OpensAt.IsZero() || args.ClosesAt.IsZero() || args.RevealAt.IsZero() ||
		!args.OpensAt.Before(args.ClosesAt) || !args.RevealAt.Equal(args.ClosesAt) ||
		args.ClosesAt.Sub(args.OpensAt) != time.Duration(settings.SeasonPolicy.SubmissionWindowSeconds)*time.Second {
		return nil, submissionError("invalid_round_times", "round must use the frozen seven-day window with reveal_at equal to closes_at")
	}
	if args.OpensAt.Before(server.NowUtc().Add(-time.Minute)) {
		return nil, submissionError("invalid_round_times", "opens_at may not be in the past")
	}
	if settings.SeasonEndsAt.Before(args.ClosesAt) || settings.RetainUntil.Before(args.RevealAt) {
		return nil, submissionError("invalid_round_times", "round close/reveal exceeds the frozen season retention window")
	}
	if readyErr := self.requireRoundGenerationInfrastructure(ctx, settings); readyErr != nil {
		return nil, readyErr
	}
	round, err := self.store.CreateRound(ctx, settings, args)
	if errors.Is(err, ErrConflict) {
		return nil, &CompetitionError{Kind: "submission", Code: "round_overlap", Message: "round overlaps an existing round", Retriable: false}
	}
	if errors.Is(err, ErrPreviousEpochOpen) {
		return nil, &CompetitionError{Kind: "submission", Code: "previous_epoch_open", Message: "the previous epoch has not finished grading", Retriable: false}
	}
	if errors.Is(err, ErrEvaluationRunning) {
		return nil, &CompetitionError{Kind: "submission", Code: "staging_evaluation_running", Message: "the current staging evaluation must finish before production begins", Retriable: false}
	}
	if errors.Is(err, ErrSeasonComplete) {
		return nil, &CompetitionError{Kind: "submission", Code: "season_complete", Message: "all six competition epochs already exist", Retriable: false}
	}
	if err != nil {
		return nil, infrastructureError("round_create_failed", "round could not be committed")
	}
	return &round.RoundResult, nil
}

func (self *Service) Leaderboards(ctx context.Context, includeStaging bool) (*SeasonLeaderboardResult, *CompetitionError) {
	settings, err := self.Settings()
	if err != nil {
		return nil, infrastructureError("configuration_unavailable", "competition configuration is not ready")
	}
	if err := requireConfiguredCompetitionApiRuntime(ctx, settings, self.store); err != nil {
		return nil, infrastructureError("source_not_ready", "the exact runtime source envelope is unavailable")
	}
	result, err := self.store.Leaderboards(ctx, settings, includeStaging)
	if err != nil {
		return nil, infrastructureError("storage_unavailable", "competition leaderboard storage is unavailable")
	}
	return result, nil
}

func (self *Service) Submit(ctx context.Context, args ScoreArgs, principal *Principal) (*ScoreAcceptedResult, int, *CompetitionError) {
	return self.submitWithDecisionContract(ctx, args, principal, false)
}

// The selected transport contract is checked before any admission side effect.
func (self *Service) submitWithDecisionContract(ctx context.Context, args ScoreArgs, principal *Principal, v2 bool) (*ScoreAcceptedResult, int, *CompetitionError) {
	metricOutcome := "infrastructure_error"
	defer func() { competitionSubmissions.WithLabelValues(metricOutcome).Inc() }()
	settings, err := self.Settings()
	if err != nil {
		return nil, 503, infrastructureError("configuration_unavailable", "competition configuration is not ready")
	}
	var patch *CanonicalPatch
	if !v2 {
		var patchErr *CompetitionError
		patch, patchErr = ValidateAndCanonicalizePatch(args.Patch, settings.PatchPolicy)
		if patchErr != nil {
			metricOutcome = "rejected"
			status := 422
			if patchErr.Code == "patch_too_large" {
				status = 413
			}
			return nil, status, patchErr
		}
	}
	round, err := self.store.GetRound(ctx, settings, args.RoundId)
	if errors.Is(err, ErrNotFound) {
		metricOutcome = "rejected"
		return nil, 404, submissionError("round_not_found", "round does not exist")
	}
	if err != nil {
		return nil, 503, infrastructureError("storage_unavailable", "competition round storage is unavailable")
	}
	if status, modeErr := requireRoundDecisionContract(round, v2); modeErr != nil {
		return nil, status, modeErr
	}
	if v2 {
		policy, policyErr := decodeRoundPolicySnapshot(round.PolicyJson)
		if policyErr != nil {
			return nil, http.StatusServiceUnavailable, infrastructureError("round_policy_mismatch", "round patch policy could not be authenticated")
		}
		var patchErr *CompetitionError
		patch, patchErr = ValidateAndCanonicalizePatch(args.Patch, policy.PatchPolicy)
		if patchErr != nil {
			metricOutcome = "rejected"
			status := http.StatusUnprocessableEntity
			if patchErr.Code == "patch_too_large" {
				status = http.StatusRequestEntityTooLarge
			}
			return nil, status, patchErr
		}
		settings, err = settingsForCompetitionApiRound(ctx, settings, self.store, round)
		if err != nil {
			return nil, http.StatusServiceUnavailable, infrastructureError("round_source_not_ready", "the exact activated source for this frozen round is not ready")
		}
	}
	if principal == nil || principal.Role != "submitter" && (v2 || principal.Role != "operator") {
		return nil, http.StatusForbidden, competitionScopeDenied()
	}
	if v2 || !round.Staging {
		var readyErr *CompetitionError
		if v2 {
			settings, readyErr = self.requireSecureIntake(ctx, settings, round)
		} else {
			readyErr = self.requireSecureEvaluator(ctx, settings)
		}
		if readyErr != nil {
			return nil, 503, readyErr
		}
	}
	job, hit, err := self.store.Enqueue(ctx, settings, args.RoundId, patch, principal.Id, self.apiImageDigest)
	switch {
	case errors.Is(err, ErrNotFound):
		metricOutcome = "rejected"
		return nil, 404, submissionError("round_not_found", "round does not exist")
	case errors.Is(err, ErrRoundClosed):
		metricOutcome = "rejected"
		return nil, 409, submissionError("round_not_open", "round is not open for submissions")
	case err != nil:
		if v2 {
			status, evalError := competitionAutomationError(err)
			if !evalError.Retriable {
				metricOutcome = "rejected"
			}
			return nil, status, evalError
		}
		return nil, 503, infrastructureError("enqueue_failed", "submission could not be durably enqueued")
	}
	result := &ScoreAcceptedResult{
		JobId: job.JobId, RoundId: job.RoundId, Staging: job.Staging, PatchSha256: job.PatchSha256,
		State:    scoreJobStateView(job.State, roundPublished(&job.Round, server.NowUtc()), principal),
		CacheHit: hit, StatusUrl: "/competition/score/" + job.JobId.String(),
	}
	if v2 {
		result.StatusUrl = "/competition/v2/score/" + job.JobId.String()
		result.DecisionMode, result.RequiredApiCapability = model.CompetitionDecisionModeV2, competitionRoundApiCapability(round)
	}
	if hit {
		metricOutcome = "cache_hit"
	} else {
		metricOutcome = "accepted"
	}
	return result, 202, nil
}

func (self *Service) GetScore(ctx context.Context, jobId server.Id, principal *Principal) (*ScoreJobResult, int, *CompetitionError) {
	return self.getScoreWithDecisionContract(ctx, jobId, principal, false)
}

// Both URLs are immutable contracts; neither silently reinterprets another mode.
func (self *Service) getScoreWithDecisionContract(ctx context.Context, jobId server.Id, principal *Principal, v2 bool) (*ScoreJobResult, int, *CompetitionError) {
	if !competitionScorePrincipalAllowed(principal, v2) {
		return nil, http.StatusForbidden, competitionScopeDenied()
	}
	settings, err := self.Settings()
	if err != nil {
		return nil, 503, infrastructureError("configuration_unavailable", "competition configuration is not ready")
	}
	job, err := self.store.GetJob(ctx, settings, jobId, principal)
	if errors.Is(err, ErrNotFound) {
		return nil, 404, submissionError("job_not_found", "score job does not exist")
	}
	if err != nil || job == nil {
		return nil, 503, infrastructureError("storage_unavailable", "score job storage is unavailable")
	}
	if status, modeErr := requireRoundDecisionContract(&job.Round, v2); modeErr != nil {
		return nil, status, modeErr
	}
	if err := requireCompetitionRoundRuntime(ctx, settings, self.store, &job.Round); err != nil {
		return nil, http.StatusServiceUnavailable, infrastructureError("source_not_ready", "the exact runtime source envelope is unavailable")
	}
	result := scoreJobView(job, principal, server.NowUtc())
	if v2 {
		held, holdErr := self.competitionPublicationHeld(ctx, settings, &job.Round)
		if holdErr != nil {
			glog.Infof("[competition]score job publication hold status unavailable: %s\n", competitionLogError(holdErr))
			return nil, http.StatusServiceUnavailable, infrastructureError("readiness_failed", "competition hold status is unavailable")
		}
		if held {
			result = unpublishedScoreJobView(job, principal, result)
		}
		result.DecisionMode, result.RequiredApiCapability = model.CompetitionDecisionModeV2, competitionRoundApiCapability(&job.Round)
	}
	return &result, 200, nil
}

func (self *Service) GetRoundWorkload(ctx context.Context, roundId server.Id) ([]byte, string, int, *CompetitionError) {
	settings, err := self.Settings()
	if err != nil {
		return nil, "", 503, infrastructureError("configuration_unavailable", "competition configuration is not ready")
	}
	round, err := self.store.GetRound(ctx, settings, roundId)
	if errors.Is(err, ErrNotFound) {
		return nil, "", 404, submissionError("round_not_found", "round does not exist")
	}
	if err != nil {
		return nil, "", 503, infrastructureError("storage_unavailable", "competition round storage is unavailable")
	}
	if round.Canceled || !roundPublished(round, server.NowUtc()) {
		return nil, "", 409, submissionError("round_not_revealed", "round workload is unavailable until post-review epoch finalization")
	}
	if err := requireCompetitionRoundRuntime(ctx, settings, self.store, round); err != nil {
		return nil, "", http.StatusServiceUnavailable, infrastructureError("source_not_ready", "the exact runtime source envelope is unavailable")
	}
	providers, err := readRoundWorkload(ctx, settings, round)
	if err != nil {
		return nil, "", 503, infrastructureError("round_workload_unavailable", "committed round workload failed authentication")
	}
	return providers, round.ProvidersSha256, 200, nil
}

func (self *Service) roundView(round *roundRecord) (*RoundResult, *CompetitionError) {
	return self.roundViewContext(context.Background(), round)
}

// Every newly capable replica verifies installation before projecting a round.
func (self *Service) roundViewContext(ctx context.Context, round *roundRecord) (*RoundResult, *CompetitionError) {
	if err := requireCompetitionRoundRuntime(ctx, self.settings, self.store, round); err != nil {
		return nil, infrastructureError("source_not_ready", "the exact runtime source envelope is unavailable")
	}
	view := round.RoundResult
	published := roundPublished(round, server.NowUtc())
	if competitionRoundUsesV2(round) {
		held, holdErr := self.competitionPublicationHeld(ctx, self.settings, round)
		if holdErr != nil {
			glog.Infof("[competition]round publication hold status unavailable: %s\n", competitionLogError(holdErr))
			return nil, infrastructureError("readiness_failed", "competition hold status is unavailable")
		}
		published = published && !held
		view.DecisionMode, view.RequiredApiCapability = model.CompetitionDecisionModeV2, competitionRoundApiCapability(round)
		view.WinnerJobId, view.FinalizedAt = nil, nil
		if published {
			view.Status = "sealed"
		}
	}
	if published {
		seed, err := revealRoundSecret(self.settings, round)
		if err != nil {
			return nil, infrastructureError("round_reveal_failed", "round commitment could not be revealed")
		}
		view.RevealedSeed = &seed
		view.ProvidersUrl = "/competition/round/" + round.RoundId.String() + "/providers.yml"
	}
	return &view, nil
}

func roundPublished(round *roundRecord, now time.Time) bool {
	if round.AutomationPublicationAt != nil {
		return !round.Canceled && !now.Before(*round.AutomationPublicationAt)
	}
	if round.FinalizedAt == nil {
		return false
	}
	if round.Staging && round.AdmissionClosedAt != nil {
		return !now.Before(*round.AdmissionClosedAt)
	}
	return !now.Before(round.RevealAt)
}

func scoreJobStateView(state string, published bool, principal *Principal) string {
	if (principal == nil || principal.Role != "operator") && !published && (state == "succeeded" || state == "failed") {
		return "completed"
	}
	return state
}

// Projects the evaluator lifecycle without revealing whether a completed
// score passed any gate. A successful stored outcome is therefore completed,
// while a terminal error remains distinguishable as failed.
func scoreJobEvaluationStatus(state string) string {
	switch state {
	case "queued", "running", "failed", "canceled", "completed":
		return state
	case "succeeded":
		return "completed"
	default:
		return ""
	}
}

// Copies only controller-reviewed code identifiers into the pre-publication
// signal. Unknown evaluator codes remain private because even a code string
// is not assumed safe merely because it passed structural validation.
func scoreJobEvaluationFailure(status string, evalError *CompetitionError) *EvaluationFailure {
	if status != "failed" || evalError == nil {
		return nil
	}
	known := false
	switch evalError.Kind + "\x00" + evalError.Code {
	case "submission\x00candidate_build_failed",
		"submission\x00patch_does_not_apply",
		"submission\x00incomplete_run",
		"submission\x00outside_epoch_window",
		"submission\x00resource_violation",
		"submission\x00run_process_failed",
		"submission\x00run_unstable",
		"infrastructure\x00accounting_window_mismatch",
		"infrastructure\x00artifact_archive_failed",
		"infrastructure\x00artifact_archive_unavailable",
		"infrastructure\x00artifact_authentication_failed",
		"infrastructure\x00artifact_create_failed",
		"infrastructure\x00artifact_manifest_failed",
		"infrastructure\x00artifact_path_mismatch",
		"infrastructure\x00artifact_read_failed",
		"infrastructure\x00artifact_schema_mismatch",
		"infrastructure\x00artifact_seal_failed",
		"infrastructure\x00artifact_too_large",
		"infrastructure\x00baseline_gate_failed",
		"infrastructure\x00containment_gate_failed",
		"infrastructure\x00duplicate_replicate",
		"infrastructure\x00empty_measured_window",
		"infrastructure\x00empty_results_csv",
		"infrastructure\x00evaluation_id_mismatch",
		"infrastructure\x00evaluation_time_budget_exhausted",
		"infrastructure\x00evaluator_exit",
		"infrastructure\x00evaluator_identity_mismatch",
		"infrastructure\x00evaluator_process_failed",
		"infrastructure\x00evaluator_result_invalid",
		"infrastructure\x00evaluator_result_missing",
		"infrastructure\x00executor_process_failed",
		"infrastructure\x00g2_volume_policy_mismatch",
		"infrastructure\x00incomplete_run_manifest",
		"infrastructure\x00invalid_accounting",
		"infrastructure\x00invalid_baseline",
		"infrastructure\x00invalid_final_marker",
		"infrastructure\x00invalid_g2_volume_policy",
		"infrastructure\x00invalid_measure_window",
		"infrastructure\x00invalid_resource_report",
		"infrastructure\x00invalid_results_csv",
		"infrastructure\x00local_configuration_mismatch",
		"infrastructure\x00malformed_artifact",
		"infrastructure\x00malformed_samples",
		"infrastructure\x00manifest_csv_mismatch",
		"infrastructure\x00missing_evaluation_id",
		"infrastructure\x00missing_results_csv",
		"infrastructure\x00missing_run_manifest",
		"infrastructure\x00missing_samples",
		"infrastructure\x00resource_window_mismatch",
		"infrastructure\x00results_identity_mismatch",
		"infrastructure\x00round_policy_mismatch",
		"infrastructure\x00round_seed_unavailable",
		"infrastructure\x00round_workload_unavailable",
		"infrastructure\x00run_flags_mismatch",
		"infrastructure\x00sample_identity_mismatch",
		"infrastructure\x00score_result_invalid",
		"infrastructure\x00scorer_failure",
		"infrastructure\x00scorer_version_mismatch",
		"infrastructure\x00source_epoch_invalid",
		"infrastructure\x00timeout_mismatch",
		"infrastructure\x00workload_mismatch":
		known = true
	}
	if !known {
		return nil
	}
	return &EvaluationFailure{Kind: evalError.Kind, Code: evalError.Code, Retriable: false}
}

func scoreJobView(job *queuedJob, principal *Principal, now time.Time) ScoreJobResult {
	result := job.ScoreJobResult
	result.EvaluationStatus = scoreJobEvaluationStatus(result.State)
	result.EvaluationFailure = scoreJobEvaluationFailure(result.EvaluationStatus, result.EvalError)
	if result.EvaluationStatus == "failed" && result.EvalError != nil {
		evalError := *result.EvalError
		evalError.Retriable = false
		result.EvalError = &evalError
	}
	operator := principal != nil && principal.Role == "operator"
	if !operator && job.Round.Staging && job.Round.Canceled {
		if !isStagingDiscardedJob(result) {
			result.State = "canceled"
			result.EvalError = submissionError(
				"staging_discarded",
				"staging submission was discarded before its round published",
			)
		}
		result.Score = nil
		result.EvaluationStatus = "canceled"
		result.EvaluationFailure = nil
		return result
	}
	if !operator && !roundPublished(&job.Round, now) {
		result = unpublishedScoreJobView(job, principal, result)
	}
	return result
}

// Staging-era cancellation contains no measured outcome or hidden evaluator
// information. Exposing only these typed terminal reasons lets an integration
// client distinguish lifecycle cleanup from an evaluator failure.
func isStagingDiscardedJob(job ScoreJobResult) bool {
	if !job.Staging || job.State != "canceled" || job.EvalError == nil ||
		job.EvalError.Kind != "submission" || job.EvalError.Retriable {
		return false
	}
	return job.EvalError.Code == "staging_discarded" || job.EvalError.Code == "staging_superseded"
}

func validateScore(score *ScoreResult) error {
	return model.ValidateCompetitionScore(score)
}

func scoreMatchesFrozenMargin(score *ScoreResult, margin float64) bool {
	return score != nil && score.Significance != nil &&
		math.Abs(score.Significance.TakeoverMarginPercent-margin*100) <= 1e-9
}

func infrastructureError(code, message string) *CompetitionError {
	return &CompetitionError{Kind: "infrastructure", Code: code, Message: message, Retriable: true}
}

// Identifies a deterministic evaluator defect that cannot change while the
// job remains bound to the same immutable evaluator image.
func terminalInfrastructureError(code, message string) *CompetitionError {
	return &CompetitionError{Kind: "infrastructure", Code: code, Message: message, Retriable: false}
}

var (
	ErrNotFound          = errors.New("competition object not found")
	ErrConflict          = errors.New("competition state conflict")
	ErrRoundClosed       = errors.New("competition round is not open")
	ErrRoundNotOpen      = errors.New("competition round has not opened")
	ErrLeaseLost         = errors.New("competition worker lease lost")
	ErrSeasonComplete    = errors.New("competition season is complete")
	ErrSeasonStarted     = errors.New("competition season already started")
	ErrPreviousEpochOpen = errors.New("previous competition epoch is not finalized")
	ErrEvaluationRunning = errors.New("competition evaluation is running")
	ErrReviewNotReady    = errors.New("competition epoch is not ready for honesty review")
	ErrReviewOutOfOrder  = errors.New("competition honesty review candidate is out of order")
)

type Store interface {
	CreateStagingRound(context.Context, *Settings, GenerateRoundArgs, bool) (*roundRecord, error)
	CreateRound(context.Context, *Settings, GenerateRoundArgs) (*roundRecord, error)
	CurrentRound(context.Context, *Settings) (*roundRecord, error)
	CurrentStagingRound(context.Context, *Settings) (*roundRecord, error)
	CloseStagingRound(context.Context, *Settings) (*roundRecord, error)
	FinalizeStagingRound(context.Context, *Settings, int) (*roundRecord, error)
	GetRound(context.Context, *Settings, server.Id) (*roundRecord, error)
	PrepareCandidateReview(context.Context, *Settings, int) (*CandidateReviewState, error)
	RecordCandidateReview(context.Context, *Settings, int, CandidateReviewDecision) (*CandidateReviewState, error)
	Leaderboards(context.Context, *Settings, bool) (*SeasonLeaderboardResult, error)
	Enqueue(context.Context, *Settings, server.Id, *CanonicalPatch, string, string) (*queuedJob, bool, error)
	GetJob(context.Context, *Settings, server.Id, *Principal) (*queuedJob, error)
	Readiness(context.Context, *Settings) (map[string]bool, error)
	RegisterHost(context.Context, *Settings, HostSelfCheck) error
	Claim(context.Context, *Settings, string, string) (*queuedJob, error)
	Heartbeat(context.Context, *Settings, string, server.Id) error
	Complete(context.Context, *Settings, string, server.Id, EvaluationOutcome) (bool, error)
	HandBack(context.Context, string, server.Id, string) error
}

// The durable competition store. Its zero value is the production store; the
// fields are test seams.
type PostgresStore struct {
	now                      func() time.Time
	dequeueCompetitionSignal func(context.Context, *Settings) (*server.Id, error)
	// Nil preserves real row locking; tests admit an exact held-lock boundary.
	beforeLeaseRowLockForTest func(string)
	// Nil preserves real authority reads; tests force a completed owned deadline.
	beforeAutomationLeaseAuthorityForTest func()
	// Nil preserves normal baseline work; tests advance time at its completion.
	afterCompletionBaselineForTest func()
	// Nil preserves normal claim completion; tests hold its final write edge.
	beforeDistributedClaimCommitForTest func()
	// bounds the admission upload in Enqueue; zero selects defaultSubmissionArchiveTimeout
	submissionArchiveTimeout time.Duration
}

func (self PostgresStore) nowUtc() time.Time {
	if self.now != nil {
		return self.now().UTC()
	}
	return server.NowUtc()
}

func (self PostgresStore) dequeueSignal(ctx context.Context, settings *Settings) (*server.Id, error) {
	if self.dequeueCompetitionSignal != nil {
		return self.dequeueCompetitionSignal(ctx, settings)
	}
	return dequeueCompetitionJob(ctx, settings)
}

type roundPolicySnapshot struct {
	AutomationPolicy            *model.CompetitionAutomationPolicy      `json:"automation_policy,omitempty"`
	DistributedEvaluationPolicy *CompetitionDistributedEvaluationPolicy `json:"distributed_evaluation_policy,omitempty"`
	Schema                      int                                     `json:"schema"`
	CompetitionId               string                                  `json:"competition_id"`
	BaseSha                     string                                  `json:"base_sha"`
	EvaluatorImageDigest        string                                  `json:"evaluator_image_digest"`
	EvaluatorCommand            string                                  `json:"evaluator_command,omitempty"`
	EvaluatorCommandSha256      string                                  `json:"evaluator_command_sha256,omitempty"`
	ScoreSchema                 int                                     `json:"score_schema"`
	ScorerVersion               string                                  `json:"scorer_version"`
	PatchPolicy                 PatchPolicy                             `json:"patch_policy"`
	EvaluationPolicy            EvaluationPolicy                        `json:"evaluation_policy"`
	SeasonPolicy                SeasonPolicy                            `json:"season_policy"`
}

// Both policy versions remain readable for seed reveal and historical evidence.
// Schema two also authenticates the host script; schema one never carried it.
func decodeRoundPolicySnapshot(stored json.RawMessage) (*roundPolicySnapshot, error) {
	if len(stored) == 0 {
		return nil, errors.New("round policy is empty")
	}
	decoder := json.NewDecoder(bytes.NewReader(stored))
	decoder.DisallowUnknownFields()
	policy := &roundPolicySnapshot{}
	if err := decoder.Decode(policy); err != nil {
		return nil, fmt.Errorf("decode round policy: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("round policy has trailing content")
	}
	if (policy.Schema != 1 && policy.Schema != 2) || policy.CompetitionId == "" || 128 < len(policy.CompetitionId) ||
		!gitShaPattern.MatchString(policy.BaseSha) ||
		!imageDigestPattern.MatchString(policy.EvaluatorImageDigest) ||
		policy.ScoreSchema != ScoreSchema {
		return nil, errors.New("round policy identity is invalid")
	}
	scorerVersion, err := model.CompetitionScorerVersionForWorkCoverage(policy.EvaluationPolicy.G2VolumePolicy, policy.EvaluationPolicy.WorkCoveragePolicy)
	if err != nil || policy.ScorerVersion != scorerVersion || (policy.Schema == 1 && policy.EvaluationPolicy.G2VolumePolicy != "") {
		return nil, errors.New("round scorer version does not match its frozen g2 volume policy")
	}
	if model.ValidateCompetitionSourceGraphPolicy(policy.EvaluationPolicy.SourceGraphPolicy) != nil || (policy.Schema == 1 && policy.EvaluationPolicy.SourceGraphPolicy != "") {
		return nil, errors.New("round policy names a source graph no evaluator release was cut for")
	}
	if err := model.ValidateCompetitionWorkCoveragePatchPolicy(policy.PatchPolicy, policy.EvaluationPolicy.WorkCoveragePolicy); err != nil {
		return nil, err
	}
	if policy.Schema == 1 {
		if policy.EvaluatorCommand != "" || policy.EvaluatorCommandSha256 != "" {
			return nil, errors.New("legacy round policy cannot carry an evaluator command pin")
		}
	} else if err := validatePinnedCommand(policy.EvaluatorCommand, policy.EvaluatorCommandSha256, "round evaluator"); err != nil {
		return nil, err
	}
	if policy.AutomationPolicy != nil {
		if policy.Schema != 2 {
			return nil, errors.New("legacy policy cannot enable automation")
		}
		if err := model.ValidateCompetitionAutomationPolicy(*policy.AutomationPolicy); err != nil {
			return nil, err
		}
	}
	if err := validateCompetitionDistributedPolicy(policy.DistributedEvaluationPolicy); err != nil {
		return nil, err
	}
	if policy.DistributedEvaluationPolicy != nil && (policy.Schema != 2 || policy.AutomationPolicy == nil || !policy.AutomationPolicy.Enabled || policy.AutomationPolicy.Staging || policy.EvaluationPolicy.G2VolumePolicy != model.CompetitionG2VolumePolicyMinimumWork) {
		return nil, errors.New("distributed execution requires a production minimum-work v2 round")
	}
	return policy, nil
}

// Freeze the command path as well as its bytes because it resolves sibling
// helpers from its immutable release directory.
func policySnapshot(settings *Settings) ([]byte, error) {
	if err := model.ValidateCompetitionWorkCoveragePatchPolicy(settings.PatchPolicy, settings.EvaluationPolicy.WorkCoveragePolicy); err != nil {
		return nil, err
	}
	var automationPolicy *model.CompetitionAutomationPolicy
	if settings.AutomationPolicy.Enabled {
		copyPolicy := settings.AutomationPolicy
		automationPolicy = &copyPolicy
	}
	return json.Marshal(roundPolicySnapshot{
		AutomationPolicy:            automationPolicy,
		DistributedEvaluationPolicy: settings.DistributedEvaluationPolicy,
		Schema:                      2,
		CompetitionId:               settings.CompetitionId,
		BaseSha:                     settings.BaseSha,
		EvaluatorImageDigest:        settings.EvaluatorImageDigest,
		EvaluatorCommand:            settings.EvaluatorCommand,
		EvaluatorCommandSha256:      settings.EvaluatorCommandSha256,
		ScoreSchema:                 ScoreSchema,
		ScorerVersion:               settings.scorerVersion(),
		PatchPolicy:                 settings.PatchPolicy,
		EvaluationPolicy:            settings.EvaluationPolicy.Clone(),
		SeasonPolicy:                settings.SeasonPolicy,
	})
}

// Reads the evaluator identity frozen with a round rather than the current
// process configuration, so historical job responses retain exact provenance.
func evaluatorImageDigestFromPolicy(stored json.RawMessage) (string, error) {
	policy, err := decodeRoundPolicySnapshot(stored)
	if err != nil {
		return "", err
	}
	return policy.EvaluatorImageDigest, nil
}

// Bounds the retained upload of one round's workload, as the submission upload
// is bounded. Round creation uploads before its transaction and holds no lock,
// so the bound limits only the operator's own request; it stays under the
// api's 30 s write timeout so the refusal still gets answered.
const defaultRoundArchiveTimeout = 15 * time.Second

func (self PostgresStore) prepareRound(
	ctx context.Context,
	settings *Settings,
	args GenerateRoundArgs,
	staging bool,
) (*roundRecord, error) {
	roundId := server.NewId()
	if settings.AutomationPolicy.Enabled {
		if settings.AutomationPolicy.Staging != staging {
			return nil, ErrConflict
		}
		// Qualification runs before admission and binds this prospectively reserved identity.
		// Choose it before encrypting the seed or generating any round-specific artifact.
		if settings.automationTargetRoundId == (server.Id{}) {
			return nil, ErrConflict
		}
		roundId = settings.automationTargetRoundId
	}
	round := &roundRecord{
		RoundResult: RoundResult{
			RoundId:     roundId,
			Staging:     staging,
			ScoreSchema: ScoreSchema,
			OpensAt:     args.OpensAt.UTC(),
			ClosesAt:    args.ClosesAt.UTC(),
			RevealAt:    args.RevealAt.UTC(),
			CreatedAt:   self.nowUtc(),
		},
		CompetitionId: settings.CompetitionId,
	}
	policy, err := policySnapshot(settings)
	if err != nil {
		return nil, err
	}
	round.PolicyJson = policy
	round.SeedNonce, round.SeedCiphertext, round.WorkloadCommitment, err = createRoundSecret(settings, round)
	if err != nil {
		return nil, err
	}
	seed, err := revealRoundSecret(settings, round)
	if err != nil {
		return nil, err
	}
	workload, err := generateRoundWorkload(ctx, settings, round.RoundId, seed)
	seed = ""
	if err != nil {
		return nil, err
	}
	if workload.RemoveAfterUse {
		defer os.Remove(workload.Path)
	}
	round.ProvidersPath = filepath.Join(
		settings.ArtifactRoot,
		"rounds",
		round.RoundId.String(),
		"providers.yml",
	)
	round.ProvidersSha256 = workload.Sha256
	if settings.artifactArchive == nil {
		return nil, errors.New("competition artifact archive is unavailable")
	}
	archiveCtx, archiveCancel := context.WithTimeout(ctx, defaultRoundArchiveTimeout)
	defer archiveCancel()
	if err := settings.artifactArchive.ArchiveRound(archiveCtx, settings, round, workload); err != nil {
		return nil, fmt.Errorf("archive round workload: %w", err)
	}
	return round, nil
}

func (self PostgresStore) CreateRound(ctx context.Context, settings *Settings, args GenerateRoundArgs) (*roundRecord, error) {
	round, err := self.prepareRound(ctx, settings, args, false)
	if err != nil {
		return nil, err
	}
	discardError, err := json.Marshal(submissionError(
		"staging_discarded",
		"staging submission was discarded when epoch one was committed",
	))
	if err != nil {
		return nil, err
	}
	discardedAt := self.nowUtc()
	conflict := false
	var stateErr error
	discardedStagingJobs := []server.Id{}
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// server.Tx can rerun the callback; every run starts from empty results.
			conflict, stateErr, discardedStagingJobs = false, nil, []server.Id{}
			if settings.AutomationPolicy.Enabled {
				automationScopeLockInTx(ctx, tx, settings)
				if settings.automationLease == nil {
					stateErr = ErrLeaseLost
					return
				}
				server.Raise(self.requireAutomationLeaseInTx(ctx, tx, settings, *settings.automationLease))
				server.Raise(ensureAutomationNotHeldInTx(ctx, tx, settings, "admission"))
				server.Raise(ensureAutomationNotHeldInTx(ctx, tx, settings, "source_activation"))
			}
			server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('competition-round-v1', 0))`))
			if settings.intakeFirstActivation != nil {
				existing, replayErr := competitionIntakeFirstRound(ctx, tx, settings, round.RoundId)
				server.Raise(replayErr)
				if existing != nil {
					if existing.Epoch != settings.intakeFirstActivation.TargetEpoch || !storedPolicyMatches(settings, existing.PolicyJson) {
						stateErr = ErrConflict
						return
					}
					round = existing
					return
				}
			}
			var activeAutomationStaging bool
			server.Raise(tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM competition_round
			 WHERE competition_id=$1 AND staging AND NOT canceled AND automation_sealed_at IS NULL
			 AND COALESCE((policy_json->'automation_policy'->>'enabled')::boolean,false))`, settings.CompetitionId).Scan(&activeAutomationStaging))
			if activeAutomationStaging {
				stateErr = ErrPreviousEpochOpen
				return
			}
			var previousEpoch int
			server.Raise(tx.QueryRow(ctx, `
				SELECT COALESCE(max(epoch_number), 0)
				FROM competition_round WHERE competition_id = $1 AND staging = false
			`, settings.CompetitionId).Scan(&previousEpoch))
			if settings.SeasonPolicy.EpochCount <= previousEpoch {
				stateErr = ErrSeasonComplete
				return
			}
			if 0 < previousEpoch {
				var previousFinalized, previousSealed *time.Time
				var previousRoundId server.Id
				server.Raise(tx.QueryRow(ctx, `
					SELECT round_id,finalized_at,automation_sealed_at FROM competition_round
					WHERE competition_id = $1 AND epoch_number = $2 AND staging = false
				`, settings.CompetitionId, previousEpoch).Scan(&previousRoundId, &previousFinalized, &previousSealed))
				if settings.AutomationPolicy.Enabled {
					server.Raise(ensureAutomationRoundValidInTx(ctx, tx, previousRoundId))
				}
				if previousFinalized == nil && (!settings.AutomationPolicy.Enabled || previousSealed == nil) {
					stateErr = ErrPreviousEpochOpen
					return
				}
			}
			round.Epoch = previousEpoch + 1
			if settings.intakeFirstActivation != nil {
				if err := self.checkIntakeFirstRoundInTx(ctx, tx, settings, round); err != nil {
					stateErr = err
					return
				}
			} else if settings.AutomationPolicy.Enabled {
				intent, loadErr := currentSourceActivationInTx(ctx, tx, settings)
				server.Raise(loadErr)
				if intent.Generation != settings.AutomationPolicy.SourceActivationGeneration || intent.TargetEpoch != round.Epoch || intent.TargetRoundId != round.RoundId || intent.SourceLockSha256 != settings.AutomationPolicy.SourceLockSha256 || intent.SourceGeneration != settings.AutomationPolicy.SourceGeneration || intent.Commits["server"] != settings.BaseSha || intent.Threshold != settings.EvaluationPolicy.TakeoverMargin || intent.G2VolumePolicy != settings.EvaluationPolicy.G2VolumePolicy || intent.EvaluatorImageDigest != settings.EvaluatorImageDigest || intent.HostQualificationSha256 != settings.EvaluationPolicy.HostQualificationSha256 || (!intent.OpensAt.IsZero() && !intent.OpensAt.Equal(round.OpensAt)) || round.OpensAt.Before(intent.PreparedAt.Add(sourcePreparationInterval(intent))) || round.ClosesAt.Sub(round.OpensAt) != 7*24*time.Hour || round.RevealAt.Before(round.ClosesAt) || intent.ActivatedAt == nil {
					stateErr = ErrConflict
					return
				}
			}
			var overlap bool
			server.Raise(tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM competition_round
					WHERE competition_id = $1 AND canceled = false AND staging = false
					  AND opens_at < $3 AND $2 < closes_at
				)
			`, settings.CompetitionId, round.OpensAt, round.ClosesAt).Scan(&overlap))
			if overlap {
				conflict = true
				return
			}
			var stagingEvaluationRunning bool
			server.Raise(tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM competition_job AS job
					JOIN competition_round AS staging_round ON staging_round.round_id = job.round_id
					WHERE staging_round.competition_id = $1
					  AND staging_round.staging = true
					  AND NOT COALESCE((staging_round.policy_json->'automation_policy'->>'enabled')::boolean,false)
					  AND staging_round.canceled = false
					  AND job.state = 'running'
				)
			`, settings.CompetitionId).Scan(&stagingEvaluationRunning))
			if stagingEvaluationRunning {
				stateErr = ErrEvaluationRunning
				return
			}
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE competition_worker_slot AS slot
				SET worker_id = NULL, job_id = NULL, lease_expires_at = NULL, heartbeat_at = $2
				WHERE slot.slot_id = 1 AND slot.job_id IN (
					SELECT job.job_id
					FROM competition_job AS job
					JOIN competition_round AS staging_round ON staging_round.round_id = job.round_id
					WHERE staging_round.competition_id = $1
					  AND staging_round.staging = true
					  AND NOT COALESCE((staging_round.policy_json->'automation_policy'->>'enabled')::boolean,false)
					  AND staging_round.canceled = false
					  AND job.state = 'queued'
				)
			`, settings.CompetitionId, discardedAt))
			rows, queryErr := tx.Query(ctx, `
				UPDATE competition_job AS job
				SET state = 'canceled', completed_at = $2,
				    eval_error_json = $3::jsonb,
				    lease_owner = NULL, lease_expires_at = NULL
				FROM competition_round AS staging_round
				WHERE job.round_id = staging_round.round_id
				  AND staging_round.competition_id = $1
				  AND staging_round.staging = true
				  AND NOT COALESCE((staging_round.policy_json->'automation_policy'->>'enabled')::boolean,false)
				  AND staging_round.canceled = false
				  AND job.state = 'queued'
				RETURNING job.job_id
			`, settings.CompetitionId, discardedAt, string(discardError))
			server.WithPgResult(rows, queryErr, func() {
				for rows.Next() {
					var jobId server.Id
					server.Raise(rows.Scan(&jobId))
					discardedStagingJobs = append(discardedStagingJobs, jobId)
				}
			})
			for _, jobId := range discardedStagingJobs {
				appendEvent(ctx, tx, jobId, discardedAt, "staging_discarded", "system", map[string]any{
					"reason": "production_round_committed", "production_round_id": round.RoundId.String(),
				})
			}
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE competition_round SET canceled = true
				WHERE competition_id = $1 AND staging = true AND canceled = false
				  AND NOT COALESCE((policy_json->'automation_policy'->>'enabled')::boolean,false)
				  AND finalized_at IS NULL
			`, settings.CompetitionId))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO competition_round (
					round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
					seed_ciphertext, providers_sha256, providers_path, policy_json,
					opens_at, closes_at, reveal_at, created_at, canceled
				) VALUES ($1, $2, $3, false, $4, $5, $6, $7, $8, $9::jsonb, $10, $11, $12, $13, false)
			`, round.RoundId, round.CompetitionId, round.Epoch, round.WorkloadCommitment,
				round.SeedNonce, round.SeedCiphertext, round.ProvidersSha256,
				round.ProvidersPath, string(round.PolicyJson), round.OpensAt,
				round.ClosesAt, round.RevealAt, round.CreatedAt))
		})
	})
	if err != nil {
		return nil, err
	}
	if stateErr != nil {
		return nil, stateErr
	}
	if conflict {
		return nil, ErrConflict
	}
	for _, jobId := range discardedStagingJobs {
		if err := removeCompetitionJobSignal(ctx, settings, jobId); err != nil {
			glog.Infof("[competition]stale staging FIFO signal cleanup failed job=%s: %s\n", jobId, err)
		}
	}
	setRoundStatus(round, self.nowUtc())
	competitionRoundEvents.WithLabelValues("created").Inc()
	return round, nil
}

// Commits the next independently numbered staging epoch. Replacing an
// unfinished predecessor is explicit and refuses to orphan a live evaluator;
// all superseded queue rows remain immutable audit evidence.
func (self PostgresStore) CreateStagingRound(
	ctx context.Context,
	settings *Settings,
	args GenerateRoundArgs,
	replaceCurrent bool,
) (*roundRecord, error) {
	if settings.AutomationPolicy.Enabled && settings.AutomationPolicy.Staging {
		return nil, ErrUnsupportedDecisionMode
	}
	now := self.nowUtc()
	if !now.Before(settings.SeasonEndsAt) {
		return nil, ErrSeasonComplete
	}
	stagingSettings := *settings
	stagingSettings.AutomationPolicy = model.CompetitionAutomationPolicy{}
	stagingSettings.EvaluationPolicy.TakeoverMargin = 0
	round, err := self.prepareRound(ctx, &stagingSettings, args, true)
	if err != nil {
		return nil, err
	}
	discardError, err := json.Marshal(submissionError(
		"staging_superseded",
		"staging submission was discarded when the operator replaced its round",
	))
	if err != nil {
		return nil, err
	}
	var stateErr error
	supersededJobs := []server.Id{}
	replaced := false
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// server.Tx can rerun the callback; every run starts from empty results.
			stateErr, supersededJobs, replaced = nil, []server.Id{}, false
			server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('competition-round-v1', 0))`))
			var productionExists bool
			server.Raise(tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM competition_round
					WHERE competition_id = $1 AND staging = false
				)
			`, settings.CompetitionId).Scan(&productionExists))
			if productionExists {
				stateErr = ErrSeasonStarted
				return
			}
			var latestEpoch int
			server.Raise(tx.QueryRow(ctx, `
				SELECT COALESCE(max(epoch_number), -1)
				FROM competition_round
				WHERE competition_id = $1 AND staging = true
				  AND NOT COALESCE((policy_json->'automation_policy'->>'enabled')::boolean,false)
			`, settings.CompetitionId).Scan(&latestEpoch))
			round.Epoch = latestEpoch + 1

			var currentRoundId server.Id
			var currentFinalizedAt *time.Time
			scanErr := tx.QueryRow(ctx, `
				SELECT round_id, finalized_at
				FROM competition_round
				WHERE competition_id = $1 AND staging = true AND canceled = false
				  AND NOT COALESCE((policy_json->'automation_policy'->>'enabled')::boolean,false)
				ORDER BY epoch_number DESC
				LIMIT 1 FOR UPDATE
			`, settings.CompetitionId).Scan(&currentRoundId, &currentFinalizedAt)
			if scanErr != nil && !errors.Is(scanErr, pgx.ErrNoRows) {
				server.Raise(scanErr)
			}
			if scanErr == nil && currentFinalizedAt == nil {
				if !replaceCurrent {
					stateErr = ErrConflict
					return
				}
				var running bool
				server.Raise(tx.QueryRow(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM competition_job
						WHERE round_id = $1 AND state = 'running'
					)
				`, currentRoundId).Scan(&running))
				if running {
					stateErr = ErrEvaluationRunning
					return
				}
				rows, queryErr := tx.Query(ctx, `
					UPDATE competition_job
					SET state = 'canceled', completed_at = $2,
					    eval_error_json = $3::jsonb,
					    lease_owner = NULL, lease_expires_at = NULL
					WHERE round_id = $1 AND state = 'queued'
					RETURNING job_id
				`, currentRoundId, now, string(discardError))
				server.WithPgResult(rows, queryErr, func() {
					for rows.Next() {
						var jobId server.Id
						server.Raise(rows.Scan(&jobId))
						supersededJobs = append(supersededJobs, jobId)
					}
				})
				for _, jobId := range supersededJobs {
					appendEvent(ctx, tx, jobId, now, "staging_superseded", "system", map[string]any{
						"reason": "operator_replaced_round", "replacement_round_id": round.RoundId.String(),
					})
				}
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE competition_round SET canceled = true
					WHERE round_id = $1 AND staging = true AND finalized_at IS NULL
				`, currentRoundId))
				replaced = true
			}
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO competition_round (
					round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
					seed_ciphertext, providers_sha256, providers_path, policy_json,
					opens_at, closes_at, reveal_at, created_at, canceled
				) VALUES ($1, $2, $3, true, $4, $5, $6, $7, $8, $9::jsonb, $10, $11, $12, $13, false)
			`, round.RoundId, round.CompetitionId, round.Epoch, round.WorkloadCommitment,
				round.SeedNonce, round.SeedCiphertext, round.ProvidersSha256,
				round.ProvidersPath, string(round.PolicyJson), round.OpensAt,
				round.ClosesAt, round.RevealAt, round.CreatedAt))
		})
	})
	if err != nil {
		return nil, err
	}
	if stateErr != nil {
		return nil, stateErr
	}
	for _, jobId := range supersededJobs {
		if err := removeCompetitionJobSignal(ctx, settings, jobId); err != nil {
			glog.Infof("[competition]stale staging FIFO signal cleanup failed job=%s: %s\n", jobId, err)
		}
	}
	setRoundStatus(round, self.nowUtc())
	competitionRoundEvents.WithLabelValues("staging_created").Inc()
	if replaced {
		competitionRoundEvents.WithLabelValues("staging_replaced").Inc()
	}
	return round, nil
}

func (self PostgresStore) CurrentRound(ctx context.Context, settings *Settings) (round *roundRecord, err error) {
	err = captureDatabaseError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			row := conn.QueryRow(ctx, `
				SELECT round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
				       seed_ciphertext, providers_sha256, providers_path,
				       policy_json, opens_at, closes_at, reveal_at,
			       created_at, canceled, finalized_at, winner_job_id, admission_closed_at, automation_sealed_at, automation_publication_at
				FROM competition_round
				WHERE competition_id = $1 AND canceled = false AND staging = false
				ORDER BY epoch_number DESC
				LIMIT 1
			`, settings.CompetitionId)
			round, err = scanRound(row)
			if errors.Is(err, pgx.ErrNoRows) {
				round, err = nil, nil
			} else {
				server.Raise(err)
			}
		})
	})
	if err == nil && round != nil {
		setRoundStatus(round, self.nowUtc())
	}
	return round, err
}

// Returns the latest staging epoch only while the competition remains in its
// staging era. Historical staging evidence stays addressable by round id after
// production begins but no longer appears as current state.
func (self PostgresStore) CurrentStagingRound(ctx context.Context, settings *Settings) (round *roundRecord, err error) {
	if settings.AutomationPolicy.Enabled && settings.AutomationPolicy.Staging {
		return self.CurrentAutomationRound(ctx, settings)
	}
	err = captureDatabaseError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			round, err = scanRound(conn.QueryRow(ctx, `
				SELECT round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
				       seed_ciphertext, providers_sha256, providers_path,
				       policy_json, opens_at, closes_at, reveal_at,
			       created_at, canceled, finalized_at, winner_job_id, admission_closed_at, automation_sealed_at, automation_publication_at
				FROM competition_round
				WHERE competition_id = $1 AND canceled = false AND staging = true
				  AND NOT COALESCE((policy_json->'automation_policy'->>'enabled')::boolean,false)
				  AND NOT EXISTS (
				      SELECT 1 FROM competition_round AS production
				      WHERE production.competition_id = $1 AND production.staging = false
				  )
				ORDER BY epoch_number DESC
				LIMIT 1
			`, settings.CompetitionId))
			if errors.Is(err, pgx.ErrNoRows) {
				round, err = nil, nil
			} else {
				server.Raise(err)
			}
		})
	})
	if err == nil && round != nil {
		setRoundStatus(round, self.nowUtc())
	}
	return round, err
}

// CloseStagingRound serializes with admission and moves the current open
// staging epoch into grading without canceling or rewriting a queued job. The
// operation is idempotent after its first successful close.
func (self PostgresStore) CloseStagingRound(
	ctx context.Context,
	settings *Settings,
) (round *roundRecord, err error) {
	if settings.AutomationPolicy.Enabled && settings.AutomationPolicy.Staging {
		return nil, ErrUnsupportedDecisionMode
	}
	now := self.nowUtc()
	closed := false
	var stateErr error
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// server.Tx can rerun the callback; every run starts from empty results.
			round, closed, stateErr = nil, false, nil
			server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('competition-submit-v1', 0))`))
			var scanErr error
			round, scanErr = scanRound(tx.QueryRow(ctx, `
				SELECT round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
				       seed_ciphertext, providers_sha256, providers_path,
				       policy_json, opens_at, closes_at, reveal_at,
			       created_at, canceled, finalized_at, winner_job_id, admission_closed_at, automation_sealed_at, automation_publication_at
				FROM competition_round
				WHERE competition_id = $1 AND staging = true AND canceled = false
				  AND NOT COALESCE((policy_json->'automation_policy'->>'enabled')::boolean,false)
				  AND NOT EXISTS (
				      SELECT 1 FROM competition_round AS production
				      WHERE production.competition_id = $1 AND production.staging = false
				  )
				ORDER BY epoch_number DESC
				LIMIT 1 FOR UPDATE
			`, settings.CompetitionId))
			if errors.Is(scanErr, pgx.ErrNoRows) {
				stateErr = ErrNotFound
				return
			}
			server.Raise(scanErr)
			if round.FinalizedAt != nil || round.AdmissionClosedAt != nil || !now.Before(round.ClosesAt) {
				return
			}
			if now.Before(round.OpensAt) {
				stateErr = ErrRoundNotOpen
				return
			}
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE competition_round
				SET admission_closed_at = $2
				WHERE round_id = $1 AND staging = true AND finalized_at IS NULL
			`, round.RoundId, now))
			round.AdmissionClosedAt = &now
			closed = true
		})
	})
	if err == nil && stateErr != nil {
		return nil, stateErr
	}
	if err == nil && round != nil {
		setRoundStatus(round, now)
	}
	if err == nil && closed {
		competitionRoundEvents.WithLabelValues("staging_closed").Inc()
	}
	return round, err
}

// Publishes a drained staging epoch with its highest-ranked placeable job
// passing every gate, without honesty review or source promotion. An unfinished
// round is returned unchanged while admission or queued evaluation continues.
func (self PostgresStore) FinalizeStagingRound(
	ctx context.Context,
	settings *Settings,
	epoch int,
) (round *roundRecord, err error) {
	if settings.AutomationPolicy.Enabled && settings.AutomationPolicy.Staging {
		return nil, ErrUnsupportedDecisionMode
	}
	now := self.nowUtc()
	finalized := false
	var stateErr error
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// server.Tx can rerun the callback; every run starts from empty results.
			round, finalized, stateErr = nil, false, nil
			server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('competition-finalize-v2', 0))`))
			var scanErr error
			round, scanErr = scanRound(tx.QueryRow(ctx, `
				SELECT round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
				       seed_ciphertext, providers_sha256, providers_path,
				       policy_json, opens_at, closes_at, reveal_at,
			       created_at, canceled, finalized_at, winner_job_id, admission_closed_at, automation_sealed_at, automation_publication_at
				FROM competition_round
				WHERE competition_id = $1 AND epoch_number = $2
				  AND canceled = false AND staging = true
				  AND NOT COALESCE((policy_json->'automation_policy'->>'enabled')::boolean,false)
				FOR UPDATE
			`, settings.CompetitionId, epoch))
			if errors.Is(scanErr, pgx.ErrNoRows) {
				stateErr = ErrNotFound
				return
			}
			server.Raise(scanErr)
			closedAt := round.ClosesAt
			if round.AdmissionClosedAt != nil {
				closedAt = *round.AdmissionClosedAt
			}
			if round.FinalizedAt != nil || now.Before(closedAt) {
				return
			}
			var active int
			server.Raise(tx.QueryRow(ctx, `
				SELECT count(*) FROM competition_job
				WHERE round_id = $1 AND state IN ('queued', 'running')
			`, round.RoundId).Scan(&active))
			if active != 0 {
				return
			}
			var winnerJobId *server.Id
			server.Raise(tx.QueryRow(ctx, stagingWinnerSql, round.RoundId).Scan(&winnerJobId))
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE competition_round
				SET admission_closed_at = COALESCE(admission_closed_at, closes_at),
					finalized_at = $2, winner_job_id = $3
				WHERE round_id = $1
			`, round.RoundId, now, winnerJobId))
			if round.AdmissionClosedAt == nil {
				admissionClosedAt := round.ClosesAt
				round.AdmissionClosedAt = &admissionClosedAt
			}
			round.FinalizedAt = &now
			round.WinnerJobId = winnerJobId
			finalized = true
		})
	})
	if err == nil && stateErr != nil {
		return nil, stateErr
	}
	if err == nil && round != nil {
		setRoundStatus(round, now)
	}
	if err == nil && finalized {
		competitionRoundEvents.WithLabelValues("staging_finalized").Inc()
	}
	return round, err
}

func (self PostgresStore) GetRound(ctx context.Context, settings *Settings, roundId server.Id) (round *roundRecord, err error) {
	var stateErr error
	err = captureDatabaseError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			round, err = scanRound(conn.QueryRow(ctx, `
				SELECT round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
				       seed_ciphertext, providers_sha256, providers_path,
				       policy_json, opens_at, closes_at, reveal_at,
			       created_at, canceled, finalized_at, winner_job_id, admission_closed_at, automation_sealed_at, automation_publication_at
				FROM competition_round
				WHERE round_id = $1 AND competition_id = $2
			`, roundId, settings.CompetitionId))
			if errors.Is(err, pgx.ErrNoRows) {
				stateErr = ErrNotFound
				return
			}
			server.Raise(err)
		})
	})
	if err == nil && stateErr != nil {
		return nil, stateErr
	}
	if err == nil {
		setRoundStatus(round, self.nowUtc())
	}
	return round, err
}

// Staging names the best placeable job without creating review
// records. Shared controls use absolute latency; legacy rounds retain their
// normalized ranking. The scalar subquery returns NULL when none is eligible.
const stagingWinnerSql = `
	SELECT (
		SELECT job_id FROM competition_job
		WHERE round_id = $1 AND state = 'succeeded'
		  AND score_json @> '{"placeable":true}'::jsonb
		  AND jsonb_typeof(score_json->'gates') = 'object'
		  AND score_json->'gates' <> '{}'::jsonb
		  AND NOT EXISTS (
		      SELECT 1 FROM jsonb_each(score_json->'gates') AS gate
		      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
		  )
		ORDER BY CASE WHEN NOT EXISTS (
		             SELECT 1 FROM competition_round_baseline WHERE round_id = $1
		         ) THEN (score_json->>'normalized_score')::numeric END DESC,
		         (score_json->>'raw_score')::numeric ASC, submitted_at, job_id
		LIMIT 1
	)
`

// A persisted shared control makes raw latency comparable across submissions.
// Legacy rounds without that control retain their original normalized order.
const nextCandidateReviewSql = `
	WITH eligible AS (
		SELECT job_id, patch_sha256, patch_bytes, submitted_at, score_json,
		       CAST(row_number() OVER (
		           ORDER BY CASE WHEN NOT EXISTS (
		                        SELECT 1 FROM competition_round_baseline WHERE round_id = $1
		                    ) THEN (score_json->>'normalized_score')::numeric END DESC,
		                    (score_json->>'raw_score')::numeric ASC,
		                    submitted_at, job_id
		       ) AS integer) AS candidate_rank
		FROM competition_job
		WHERE round_id = $1 AND state = 'succeeded'
		  AND score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb
		  AND score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb
		  AND jsonb_typeof(score_json->'gates') = 'object'
		  AND score_json->'gates' <> '{}'::jsonb
		  AND NOT EXISTS (
		      SELECT 1 FROM jsonb_each(score_json->'gates') AS gate
		      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
		  )
	)
	SELECT eligible.candidate_rank, eligible.job_id, eligible.patch_sha256,
	       eligible.patch_bytes, eligible.submitted_at, eligible.score_json
	FROM eligible
	LEFT JOIN competition_candidate_review AS review
	  ON review.round_id = $1 AND review.job_id = eligible.job_id
	WHERE review.job_id IS NULL
	ORDER BY eligible.candidate_rank
	LIMIT 1
`

func validateCandidateReviewDecision(decision CandidateReviewDecision) error {
	decision.Reason = strings.TrimSpace(decision.Reason)
	if decision.JobId == (server.Id{}) {
		return errors.New("candidate review job id is required")
	}
	if decision.Decision != "approved" && decision.Decision != "rejected" {
		return errors.New("candidate review decision must be approved or rejected")
	}
	if !workerIdPattern.MatchString(decision.ReviewerId) {
		return errors.New("candidate review reviewer id is invalid")
	}
	if decision.Reason == "" || 4096 < len(decision.Reason) || strings.ContainsRune(decision.Reason, '\x00') {
		return errors.New("candidate review reason must contain 1..4096 bytes")
	}
	if !sha256Pattern.MatchString(decision.EvidenceSha256) ||
		len(decision.Evidence) == 0 || len(decision.Evidence) > 1024*1024 ||
		!json.Valid(decision.Evidence) {
		return errors.New("candidate review evidence must be valid JSON of at most 1 MiB with a SHA-256 digest")
	}
	var evidenceObject map[string]json.RawMessage
	if err := json.Unmarshal(decision.Evidence, &evidenceObject); err != nil || evidenceObject == nil {
		return errors.New("candidate review evidence must be a JSON object")
	}
	digest := sha256.Sum256(decision.Evidence)
	if hex.EncodeToString(digest[:]) != decision.EvidenceSha256 {
		return errors.New("candidate review evidence hash mismatch")
	}
	return nil
}

func candidateReviewState(round *roundRecord, status string, rejectedCount int) *CandidateReviewState {
	return &CandidateReviewState{
		CompetitionId: round.CompetitionId,
		RoundId:       round.RoundId,
		Epoch:         round.Epoch,
		Status:        status,
		RejectedCount: rejectedCount,
		FinalizedAt:   round.FinalizedAt,
		WinnerJobId:   round.WinnerJobId,
	}
}

func scanNextCandidate(row pgx.Row) (*CandidateReviewCandidate, error) {
	candidate := &CandidateReviewCandidate{}
	var scoreBytes []byte
	if err := row.Scan(
		&candidate.Rank,
		&candidate.JobId,
		&candidate.PatchSha256,
		&candidate.Patch,
		&candidate.SubmittedAt,
		&scoreBytes,
	); err != nil {
		return nil, err
	}
	if !sha256Pattern.MatchString(candidate.PatchSha256) || len(candidate.Patch) == 0 {
		return nil, errors.New("candidate review patch identity is invalid")
	}
	digest := sha256.Sum256(candidate.Patch)
	if hex.EncodeToString(digest[:]) != candidate.PatchSha256 {
		return nil, errors.New("candidate review patch hash mismatch")
	}
	if err := json.Unmarshal(scoreBytes, &candidate.Score); err != nil {
		return nil, fmt.Errorf("decode candidate review score: %w", err)
	}
	if err := validateScore(&candidate.Score); err != nil {
		return nil, fmt.Errorf("validate candidate review score: %w", err)
	}
	return candidate, nil
}

func loadCandidateReviewRound(
	ctx context.Context,
	tx server.PgTx,
	settings *Settings,
	epoch int,
) (*roundRecord, error) {
	round, err := scanRound(tx.QueryRow(ctx, `
		SELECT round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
		       seed_ciphertext, providers_sha256, providers_path,
		       policy_json, opens_at, closes_at, reveal_at,
		       created_at, canceled, finalized_at, winner_job_id, admission_closed_at, automation_sealed_at, automation_publication_at
		FROM competition_round
		WHERE competition_id = $1 AND epoch_number = $2 AND canceled = false AND staging = false
		FOR UPDATE
	`, settings.CompetitionId, epoch))
	if err != nil {
		return nil, err
	}
	if err = requireLegacyCompetitionRound(round); err != nil {
		return nil, err
	}
	return round, nil
}

func countRejectedCandidates(ctx context.Context, tx server.PgTx, roundId server.Id) int {
	var count int
	server.Raise(tx.QueryRow(ctx, `
		SELECT count(*) FROM competition_candidate_review
		WHERE round_id = $1 AND decision = 'rejected'
	`, roundId).Scan(&count))
	return count
}

func roundReadyForCandidateReview(ctx context.Context, tx server.PgTx, round *roundRecord, now time.Time) bool {
	if now.Before(round.ClosesAt) {
		return false
	}
	var active int
	server.Raise(tx.QueryRow(ctx, `
		SELECT count(*) FROM competition_job
		WHERE round_id = $1 AND state IN ('queued', 'running')
	`, round.RoundId).Scan(&active))
	return active == 0
}

func nextCandidateReview(ctx context.Context, tx server.PgTx, roundId server.Id) (*CandidateReviewCandidate, error) {
	candidate, err := scanNextCandidate(tx.QueryRow(ctx, nextCandidateReviewSql, roundId))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return candidate, err
}

func finalizeCandidateReviewRound(
	ctx context.Context,
	tx server.PgTx,
	round *roundRecord,
	winnerJobId *server.Id,
	now time.Time,
) {
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE competition_round
		SET finalized_at = $2, winner_job_id = $3
		WHERE round_id = $1
	`, round.RoundId, now, winnerJobId))
	round.FinalizedAt = &now
	round.WinnerJobId = winnerJobId
	setRoundStatus(round, now)
}

// PrepareCandidateReview seals the evaluation phase for one epoch without
// publishing a statistically significant candidate as the winner. If no
// eligible candidate remains, the epoch is safely finalized with no winner.
// Otherwise the exact next-ranked candidate stays embargoed for operator
// honesty review.
func (self PostgresStore) PrepareCandidateReview(
	ctx context.Context,
	settings *Settings,
	epoch int,
) (state *CandidateReviewState, err error) {
	now := self.nowUtc()
	finalized := false
	var stateErr error
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// server.Tx can rerun the callback; every run starts from empty results.
			state, finalized, stateErr = nil, false, nil
			server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('competition-finalize-v2', 0))`))
			round, scanErr := loadCandidateReviewRound(ctx, tx, settings, epoch)
			if errors.Is(scanErr, pgx.ErrNoRows) {
				stateErr = ErrNotFound
				return
			}
			server.Raise(scanErr)
			rejectedCount := countRejectedCandidates(ctx, tx, round.RoundId)
			if round.FinalizedAt != nil {
				state = candidateReviewState(round, "finalized", rejectedCount)
				return
			}
			if !roundReadyForCandidateReview(ctx, tx, round, now) {
				state = candidateReviewState(round, "evaluating", rejectedCount)
				return
			}
			candidate, candidateErr := nextCandidateReview(ctx, tx, round.RoundId)
			server.Raise(candidateErr)
			if candidate == nil {
				finalizeCandidateReviewRound(ctx, tx, round, nil, now)
				state = candidateReviewState(round, "finalized", rejectedCount)
				finalized = true
				return
			}
			state = candidateReviewState(round, "pending_review", rejectedCount)
			state.Candidate = candidate
		})
	})
	if err == nil && stateErr != nil {
		return nil, stateErr
	}
	if err == nil && finalized {
		competitionRoundEvents.WithLabelValues("finalized").Inc()
	}
	return state, err
}

// RecordCandidateReview appends an authenticated honesty decision for exactly
// the current ranked candidate. Rejections advance in score order. Approval is
// atomic with winner publication, and rejecting the last candidate finalizes
// the epoch with no winner.
func (self PostgresStore) RecordCandidateReview(
	ctx context.Context,
	settings *Settings,
	epoch int,
	decision CandidateReviewDecision,
) (state *CandidateReviewState, err error) {
	decision.Reason = strings.TrimSpace(decision.Reason)
	if err := validateCandidateReviewDecision(decision); err != nil {
		return nil, err
	}
	now := self.nowUtc()
	finalized := false
	var stateErr error
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// server.Tx can rerun the callback; every run starts from empty results.
			state, finalized, stateErr = nil, false, nil
			server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('competition-finalize-v2', 0))`))
			round, scanErr := loadCandidateReviewRound(ctx, tx, settings, epoch)
			if errors.Is(scanErr, pgx.ErrNoRows) {
				stateErr = ErrNotFound
				return
			}
			server.Raise(scanErr)
			if round.FinalizedAt != nil {
				stateErr = ErrConflict
				return
			}
			if !roundReadyForCandidateReview(ctx, tx, round, now) {
				stateErr = ErrReviewNotReady
				return
			}
			candidate, candidateErr := nextCandidateReview(ctx, tx, round.RoundId)
			server.Raise(candidateErr)
			if candidate == nil || candidate.JobId != decision.JobId {
				stateErr = ErrReviewOutOfOrder
				return
			}
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO competition_candidate_review (
					round_id, job_id, candidate_rank, decision, reviewer_id,
					reason, evidence_json, evidence_sha256, reviewed_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7::json, $8, $9)
			`,
				round.RoundId,
				candidate.JobId,
				candidate.Rank,
				decision.Decision,
				decision.ReviewerId,
				decision.Reason,
				string(decision.Evidence),
				decision.EvidenceSha256,
				now,
			))
			rejectedCount := countRejectedCandidates(ctx, tx, round.RoundId)
			if decision.Decision == "approved" {
				winnerJobId := candidate.JobId
				finalizeCandidateReviewRound(ctx, tx, round, &winnerJobId, now)
				state = candidateReviewState(round, "finalized", rejectedCount)
				finalized = true
				return
			}
			next, nextErr := nextCandidateReview(ctx, tx, round.RoundId)
			server.Raise(nextErr)
			if next == nil {
				finalizeCandidateReviewRound(ctx, tx, round, nil, now)
				state = candidateReviewState(round, "finalized", rejectedCount)
				finalized = true
				return
			}
			state = candidateReviewState(round, "pending_review", rejectedCount)
			state.Candidate = next
		})
	})
	if err == nil && stateErr != nil {
		return nil, stateErr
	}
	if err == nil && finalized {
		competitionRoundEvents.WithLabelValues("finalized").Inc()
	}
	return state, err
}

func stagingWinnerForReview(ctx context.Context, tx server.PgTx, settings *Settings, epoch int) (*roundRecord, *CandidateReviewCandidate, error) {
	round, err := scanRound(tx.QueryRow(ctx, `
		SELECT round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
		       seed_ciphertext, providers_sha256, providers_path, policy_json, opens_at, closes_at,
		       reveal_at, created_at, canceled, finalized_at, winner_job_id, admission_closed_at, automation_sealed_at, automation_publication_at
		FROM competition_round
		WHERE competition_id = $1 AND epoch_number = $2 AND staging = true AND canceled = false
		FOR UPDATE
	`, settings.CompetitionId, epoch))
	if err != nil {
		return nil, nil, err
	}
	if round.FinalizedAt == nil || round.WinnerJobId == nil {
		return round, nil, ErrReviewNotReady
	}
	candidate, err := scanNextCandidate(tx.QueryRow(ctx, `
		SELECT 1, job_id, patch_sha256, patch_bytes, submitted_at, score_json
		FROM competition_job
		WHERE round_id = $1 AND job_id = $2 AND state = 'succeeded'
	`, round.RoundId, *round.WinnerJobId))
	return round, candidate, err
}

// Staging approval is retrospective: automatic winner selection remains
// immutable, but its leaderboard entry can be marked approved after a real
// manual review. This does not authorize source promotion.
func (self PostgresStore) PrepareStagingWinnerReview(
	ctx context.Context, settings *Settings, epoch int,
) (state *CandidateReviewState, err error) {
	var stateErr error
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// server.Tx can rerun the callback; every run starts from empty results.
			state, stateErr = nil, nil
			round, candidate, loadErr := stagingWinnerForReview(ctx, tx, settings, epoch)
			if errors.Is(loadErr, pgx.ErrNoRows) {
				stateErr = ErrNotFound
				return
			}
			if errors.Is(loadErr, ErrReviewNotReady) {
				stateErr = loadErr
				return
			}
			server.Raise(loadErr)
			var approved bool
			server.Raise(tx.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM competition_staging_winner_approval WHERE round_id = $1)
			`, round.RoundId).Scan(&approved))
			if approved {
				state = candidateReviewState(round, "finalized", 0)
			} else {
				state = candidateReviewState(round, "pending_review", 0)
				state.Candidate = candidate
			}
		})
	})
	if err == nil && stateErr != nil {
		return nil, stateErr
	}
	return state, err
}

func (self PostgresStore) ApproveStagingWinner(
	ctx context.Context, settings *Settings, epoch int, decision CandidateReviewDecision,
) (state *CandidateReviewState, err error) {
	decision.Reason = strings.TrimSpace(decision.Reason)
	if decision.Decision != "approved" {
		return nil, errors.New("staging winner approval requires an approved decision")
	}
	if err := validateCandidateReviewDecision(decision); err != nil {
		return nil, err
	}
	var stateErr error
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// server.Tx can rerun the callback; every run starts from empty results.
			state, stateErr = nil, nil
			round, candidate, loadErr := stagingWinnerForReview(ctx, tx, settings, epoch)
			if errors.Is(loadErr, pgx.ErrNoRows) {
				stateErr = ErrNotFound
				return
			}
			if errors.Is(loadErr, ErrReviewNotReady) {
				stateErr = loadErr
				return
			}
			server.Raise(loadErr)
			if candidate.JobId != decision.JobId {
				stateErr = ErrReviewOutOfOrder
				return
			}
			var prior bool
			server.Raise(tx.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM competition_staging_winner_approval WHERE round_id = $1)
			`, round.RoundId).Scan(&prior))
			if prior {
				stateErr = ErrConflict
				return
			}
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO competition_staging_winner_approval (
					round_id, job_id, reviewer_id, reason, evidence_json, evidence_sha256, reviewed_at
				) VALUES ($1, $2, $3, $4, $5::json, $6, $7)
			`, round.RoundId, candidate.JobId, decision.ReviewerId, decision.Reason,
				string(decision.Evidence), decision.EvidenceSha256, self.nowUtc()))
			state = candidateReviewState(round, "finalized", 0)
		})
	})
	if err == nil && stateErr != nil {
		return nil, stateErr
	}
	return state, err
}

// RequirePromotionDecision is the final source-promotion interlock. The
// promotion CLI may only carry forward a finalized no-winner epoch or apply the
// exact job that has an append-only approved honesty review.
func (self PostgresStore) RequirePromotionDecision(
	ctx context.Context,
	settings *Settings,
	epoch int,
	winnerJobId *server.Id,
) (candidate *CandidateReviewCandidate, err error) {
	var stateErr error
	err = captureDatabaseError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			var finalizedAt *time.Time
			var recordedWinner *server.Id
			var automationEnabled bool
			scanErr := conn.QueryRow(ctx, `
				SELECT finalized_at, winner_job_id,COALESCE((policy_json->'automation_policy'->>'enabled')::boolean,false)
				FROM competition_round
				WHERE competition_id = $1 AND epoch_number = $2 AND canceled = false AND staging = false
			`, settings.CompetitionId, epoch).Scan(&finalizedAt, &recordedWinner, &automationEnabled)
			if errors.Is(scanErr, pgx.ErrNoRows) {
				stateErr = ErrNotFound
				return
			}
			server.Raise(scanErr)
			if automationEnabled {
				stateErr = ErrUnsupportedDecisionMode
				return
			}
			if finalizedAt == nil {
				stateErr = ErrReviewNotReady
				return
			}
			if winnerJobId == nil {
				if recordedWinner != nil {
					stateErr = ErrConflict
				}
				return
			}
			if recordedWinner == nil || *recordedWinner != *winnerJobId {
				stateErr = ErrConflict
				return
			}
			candidate, scanErr = scanNextCandidate(conn.QueryRow(ctx, `
				SELECT review.candidate_rank, job.job_id, job.patch_sha256,
				       job.patch_bytes, job.submitted_at, job.score_json
				FROM competition_candidate_review AS review
				JOIN competition_job AS job ON job.job_id = review.job_id
				JOIN competition_round AS round ON round.round_id = review.round_id
				WHERE round.competition_id = $1 AND round.epoch_number = $2 AND round.staging = false
				  AND review.job_id = $3 AND review.decision = 'approved'
			`, settings.CompetitionId, epoch, *winnerJobId))
			if errors.Is(scanErr, pgx.ErrNoRows) {
				stateErr = ErrConflict
				return
			}
			server.Raise(scanErr)
		})
	})
	if err == nil && stateErr != nil {
		return nil, stateErr
	}
	return candidate, err
}

func (self PostgresStore) Leaderboards(
	ctx context.Context,
	settings *Settings,
	includeStaging bool,
) (result *SeasonLeaderboardResult, err error) {
	result = &SeasonLeaderboardResult{CompetitionId: settings.CompetitionId, Epochs: []LeaderboardResult{}}
	err = captureDatabaseError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			rows, queryErr := conn.Query(ctx, `
				SELECT round_id, epoch_number, staging, finalized_at, winner_job_id
				FROM competition_round
				WHERE competition_id = $1 AND canceled = false AND finalized_at IS NOT NULL
				  AND (staging = false OR $3)
				  AND (
				      (staging = false AND reveal_at <= $2) OR
				      (staging = true AND COALESCE(admission_closed_at, closes_at) <= $2)
				  )
				ORDER BY staging, epoch_number
			`, settings.CompetitionId, self.nowUtc(), includeStaging)
			server.WithPgResult(rows, queryErr, func() {
				for rows.Next() {
					var board LeaderboardResult
					server.Raise(rows.Scan(
						&board.RoundId,
						&board.Epoch,
						&board.Staging,
						&board.FinalizedAt,
						&board.WinnerJobId,
					))
					board.CompetitionId = settings.CompetitionId
					board.Status = "finalized"
					board.Entries = []LeaderboardEntry{}
					result.Epochs = append(result.Epochs, board)
				}
			})
			for boardIndex := range result.Epochs {
				board := &result.Epochs[boardIndex]
				jobRows, jobsErr := conn.Query(ctx, `
					SELECT job.job_id, job.patch_sha256, job.submitted_at,
					       job.score_json, count(principal.principal_id),
					       CASE WHEN staging_approval.job_id IS NOT NULL THEN 'approved'
					            ELSE COALESCE(review.decision, 'not_reviewed') END
					FROM competition_job AS job
					JOIN competition_job_principal AS principal ON principal.job_id = job.job_id
					LEFT JOIN competition_candidate_review AS review
					  ON review.round_id = job.round_id AND review.job_id = job.job_id
					LEFT JOIN competition_staging_winner_approval AS staging_approval
					  ON staging_approval.round_id = job.round_id AND staging_approval.job_id = job.job_id
					WHERE job.round_id = $1 AND job.state = 'succeeded'
					GROUP BY job.job_id, review.decision, staging_approval.job_id
					ORDER BY CASE WHEN NOT EXISTS (
					             SELECT 1 FROM competition_round_baseline WHERE round_id = $1
					         ) THEN (job.score_json->>'normalized_score')::numeric END DESC,
					         (job.score_json->>'raw_score')::numeric ASC,
					         job.submitted_at, job.job_id
				`, board.RoundId)
				server.WithPgResult(jobRows, jobsErr, func() {
					for jobRows.Next() {
						var entry LeaderboardEntry
						var scoreBytes []byte
						server.Raise(jobRows.Scan(
							&entry.JobId, &entry.PatchSha256, &entry.SubmittedAt,
							&scoreBytes, &entry.SubmitterCount, &entry.HonestyReview,
						))
						server.Raise(json.Unmarshal(scoreBytes, &entry.Score))
						server.Raise(validateScore(&entry.Score))
						entry.Rank = len(board.Entries) + 1
						entry.Winner = board.WinnerJobId != nil && *board.WinnerJobId == entry.JobId
						board.Entries = append(board.Entries, entry)
					}
				})
			}
		})
	})
	return result, err
}

func scanRound(row pgx.Row) (*roundRecord, error) {
	round := &roundRecord{}
	var policy []byte
	err := row.Scan(
		&round.RoundId, &round.CompetitionId, &round.Epoch, &round.Staging, &round.WorkloadCommitment,
		&round.SeedNonce, &round.SeedCiphertext, &round.ProvidersSha256,
		&round.ProvidersPath, &policy, &round.OpensAt,
		&round.ClosesAt, &round.RevealAt, &round.CreatedAt, &round.Canceled,
		&round.FinalizedAt, &round.WinnerJobId, &round.AdmissionClosedAt,
		&round.AutomationSealedAt, &round.AutomationPublicationAt,
	)
	round.PolicyJson = policy
	round.ScoreSchema = ScoreSchema
	return round, err
}

func setRoundStatus(round *roundRecord, now time.Time) {
	switch {
	case round.Canceled:
		round.Status = "canceled"
	case round.AutomationSealedAt != nil:
		round.Status = "sealed"
	case now.Before(round.OpensAt):
		round.Status = "scheduled"
	case round.AdmissionClosedAt == nil && now.Before(round.ClosesAt):
		round.Status = "open"
	case round.FinalizedAt == nil:
		round.Status = "grading"
	case now.Before(round.RevealAt):
		round.Status = "finalized"
	default:
		round.Status = "finalized"
	}
}

func cacheKey(roundId server.Id, patch []byte) string {
	h := sha256.New()
	h.Write([]byte("urnetwork-sim-latency-cache-v1\x00"))
	h.Write(roundId.Bytes())
	h.Write(patch)
	return hex.EncodeToString(h.Sum(nil))
}

// Bounds the retained admission copy of one submission. The upload holds no
// transaction or lock, so the bound limits only its own submitter's wait; it
// stays under the api's 30 s write timeout so the refusal still gets answered.
const defaultSubmissionArchiveTimeout = 15 * time.Second

// Admits one canonical patch for a round as a new job, or as a cache hit on the
// job that already holds the same bytes. Every decision is made under the
// global submit lock with the round row shared, so admissions serialize with
// each other and with closing, replacing and finalizing the round.
//
// The retained admission copy is written ahead of the queue row: a job never
// commits without its authenticated artifact. The upload runs between two
// admission passes with no transaction or lock held, so a slow or hung object
// store delays only its own submission. The first pass writes nothing when a
// new job is needed, so cache hits and refusals never upload; the second
// rechecks everything with the artifact in hand and commits the job, or ends
// as a cache hit when an identical submission committed first. The window is
// judged at receipt time, so a slow upload does not make an on-time submission
// late, but a round that stopped admitting while the upload ran refuses it.
//
// A failed upload, including one cut off by the timeout, refuses the
// submission with nothing written (the service answers a retriable 503
// enqueue_failed). An upload whose admission is refused or fails afterwards
// leaves only a retention-bounded version under its content-addressed key,
// which a resubmission writes again.
func (self PostgresStore) Enqueue(
	ctx context.Context,
	settings *Settings,
	roundId server.Id,
	patch *CanonicalPatch,
	principalId string,
	apiImageDigest string,
) (job *queuedJob, cacheHit bool, err error) {
	if _, identityErr := validateRuntimeImageDigest(apiImageDigest); identityErr != nil {
		return nil, false, identityErr
	}
	if settings == nil || settings.artifactArchive == nil {
		return nil, false, errors.New("competition submission archive is unavailable")
	}
	now := self.nowUtc()
	key := cacheKey(roundId, patch.Bytes)
	var submissionArtifact *retainedArtifact
	var stateErr error
	archiveRequired := false
	archiveSettings := settings
	// One admission pass. server.Tx can rerun the callback, so every run starts
	// from empty results.
	admit := func() error {
		return captureDatabaseError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				job, cacheHit, stateErr, archiveRequired = nil, false, nil, false
				archiveSettings = settings
				if settings.AutomationPolicy.Enabled {
					automationScopeLockInTx(ctx, tx, settings)
				}
				server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('competition-submit-v1', 0))`))
				round, scanErr := scanRound(tx.QueryRow(ctx, `
					SELECT round_id, competition_id, epoch_number, staging, workload_commitment, seed_nonce,
					       seed_ciphertext, providers_sha256, providers_path,
					       policy_json, opens_at, closes_at, reveal_at,
					       created_at, canceled, finalized_at, winner_job_id, admission_closed_at, automation_sealed_at, automation_publication_at
					FROM competition_round WHERE round_id = $1 FOR SHARE
				`, roundId))
				if errors.Is(scanErr, pgx.ErrNoRows) || round.CompetitionId != settings.CompetitionId {
					stateErr = ErrNotFound
					return
				}
				server.Raise(scanErr)
				// The upload can end after the receipt time, and production
				// finalization does not close admission, so a finalized round refuses.
				if round.Canceled || round.FinalizedAt != nil || round.AutomationSealedAt != nil || !submissionWithinEpoch(round, now) {
					stateErr = ErrRoundClosed
					return
				}
				if roundUsesAutomation(round) {
					server.Raise(ensureAutomationNotHeldInTx(ctx, tx, settings, "admission"))
					server.Raise(ensureAutomationRoundValidInTx(ctx, tx, round.RoundId))
					if !settings.AutomationPolicy.Enabled {
						stateErr = ErrAutomationDisabled
						return
					}
					policy, policyErr := decodeRoundPolicySnapshot(round.PolicyJson)
					server.Raise(policyErr)
					canonical, patchErr := ValidateAndCanonicalizePatch(string(patch.Bytes), policy.PatchPolicy)
					if patchErr != nil {
						panic(patchErr)
					}
					if canonical.Sha256 != patch.Sha256 || !bytes.Equal(canonical.Bytes, patch.Bytes) {
						panic(ErrConflict)
					}
					frozenArchive := *settings
					frozenArchive.PatchPolicy = policy.PatchPolicy
					archiveSettings = &frozenArchive
					if policy.AutomationPolicy.Environment != settings.AutomationPolicy.Environment || policy.AutomationPolicy.SeasonId != settings.AutomationPolicy.SeasonId || policy.AutomationPolicy.Staging != round.Staging || round.Staging != settings.AutomationPolicy.Staging {
						stateErr = ErrConflict
						return
					}
					// The same scope lock serializes hold release against BOTH
					// admission passes, including the pass after retained upload.
					server.Raise(checkCompetitionIntakeAdmission(ctx, tx, settings, round, now))
					if policy.AutomationPolicy.RepeatRewardPolicy == "exclude_exact_identity" {
						duplicate, checkErr := automationRewardDuplicateInTx(ctx, tx, settings, *policy.AutomationPolicy, patch.Sha256)
						server.Raise(checkErr)
						if duplicate {
							stateErr = ErrConflict
							return
						}
					}
				}
				job, scanErr = scanJob(tx.QueryRow(ctx, jobSelect+` WHERE j.cache_key = $1`, key), true, self.nowUtc())
				if scanErr == nil {
					cacheHit = true
					addPrincipal(ctx, tx, job.JobId, principalId, now)
					appendEvent(ctx, tx, job.JobId, now, "cache_hit", principalId, map[string]any{
						"cache_key": key, "api_image_digest": apiImageDigest,
					})
					return
				}
				if !errors.Is(scanErr, pgx.ErrNoRows) {
					server.Raise(scanErr)
				}
				if submissionArtifact == nil {
					// The upload must hold neither this transaction nor the lock.
					archiveRequired = true
					return
				}
				jobId := server.NewId()
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO competition_job (
						job_id, round_id, patch_bytes, patch_sha256, cache_key, state,
						submitted_at, available_at, artifact_retain_until, api_image_digest
					) VALUES ($1, $2, $3, $4, $5, 'queued', $6, $6, $7, $8)
				`, jobId, roundId, patch.Bytes, patch.Sha256, key, now, settings.RetainUntil, apiImageDigest))
				addPrincipal(ctx, tx, jobId, principalId, now)
				appendEvent(ctx, tx, jobId, now, "submitted", principalId, map[string]any{
					"round_id": roundId.String(), "patch_sha256": patch.Sha256, "cache_key": key,
					"api_image_digest": apiImageDigest, "submission_artifact": submissionArtifact,
				})
				job, scanErr = scanJob(tx.QueryRow(ctx, jobSelect+` WHERE j.job_id = $1`, jobId), true, self.nowUtc())
				server.Raise(scanErr)
			})
		})
	}
	err = admit()
	if err == nil && archiveRequired {
		archiveTimeout := self.submissionArchiveTimeout
		if archiveTimeout <= 0 {
			archiveTimeout = defaultSubmissionArchiveTimeout
		}
		archiveCtx, archiveCancel := context.WithTimeout(ctx, archiveTimeout)
		submissionArtifact, err = settings.artifactArchive.ArchiveSubmission(archiveCtx, archiveSettings, roundId, patch)
		archiveCancel()
		if err != nil {
			select {
			case <-ctx.Done():
				// The caller went away; its own cancellation is not an archive fault.
			default:
				glog.Warningf("[competition]submission archive failed round=%s patch_sha256=%s: %s\n", roundId, patch.Sha256, err)
			}
			return nil, false, fmt.Errorf("archive competition submission: %w", err)
		}
		// With the artifact in hand the second pass never asks for another.
		err = admit()
	}
	if err == nil && stateErr != nil {
		err = stateErr
	}
	if err == nil && job != nil && job.State == "queued" {
		err = enqueueCompetitionJob(ctx, settings, job.JobId)
	}
	return job, cacheHit, err
}

const jobSelect = `
	SELECT j.job_id, j.round_id, j.patch_sha256, j.state, j.submitted_at,
	       j.started_at, j.completed_at, j.cache_key, j.score_json,
	       j.eval_error_json, j.patch_bytes, j.attempt_count, COALESCE(j.lease_owner, ''),
	       j.lease_expires_at, j.api_image_digest, COALESCE(j.worker_image_digest, ''),
	       j.evaluation_cycle,j.cycle_attempt_offset,j.cycle_started_at,
	       CASE WHEN j.evaluation_cycle=2 THEN to_jsonb(j)->'second_recovery_receipt_json'
	        ELSE (SELECT receipt_json FROM competition_job_reevaluation recovery WHERE recovery.job_id=j.job_id) END,
	       COALESCE(j.executor_host_id,''),COALESCE(j.executor_slot_id,0),COALESCE(j.executor_fencing_token,0),j.execution_deadline_at,
	       r.competition_id, r.workload_commitment, r.seed_nonce,
	       r.seed_ciphertext, r.providers_sha256, r.providers_path,
	       r.policy_json, r.opens_at, r.closes_at,
	       r.reveal_at, r.created_at, r.canceled, r.epoch_number,
	       r.staging, r.finalized_at, r.winner_job_id, r.admission_closed_at, r.automation_sealed_at, r.automation_publication_at
	FROM competition_job j JOIN competition_round r ON r.round_id = j.round_id
`

func scanJob(row pgx.Row, includePatch bool, now time.Time) (*queuedJob, error) {
	job := &queuedJob{}
	var scoreJson, errorJson, policyJson, reevaluationJson []byte
	err := row.Scan(
		&job.JobId, &job.RoundId, &job.PatchSha256, &job.State,
		&job.SubmittedAt, &job.StartedAt, &job.CompletedAt, &job.CacheKey,
		&scoreJson, &errorJson, &job.Patch, &job.AttemptCount, &job.LeaseOwner,
		&job.LeaseExpiresAt, &job.ApiImageDigest, &job.WorkerImageDigest,
		&job.EvaluationCycle, &job.CycleAttemptOffset, &job.CycleStartedAt, &reevaluationJson,
		&job.ExecutorHostId, &job.SlotId, &job.SlotFencingToken, &job.ExecutionDeadline,
		&job.Round.CompetitionId,
		&job.Round.WorkloadCommitment, &job.Round.SeedNonce,
		&job.Round.SeedCiphertext, &job.Round.ProvidersSha256,
		&job.Round.ProvidersPath, &policyJson, &job.Round.OpensAt,
		&job.Round.ClosesAt, &job.Round.RevealAt, &job.Round.CreatedAt,
		&job.Round.Canceled, &job.Round.Epoch, &job.Round.Staging, &job.Round.FinalizedAt,
		&job.Round.WinnerJobId, &job.Round.AdmissionClosedAt,
		&job.Round.AutomationSealedAt, &job.Round.AutomationPublicationAt,
	)
	if err != nil {
		return nil, err
	}
	job.Round.RoundId = job.RoundId
	job.Staging = job.Round.Staging
	job.Round.ScoreSchema = ScoreSchema
	job.Round.PolicyJson = policyJson
	if job.EvaluationCycle > 0 {
		var receipt model.CompetitionJobReevaluationReceipt
		if err := decodeFailureEvidenceJson(reevaluationJson, &receipt); err != nil {
			return nil, err
		}
		if receipt.Cycle != job.EvaluationCycle || receipt.AttemptOffset != job.CycleAttemptOffset || receipt.JobId != job.JobId ||
			receipt.RoundId != job.RoundId || receipt.PatchSha256 != job.PatchSha256 || job.EvaluationCycle == 2 && len(receipt.DistributedProof) != 0 {
			return nil, ErrConflict
		}
		receipt.StartedAt = job.CycleStartedAt
		if err := model.ValidateCompetitionJobReevaluationCycle(&receipt.CompetitionJobReevaluationCycle); err != nil {
			return nil, err
		}
		job.Reevaluation = &receipt.CompetitionJobReevaluationCycle
	} else if len(reevaluationJson) != 0 {
		return nil, ErrConflict
	}
	job.EvaluatorImageDigest, err = evaluatorImageDigestFromPolicy(policyJson)
	if err != nil {
		return nil, err
	}
	setRoundStatus(&job.Round, now)
	job.Score, err = decodeNullableJson[ScoreResult](scoreJson)
	if err != nil {
		return nil, fmt.Errorf("decode stored score: %w", err)
	}
	job.EvalError, err = decodeNullableJson[CompetitionError](errorJson)
	if err != nil {
		return nil, fmt.Errorf("decode stored evaluation error: %w", err)
	}
	if !includePatch {
		job.Patch = nil
	}
	return job, nil
}

// Only a complete row represents the append-only round control. Absence and
// partial scan failures return nil, never an allocated but unusable identity.
func scanRoundBaseline(row pgx.Row) (*roundBaselineRecord, error) {
	baseline := &roundBaselineRecord{}
	err := row.Scan(
		&baseline.RoundId,
		&baseline.Json,
		&baseline.Sha256,
		&baseline.SourceJobId,
		&baseline.SourceAttempt,
		&baseline.SourceArtifactManifestSha256,
		&baseline.BaseSha,
		&baseline.ProvidersSha256,
		&baseline.EvaluatorImageDigest,
		&baseline.ScorerVersion,
		&baseline.HardwareId,
		&baseline.HostQualificationSha256,
		&baseline.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return baseline, nil
}

func (self PostgresStore) GetJob(ctx context.Context, settings *Settings, jobId server.Id, principal *Principal) (job *queuedJob, err error) {
	if !competitionScorePrincipalAllowed(principal, false) {
		return nil, ErrNotFound
	}
	var stateErr error
	err = captureDatabaseError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			query := jobSelect + ` WHERE j.job_id = $1 AND r.competition_id = $2`
			args := []any{jobId, settings.CompetitionId}
			if principal.Role != "operator" {
				query += ` AND EXISTS (SELECT 1 FROM competition_job_principal p WHERE p.job_id = j.job_id AND p.principal_id = $3)`
				args = append(args, principal.Id)
			}
			job, err = scanJob(conn.QueryRow(ctx, query, args...), false, self.nowUtc())
			if errors.Is(err, pgx.ErrNoRows) {
				stateErr = ErrNotFound
				return
			}
			server.Raise(err)
		})
	})
	if err == nil && stateErr != nil {
		err = stateErr
	}
	return job, err
}

func (self PostgresStore) Readiness(ctx context.Context, settings *Settings) (checks map[string]bool, err error) {
	settings, err = self.competitionReadinessExecutionSettings(ctx, settings)
	if err != nil {
		return nil, err
	}
	checks = map[string]bool{
		"configuration":                true,
		"frozen_policy":                true,
		"retention_window":             !settings.RetainUntil.Before(settings.SeasonEndsAt),
		"database":                     false,
		"fifo_slot":                    false,
		"queue_admission":              true,
		"authoritative_evaluator_host": false,
		"artifact_storage":             false,
		"host_rebaseline":              false,
	}
	err = captureDatabaseError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			var one int
			server.Raise(conn.QueryRow(ctx, `SELECT 1`).Scan(&one))
			checks["database"] = one == 1
			var slots int
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM competition_worker_slot WHERE slot_id = 1`).Scan(&slots))
			checks["fifo_slot"] = slots == 1
			hosts, artifactHosts, rebaselineHosts, hostErr := readCompetitionReadinessHosts(ctx, conn, settings, self.nowUtc())
			server.Raise(hostErr)
			checks["authoritative_evaluator_host"] = 1 <= hosts
			checks["artifact_storage"] = 1 <= artifactHosts
			checks["host_rebaseline"] = 1 <= rebaselineHosts
		})
	})
	if err == nil {
		checks["queue_admission"] = checkCompetitionFifo(ctx, settings) == nil
	}
	return checks, err
}

func (self PostgresStore) RegisterHost(ctx context.Context, settings *Settings, selfCheck HostSelfCheck) error {
	bytes, err := json.Marshal(selfCheck)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(bytes)
	eligible := selfCheck.Eligible(settings)
	observation := newCompetitionHostHeartbeatObservation()
	return observation.capture(func() {
		server.Db(ctx, func(conn server.PgConn) {
			observation.callbackEntered = true
			server.RaisePgResult(conn.Exec(ctx, `
				INSERT INTO competition_evaluator_host (
					host_id, hardware_id, image_digest, self_check_json,
					self_check_sha256, eligible, heartbeat_at
				) VALUES ($1, $2, $3, $4::jsonb, $5, $6, $7)
				ON CONFLICT (host_id) DO UPDATE SET
					hardware_id = EXCLUDED.hardware_id,
					image_digest = EXCLUDED.image_digest,
					self_check_json = EXCLUDED.self_check_json,
					self_check_sha256 = EXCLUDED.self_check_sha256,
					eligible = EXCLUDED.eligible,
					heartbeat_at = EXCLUDED.heartbeat_at
			`, selfCheck.HostId, selfCheck.HardwareId, selfCheck.ImageDigest,
				string(bytes), hex.EncodeToString(digest[:]), eligible, self.nowUtc()))
		}, server.OptReadWrite(), &observation.phase, &observation.timing, &observation.acquire, observation.read)
	})
}

// A scanned candidate becomes a claim only after both authority updates commit.
// Any failed or rolled-back transaction returns no job to its caller.
func (self PostgresStore) Claim(ctx context.Context, settings *Settings, workerId string, workerImageDigest string) (job *queuedJob, err error) {
	if _, identityErr := validateRuntimeImageDigest(workerImageDigest); identityErr != nil {
		return nil, identityErr
	}
	if settings.AutomationPolicy.Enabled && !model.SupportsCompetitionAutomationCapability(settings.AutomationPolicy.RequiredApiCapability) {
		return nil, ErrUnsupportedDecisionMode
	}
	if competitionDistributedEnabled(settings) {
		return self.claimDistributedCompetitionJob(ctx, settings, workerId, workerImageDigest)
	}
	now := self.nowUtc()
	leaseUntil := now.Add(time.Duration(settings.WorkerLeaseSeconds) * time.Second)

	if _, signalErr := self.dequeueSignal(ctx, settings); signalErr != nil {
		glog.Warningf(
			"[competition]Redis FIFO dequeue failed; falling back to authoritative PostgreSQL order: %s\n",
			signalErr,
		)
	}
	discarded := []server.Id{}
	var stateErr error
	discardError, marshalErr := json.Marshal(submissionError(
		"outside_epoch_window",
		"submission timestamp is outside the epoch admission window",
	))
	if marshalErr != nil {
		return nil, marshalErr
	}
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// server.Tx can rerun the callback; every run starts from empty results.
			job, discarded, stateErr = nil, []server.Id{}, nil
			if settings.AutomationPolicy.Enabled {
				automationScopeLockInTx(ctx, tx, settings)
				if settings.automationLease != nil {
					server.Raise(self.requireAutomationLeaseInTx(ctx, tx, settings, *settings.automationLease))
				}
				if holdErr := ensureAutomationNotHeldInTx(ctx, tx, settings, "evaluation"); holdErr != nil {
					if holdErr == ErrAutomationHeld {
						stateErr = ErrAutomationHeld
						return
					}
					server.Raise(holdErr)
				}
				server.RaisePgResult(tx.Exec(ctx, `SET LOCAL urnetwork.competition_v2_worker = 'on'`))
			}
			var slotWorker *string
			var slotJob *server.Id
			var slotLease *time.Time
			server.Raise(tx.QueryRow(ctx, `
				SELECT worker_id, job_id, lease_expires_at
				FROM competition_worker_slot WHERE slot_id = 1 FOR UPDATE
			`).Scan(&slotWorker, &slotJob, &slotLease))

			if slotWorker != nil && slotLease != nil && now.Before(*slotLease) {
				return
			}
			cleared, clearError := self.clearExpiredCompetitionRecoverySlotInTx(ctx, tx, settings, slotJob)
			server.Raise(clearError)
			if cleared {
				slotWorker, slotJob, slotLease = nil, nil, nil
			}
			rows, queryErr := tx.Query(ctx, `
				UPDATE competition_job AS job
				SET state = 'failed', completed_at = $2,
				    eval_error_json = $3::jsonb,
				    lease_owner = NULL, lease_expires_at = NULL
				FROM competition_round AS round
				WHERE job.round_id = round.round_id
				  AND round.competition_id = $1
				  AND ($4::uuid IS NULL OR round.round_id=$4)
				  AND (NOT COALESCE((round.policy_json->'automation_policy'->>'enabled')::boolean,false) OR $5)
				  AND job.state = 'queued'
				  AND (job.submitted_at < round.opens_at OR round.closes_at <= job.submitted_at)
				RETURNING job.job_id
			`, settings.CompetitionId, now, string(discardError), optionalAutomationRoundId(settings), settings.automationLease != nil)
			server.WithPgResult(rows, queryErr, func() {
				for rows.Next() {
					var jobId server.Id
					server.Raise(rows.Scan(&jobId))
					discarded = append(discarded, jobId)
				}
			})
			for _, jobId := range discarded {
				appendEvent(ctx, tx, jobId, now, "discarded_outside_epoch", workerId, map[string]any{
					"reason": "submitted_at_outside_start_end",
				})
			}
			row := tx.QueryRow(ctx, jobSelect+`
				WHERE (
				        (j.state = 'queued' AND j.available_at <= $1) OR
				        (j.state = 'running' AND j.lease_expires_at <= $1)
				      )
			  AND r.canceled = false
			  AND r.opens_at <= $1
				  AND r.opens_at <= j.submitted_at
				  AND j.submitted_at < r.closes_at
				  AND r.finalized_at IS NULL
				  AND r.automation_sealed_at IS NULL
				  AND (NOT COALESCE((r.policy_json->'automation_policy'->>'enabled')::boolean,false) OR $2)
				  AND (NOT COALESCE((r.policy_json->'automation_policy'->>'enabled')::boolean,false) OR (
				       r.competition_id=$3 AND r.policy_json->'automation_policy'->>'environment'=$4
				       AND r.policy_json->'automation_policy'->>'season_id'=$5
				       AND r.staging=$8 AND COALESCE((r.policy_json->'automation_policy'->>'staging')::boolean,false)=$8
				       AND r.policy_json->'automation_policy'->>'required_api_capability'=$6))
				  AND ($7::uuid IS NULL OR r.round_id=$7)
				ORDER BY j.submitted_at, j.job_id
				LIMIT 1 FOR UPDATE OF j SKIP LOCKED
			`, now, settings.AutomationPolicy.Enabled, settings.CompetitionId, settings.AutomationPolicy.Environment, settings.AutomationPolicy.SeasonId, settings.AutomationPolicy.RequiredApiCapability, optionalAutomationRoundId(settings), settings.AutomationPolicy.Staging)
			var scanErr error
			job, scanErr = scanJob(row, true, self.nowUtc())
			if errors.Is(scanErr, pgx.ErrNoRows) {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE competition_worker_slot SET worker_id = NULL, job_id = NULL,
					lease_expires_at = NULL, heartbeat_at = $1 WHERE slot_id = 1
				`, now))
				job = nil
				return
			}
			server.Raise(scanErr)
			if roundUsesAutomation(&job.Round) {
				_, policyErr := settingsForFrozenRound(settings, &job.Round)
				server.Raise(policyErr)
				if settings.automationLease == nil || settings.automationRoundId != job.RoundId {
					panic(ErrLeaseLost)
				}
				server.Raise(ensureAutomationRoundValidInTx(ctx, tx, job.RoundId))
			}
			baseline, baselineErr := scanRoundBaseline(tx.QueryRow(ctx, `
				SELECT round_id, baseline_json, baseline_sha256, source_job_id,
				       source_attempt, source_artifact_manifest_sha256, base_sha,
				       providers_sha256, evaluator_image_digest, scorer_version,
				       hardware_id, host_qualification_sha256, created_at
				FROM competition_round_baseline WHERE round_id = $1
			`, job.RoundId))
			if baselineErr == nil {
				// Evaluate authenticates the baseline against the round it
				// froze before any use, and refuses a job whose round no
				// longer matches the released evaluator with its typed round
				// policy error. A claim that checked it against this process
				// would instead raise for the oldest job on every claim.
				job.RoundBaseline = baseline
			} else if !errors.Is(baselineErr, pgx.ErrNoRows) {
				server.Raise(baselineErr)
			}
			if settings.roundBaselinePreparation != nil {
				allowed, gateErr := self.allowPreparedRoundBaselineClaimInTx(ctx, tx, settings, job, job.RoundBaseline)
				if gateErr != nil {
					job = nil
				}
				server.Raise(gateErr)
				if !allowed {
					job = nil
					return
				}
			}
			allowed, gateErr := competitionIntakeFirstCandidateClaimInTx(ctx, tx, settings, job.RoundId)
			server.Raise(gateErr)
			if !allowed {
				job = nil
				return
			}
			if job.EvaluationCycle > 0 && (job.Reevaluation == nil || workerImageDigest != job.Reevaluation.FixedWorkerImageDigest) {
				panic(ErrLeaseLost)
			}
			server.Raise(setCompetitionJobAuthorityInTx(ctx, tx, job.JobId, job.EvaluationCycle, job.AttemptCount))
			jobUpdate, updateErr := tx.Exec(ctx, `
				UPDATE competition_job SET state = 'running', started_at = COALESCE(started_at, $2),
					cycle_started_at=CASE WHEN evaluation_cycle>0 THEN COALESCE(cycle_started_at,$2) ELSE cycle_started_at END,
					lease_owner = $3, lease_expires_at = $4, attempt_count = attempt_count + 1,
					worker_image_digest = $5
				WHERE job_id = $1
			`, job.JobId, now, workerId, leaseUntil, workerImageDigest)
			server.Raise(updateErr)
			if jobUpdate.RowsAffected() != 1 {
				panic(ErrLeaseLost)
			}
			server.Raise(setCompetitionJobAuthorityInTx(ctx, tx, job.JobId, job.EvaluationCycle, job.AttemptCount+1))
			slotUpdate, updateErr := tx.Exec(ctx, `
				UPDATE competition_worker_slot SET worker_id = $1, job_id = $2,
					lease_expires_at = $3, heartbeat_at = $4 WHERE slot_id = 1
			`, workerId, job.JobId, leaseUntil, now)
			server.Raise(updateErr)
			if slotUpdate.RowsAffected() != 1 {
				panic(ErrLeaseLost)
			}
			appendEvent(ctx, tx, job.JobId, now, "claimed", workerId, map[string]any{
				"attempt": job.AttemptCount + 1, "worker_image_digest": workerImageDigest,
			})
			job.State = "running"
			job.AttemptCount++
			if job.EvaluationCycle > 0 && job.CycleStartedAt == nil {
				job.CycleStartedAt = &now
				job.Reevaluation.StartedAt = &now
			}
			job.LeaseOwner = workerId
			job.LeaseExpiresAt = &leaseUntil
			job.WorkerImageDigest = workerImageDigest
			if job.StartedAt == nil {
				job.StartedAt = &now
			}
		})
	})
	if err != nil {
		return nil, err
	}
	if stateErr != nil {
		return nil, stateErr
	}
	for _, jobId := range discarded {
		if removeErr := removeCompetitionJobSignal(ctx, settings, jobId); removeErr != nil {
			glog.Infof("[competition]discarded FIFO signal cleanup failed job=%s: %s\n", jobId, removeErr)
		}
	}
	return job, nil
}

// Lock both existing authorities before reading the renewal clock. Expired or
// mismatched ownership rolls back the whole transaction, including either update.
func (self PostgresStore) Heartbeat(ctx context.Context, settings *Settings, workerId string, jobId server.Id) error {
	slotTable, slotId := competitionExecutionSlotTable(settings), competitionExecutorSlotId(settings)
	return captureCompetitionHeartbeatDatabase(ctx, func(observation *competitionHeartbeatDatabaseObservation) {
		if settings.AutomationPolicy.Enabled && settings.automationLease != nil && self.beforeLeaseRowLockForTest == nil {
			observation.sqlShape, observation.sqlValid = competitionHeartbeatLegacySlotShape, true
			if competitionDistributedEnabled(settings) {
				observation.sqlShape = competitionHeartbeatDistributedSlotShape
			}
		}
		server.Tx(ctx, func(tx server.PgTx) {
			tx = observation.beginCallback(tx)
			if settings.AutomationPolicy.Enabled {
				observation.enterStep(competitionHeartbeatDatabaseScopeLock)
				automationScopeLockInTx(ctx, tx, settings)
			}
			var slotLease, jobLease time.Time
			var actualRoundId server.Id
			var evaluationCycle, attempts int
			observation.enterStep(competitionHeartbeatDatabaseSlotLock)
			if self.beforeLeaseRowLockForTest != nil {
				self.beforeLeaseRowLockForTest("worker_slot")
			}
			var loadError error
			if competitionDistributedEnabled(settings) {
				loadError = tx.QueryRow(ctx, `SELECT lease_expires_at FROM `+slotTable+`
				 WHERE slot_id=$3 AND worker_id=$1 AND job_id=$2 AND lease_expires_at IS NOT NULL FOR UPDATE`, workerId, jobId, slotId).Scan(&slotLease)
			} else {
				loadError = tx.QueryRow(ctx, `SELECT lease_expires_at FROM competition_worker_slot
				 WHERE slot_id=1 AND worker_id=$1 AND job_id=$2 AND lease_expires_at IS NOT NULL FOR UPDATE`, workerId, jobId).Scan(&slotLease)
			}
			if errors.Is(loadError, pgx.ErrNoRows) {
				panic(ErrLeaseLost)
			}
			server.Raise(loadError)
			observation.enterStep(competitionHeartbeatDatabaseJobLock)
			if self.beforeLeaseRowLockForTest != nil {
				self.beforeLeaseRowLockForTest("job")
			}
			loadError = tx.QueryRow(ctx, `SELECT lease_expires_at,round_id,evaluation_cycle,attempt_count FROM competition_job
			 WHERE job_id=$1 AND state='running' AND lease_owner=$2 AND lease_expires_at IS NOT NULL FOR UPDATE`, jobId, workerId).Scan(&jobLease, &actualRoundId, &evaluationCycle, &attempts)
			if errors.Is(loadError, pgx.ErrNoRows) {
				panic(ErrLeaseLost)
			}
			server.Raise(loadError)
			observation.enterStep(competitionHeartbeatDatabaseJobAuthority)
			server.Raise(requireCompetitionJobAuthorityInTx(ctx, tx, jobId, evaluationCycle, attempts))
			server.Raise(requireCompetitionExecutorAuthorityInTx(ctx, tx, settings, jobId))
			if settings.AutomationPolicy.Enabled {
				if settings.automationLease != nil {
					observation.enterStep(competitionHeartbeatDatabaseSupervisorAuthority)
					server.Raise(self.requireAutomationLeaseInTx(ctx, tx, settings, *settings.automationLease))
					if actualRoundId != settings.automationRoundId {
						panic(ErrLeaseLost)
					}
				}
				observation.enterStep(competitionHeartbeatDatabaseWorkerMode)
				server.RaisePgResult(tx.Exec(ctx, `SET LOCAL urnetwork.competition_v2_worker = 'on'`))
			}
			observation.enterStep(competitionHeartbeatDatabaseClockCheck)
			now := self.nowUtc()
			if !now.Before(slotLease) || !now.Before(jobLease) {
				panic(ErrLeaseLost)
			}
			leaseUntil := now.Add(time.Duration(settings.WorkerLeaseSeconds) * time.Second)
			updateJob := func() {
				observation.enterStep(competitionHeartbeatDatabaseJobUpdate)
				result, err := tx.Exec(ctx, `
					UPDATE competition_job SET lease_expires_at = $3
					WHERE job_id = $1 AND state = 'running' AND lease_owner = $2 AND $4 < lease_expires_at
				`, jobId, workerId, leaseUntil, now)
				server.Raise(err)
				if result.RowsAffected() != 1 {
					panic(ErrLeaseLost)
				}
			}
			updateSlot := func() {
				observation.enterStep(competitionHeartbeatDatabaseSlotUpdate)
				query := `
					UPDATE competition_worker_slot SET lease_expires_at = $3, heartbeat_at = $4
					WHERE slot_id = 1 AND worker_id = $1 AND job_id = $2 AND $4 < lease_expires_at
				`
				args := []any{workerId, jobId, leaseUntil, now}
				if competitionDistributedEnabled(settings) {
					query = `
						UPDATE ` + slotTable + ` SET lease_expires_at = $3, heartbeat_at = $4
						WHERE slot_id = $5 AND worker_id = $1 AND job_id = $2 AND $4 < lease_expires_at
					`
					args = append(args, slotId)
				}
				result, err := tx.Exec(ctx, query, args...)
				server.Raise(err)
				if result.RowsAffected() != 1 {
					panic(ErrLeaseLost)
				}
			}
			if competitionDistributedEnabled(settings) {
				updateJob()
				updateSlot()
			} else {
				updateSlot()
				updateJob()
			}
			observation.enterStep(competitionHeartbeatDatabaseCallbackReturn)
		}, &observation.phase, &observation.timing, &observation.acquire, &observation.transaction)
	})
}

type EvaluationOutcome struct {
	Score               *ScoreResult
	Error               *CompetitionError
	ArtifactManifest    json.RawMessage
	RoundBaselineJson   []byte
	RoundBaselineSha256 string
	archiveFailure      *competitionArtifactArchiveFailure
	// Set only by the coordinator after authenticated artifacts are retained.
	distributedArchiveVerified   bool
	distributedIntegrityRejected bool
	// Creation custody is local-only and never serialized as score authority.
	receiveCustody *competitionReceiveCustody
}

// Schedules an infrastructure retry only when it can begin before the one
// submission-wide execution deadline. Queue wait before the first claim is not
// charged, while every attempt and retry backoff after it is charged.
func infrastructureRetrySchedule(
	settings *Settings,
	startedAt time.Time,
	completedAt time.Time,
	attempts int,
) (time.Time, bool) {
	retryAt := completedAt.Add(time.Duration(attempts*attempts) * 15 * time.Second)
	deadline := startedAt.Add(time.Duration(settings.EvaluationPolicy.ScoreTimeoutSeconds) * time.Second)
	return retryAt, attempts < settings.MaxInfrastructureAttempts && retryAt.Before(deadline)
}

// Completion locks both current authorities before recording a result. Any
// lost authority or suppressed update rolls back the result, event and release.
func (self PostgresStore) Complete(ctx context.Context, settings *Settings, workerId string, jobId server.Id, outcome EvaluationOutcome) (retry bool, err error) {
	err = captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			retry = self.completeCompetitionJobInTx(ctx, tx, settings, workerId, jobId, &outcome)
		})
	})
	if err != nil {
		return false, err
	}
	if retry {
		if signalErr := enqueueCompetitionJob(ctx, settings, jobId); signalErr != nil {
			glog.Warningf(
				"[competition]Redis FIFO retry signal failed; PostgreSQL retry remains queued job=%s: %s\n",
				jobId,
				signalErr,
			)
		}
	}
	return retry, err
}

// The caller owns the transaction. Expired control reconciliation uses the same
// authority and outcome rules without committing an intermediate custody lease.
// Outcome reductions remain caller-owned across transaction callback retries.
func (self PostgresStore) completeCompetitionJobInTx(ctx context.Context, tx server.PgTx, settings *Settings, workerId string, jobId server.Id, outcome *EvaluationOutcome) (retry bool) {
	slotTable, slotId := competitionExecutionSlotTable(settings), competitionExecutorSlotId(settings)
	if settings.AutomationPolicy.Enabled {
		automationScopeLockInTx(ctx, tx, settings)
	}
	var slotWorker *string
	var slotJob *server.Id
	var slotLease, jobLease *time.Time
	if self.beforeLeaseRowLockForTest != nil {
		self.beforeLeaseRowLockForTest("completion_slot")
	}
	loadError := tx.QueryRow(ctx, `SELECT worker_id,job_id,lease_expires_at
			 FROM `+slotTable+` WHERE slot_id=$1 FOR UPDATE`, slotId).Scan(&slotWorker, &slotJob, &slotLease)
	if errors.Is(loadError, pgx.ErrNoRows) {
		panic(ErrLeaseLost)
	}
	server.Raise(loadError)
	var state, owner string
	var attempts, evaluationCycle, attemptOffset int
	var cycleStartedAt *time.Time
	var apiImageDigest, workerImageDigest string
	var roundId server.Id
	var roundEpoch int
	var staging bool
	var providersSha256 string
	var policyJson []byte
	var startedAt time.Time
	var executionDeadline *time.Time
	if self.beforeLeaseRowLockForTest != nil {
		self.beforeLeaseRowLockForTest("completion_job")
	}
	loadError = tx.QueryRow(ctx, `
				SELECT state, COALESCE(lease_owner, ''), attempt_count,
				       api_image_digest, COALESCE(worker_image_digest, ''), started_at,evaluation_cycle,cycle_attempt_offset,cycle_started_at,
				       job.round_id, round.epoch_number, round.staging, round.providers_sha256, round.policy_json, job.lease_expires_at,job.execution_deadline_at
				FROM competition_job AS job
				JOIN competition_round AS round ON round.round_id = job.round_id
				WHERE job.job_id = $1 FOR UPDATE OF job
			`, jobId).Scan(
		&state, &owner, &attempts, &apiImageDigest, &workerImageDigest, &startedAt, &evaluationCycle, &attemptOffset, &cycleStartedAt,
		&roundId, &roundEpoch, &staging, &providersSha256, &policyJson, &jobLease, &executionDeadline,
	)
	if errors.Is(loadError, pgx.ErrNoRows) {
		panic(ErrLeaseLost)
	}
	server.Raise(loadError)
	requireAuthority := func() time.Time {
		server.Raise(requireCompetitionJobAuthorityInTx(ctx, tx, jobId, evaluationCycle, attempts))
		server.Raise(requireCompetitionExecutorAuthorityInTx(ctx, tx, settings, jobId))
		if settings.AutomationPolicy.Enabled {
			if settings.automationLease != nil {
				server.Raise(self.requireAutomationLeaseInTx(ctx, tx, settings, *settings.automationLease))
			}
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL urnetwork.competition_v2_worker = 'on'`))
		}
		now := self.nowUtc()
		if state != "running" || owner != workerId || slotWorker == nil || *slotWorker != workerId ||
			slotJob == nil || *slotJob != jobId || slotLease == nil || jobLease == nil ||
			!now.Before(*slotLease) || !now.Before(*jobLease) || settings.automationLease != nil && roundId != settings.automationRoundId {
			panic(ErrLeaseLost)
		}
		if evaluationCycle > 0 && (cycleStartedAt == nil || attempts <= attemptOffset) {
			panic(ErrLeaseLost)
		}
		return now
	}
	now := requireAuthority()
	if competitionDistributedEnabled(settings) {
		if executionDeadline == nil {
			panic(ErrLeaseLost)
		}
		if !now.Before(*executionDeadline) {
			outcome.Score = nil
			outcome.Error = terminalInfrastructureError("evaluation_time_budget_exhausted", "submission exhausted its total evaluation time budget")
		}
		if !outcome.distributedArchiveVerified && (outcome.Score != nil || outcome.Error == nil || outcome.Error.Code != "evaluation_time_budget_exhausted" || now.Before(*executionDeadline)) {
			panic(errors.New("distributed outcome requires authenticated coordinator-retained artifacts"))
		}
		if outcome.distributedArchiveVerified {
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL urnetwork.competition_executor_artifacts_verified = 'on'`))
		}
	}
	if outcome.Score != nil && outcome.Error == nil {
		policy, policyErr := decodeRoundPolicySnapshot(policyJson)
		server.Raise(policyErr)
		if !scoreMatchesFrozenG2Policy(outcome.Score, policy.EvaluationPolicy.G2VolumePolicy, policy.EvaluationPolicy.WorkCoveragePolicy) {
			panic(errors.New("score g2 volume policy does not match the immutable round"))
		}
	}
	if !imageDigestPattern.MatchString(apiImageDigest) || !imageDigestPattern.MatchString(workerImageDigest) {
		panic(errors.New("competition job runtime image identity is invalid"))
	}
	manifestJson := []byte(outcome.ArtifactManifest)
	manifestHash := any(nil)
	manifestSha256 := ""
	if len(manifestJson) != 0 {
		if !json.Valid(manifestJson) {
			panic(errors.New("artifact manifest is invalid JSON"))
		}
		h := sha256.Sum256(manifestJson)
		manifestSha256 = hex.EncodeToString(h[:])
		manifestHash = manifestSha256
	}
	// Every new scored result freezes its shared control atomically.
	// Absence of that append-only row identifies legacy ranking policy.
	if outcome.Score != nil && outcome.Error == nil &&
		(len(outcome.RoundBaselineJson) == 0 || outcome.RoundBaselineSha256 == "") {
		panic(errors.New("scored competition outcome requires its round baseline"))
	}
	if len(outcome.RoundBaselineJson) != 0 || outcome.RoundBaselineSha256 != "" {
		if len(outcome.RoundBaselineJson) == 0 || !sha256Pattern.MatchString(outcome.RoundBaselineSha256) ||
			manifestSha256 == "" {
			panic(errors.New("round baseline outcome identity is incomplete"))
		}
		round := &roundRecord{
			RoundResult: RoundResult{
				RoundId: roundId, Epoch: roundEpoch, Staging: staging, ProvidersSha256: providersSha256,
			},
			PolicyJson: policyJson,
		}
		roundSettings, roundSettingsErr := settingsForFrozenRound(settings, round)
		server.Raise(roundSettingsErr)
		baselineSha256, baselineErr := validateRoundBaselineJson(roundSettings, round, outcome.RoundBaselineJson)
		server.Raise(baselineErr)
		if baselineSha256 != outcome.RoundBaselineSha256 {
			panic(errors.New("round baseline outcome digest does not match its bytes"))
		}
		readBaseline := func() (*roundBaselineRecord, error) {
			return scanRoundBaseline(tx.QueryRow(ctx, `
						SELECT round_id, baseline_json, baseline_sha256, source_job_id,
						       source_attempt, source_artifact_manifest_sha256, base_sha,
						       providers_sha256, evaluator_image_digest, scorer_version,
						       hardware_id, host_qualification_sha256, created_at
						FROM competition_round_baseline WHERE round_id = $1 FOR SHARE
					`, roundId))
		}
		storedBaseline, storedErr := readBaseline()
		if errors.Is(storedErr, pgx.ErrNoRows) {
			// A prepared control is authenticated below, not republished by
			// each candidate. Before-insert guards also run on conflict no-ops.
			insertResult, insertErr := tx.Exec(ctx, `
					INSERT INTO competition_round_baseline (
						round_id, baseline_json, baseline_sha256, source_job_id,
						source_attempt, source_artifact_manifest_sha256, base_sha,
						providers_sha256, evaluator_image_digest, scorer_version,
						hardware_id, host_qualification_sha256, created_at
					) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
					ON CONFLICT (round_id) DO NOTHING
				`, roundId, outcome.RoundBaselineJson, baselineSha256, jobId, attempts,
				manifestSha256, settings.BaseSha, providersSha256, settings.EvaluatorImageDigest,
				roundSettings.scorerVersion(), roundSettings.EvaluationPolicy.HardwareId,
				settings.EvaluationPolicy.HostQualificationSha256, now)
			server.Raise(insertErr)
			if insertResult.RowsAffected() == 1 {
				appendEvent(ctx, tx, jobId, now, "round_baseline_frozen", workerId, map[string]any{
					"round_id": roundId.String(), "baseline_sha256": baselineSha256,
					"source_attempt": attempts, "artifact_manifest_sha256": manifestSha256,
				})
			}
			storedBaseline, storedErr = readBaseline()
		}
		server.Raise(storedErr)
		server.Raise(validateRoundBaselineRecord(roundSettings, round, storedBaseline))
		if storedBaseline.Sha256 != baselineSha256 ||
			!bytes.Equal(storedBaseline.Json, outcome.RoundBaselineJson) {
			panic(errors.New("evaluator outcome conflicts with the immutable round baseline"))
		}
	}
	if self.afterCompletionBaselineForTest != nil {
		self.afterCompletionBaselineForTest()
	}
	// Baseline insertion/conflict and shared reads can wait after the first
	// check. Revalidate before publishing any terminal or retry transition.
	now = requireAuthority()
	if competitionDistributedEnabled(settings) && !now.Before(*executionDeadline) {
		outcome.Score = nil
		outcome.Error = terminalInfrastructureError("evaluation_time_budget_exhausted", "submission exhausted its total evaluation time budget")
	}
	executionStartedAt := startedAt
	if evaluationCycle > 0 {
		executionStartedAt = *cycleStartedAt
	}
	cycleAttempts := attempts - attemptOffset
	retryAt, retryBudgetAvailable := infrastructureRetrySchedule(settings, executionStartedAt, now, cycleAttempts)
	retryableInfrastructure := outcome.Error != nil &&
		outcome.Error.Kind == "infrastructure" && outcome.Error.Retriable
	if retryableInfrastructure && cycleAttempts < settings.MaxInfrastructureAttempts && !retryBudgetAvailable {
		outcome.Score = nil
		outcome.Error = terminalInfrastructureError(
			"evaluation_time_budget_exhausted",
			"submission exhausted its total evaluation time budget",
		)
	}
	if retryableInfrastructure && retryBudgetAvailable {
		retry = true
		updated, updateError := tx.Exec(ctx, `
					UPDATE competition_job SET state = 'queued', available_at = $2,
						lease_owner = NULL, lease_expires_at = NULL
					WHERE job_id = $1
				`, jobId, retryAt)
		server.Raise(updateError)
		if updated.RowsAffected() != 1 {
			panic(ErrLeaseLost)
		}
		errorCode := "unknown_infrastructure_error"
		if outcome.Error != nil {
			errorCode = outcome.Error.Code
		}
		appendEvent(ctx, tx, jobId, now, "infrastructure_retry", workerId, competitionArtifactArchiveEventData(*outcome, map[string]any{
			"attempt": attempts, "error_code": errorCode,
			"artifact_manifest_sha256": manifestHash,
			"api_image_digest":         apiImageDigest, "worker_image_digest": workerImageDigest,
		}))
	} else {
		if outcome.Error != nil && outcome.Error.Retriable {
			terminalError := *outcome.Error
			terminalError.Retriable = false
			outcome.Error = &terminalError
		}
		scoreJson, errorJson := nullableJson(outcome.Score), nullableJson(outcome.Error)
		terminal := "failed"
		if outcome.Score != nil && outcome.Error == nil {
			terminal = "succeeded"
		}
		updated, updateError := tx.Exec(ctx, `
					UPDATE competition_job SET state = $2, completed_at = $3,
						lease_owner = NULL, lease_expires_at = NULL,
						score_json = $4::jsonb, eval_error_json = $5::jsonb,
						artifact_manifest_json = $6::jsonb,
						artifact_manifest_sha256 = $7
					WHERE job_id = $1
				`, jobId, terminal, now, scoreJson, errorJson, nullableBytes(manifestJson), manifestHash)
		server.Raise(updateError)
		if updated.RowsAffected() != 1 {
			panic(ErrLeaseLost)
		}
		appendEvent(ctx, tx, jobId, now, terminal, workerId, competitionArtifactArchiveEventData(*outcome, map[string]any{
			"attempt": attempts, "api_image_digest": apiImageDigest,
			"worker_image_digest": workerImageDigest,
		}))
	}
	updated, updateError := tx.Exec(ctx, `
				UPDATE `+slotTable+` SET worker_id = NULL, job_id = NULL,
					lease_expires_at = NULL, heartbeat_at = $1
				WHERE slot_id = $4 AND worker_id = $2 AND job_id = $3
			`, now, workerId, jobId, slotId)
	server.Raise(updateError)
	if updated.RowsAffected() != 1 {
		panic(ErrLeaseLost)
	}
	return retry
}

func (self PostgresStore) HandBack(ctx context.Context, workerId string, jobId server.Id, reason string) error {
	return self.handBackWithFailure(ctx, workerId, jobId, reason, competitionHeartbeatFailure{})
}

// Persists safe heartbeat cause metadata in the existing owner-fenced event;
// every state/slot update and the transaction boundary are unchanged.
func (self PostgresStore) handBackWithFailure(ctx context.Context, workerId string, jobId server.Id, reason string, failure competitionHeartbeatFailure) error {
	if authority, present := ctx.Value(competitionJobAuthorityKey{}).(competitionJobAuthority); present && authority.SlotFencingToken > 0 {
		return self.handBackDistributedCompetitionJob(ctx, workerId, jobId, reason, failure, authority)
	}
	now := self.nowUtc()
	return captureDatabaseError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM competition_worker_slot WHERE slot_id=1 FOR UPDATE`))
			var cycle, attempt int
			loadError := tx.QueryRow(ctx, `SELECT evaluation_cycle,attempt_count FROM competition_job WHERE job_id=$1 FOR UPDATE`, jobId).Scan(&cycle, &attempt)
			if errors.Is(loadError, pgx.ErrNoRows) {
				if authority, present := ctx.Value(competitionJobAuthorityKey{}).(competitionJobAuthority); present && authority.Cycle > 0 {
					panic(ErrLeaseLost)
				}
			} else {
				server.Raise(loadError)
				server.Raise(requireCompetitionJobAuthorityInTx(ctx, tx, jobId, cycle, attempt))
			}
			server.RaisePgResult(tx.Exec(ctx, `SET LOCAL urnetwork.competition_v2_worker = 'on'`))
			result, err := tx.Exec(ctx, `
				UPDATE competition_job SET state = 'queued', available_at = $3,
					lease_owner = NULL, lease_expires_at = NULL
				WHERE job_id = $1 AND state = 'running' AND lease_owner = $2
			`, jobId, workerId, now)
			server.Raise(err)
			if result.RowsAffected() == 1 {
				appendEvent(ctx, tx, jobId, now, "handed_back", workerId, competitionHandBackEvent{Reason: reason, competitionHeartbeatFailure: failure})
			}
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE competition_worker_slot SET worker_id = NULL, job_id = NULL,
					lease_expires_at = NULL, heartbeat_at = $1
				WHERE slot_id = 1 AND worker_id = $2 AND job_id = $3
			`, now, workerId, jobId))
		})
	})
}

func addPrincipal(ctx context.Context, tx server.PgTx, jobId server.Id, principal string, at time.Time) {
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO competition_job_principal (job_id, principal_id, first_seen_at)
		VALUES ($1, $2, $3) ON CONFLICT (job_id, principal_id) DO NOTHING
	`, jobId, principal, at))
}

func appendEvent(ctx context.Context, tx server.PgTx, jobId server.Id, at time.Time, eventType, actor string, payload any) {
	bytes, err := json.Marshal(payload)
	server.Raise(err)
	h := sha256.Sum256(bytes)
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO competition_job_event (
			job_id, event_at, event_type, actor_id, payload_json, payload_sha256
		) VALUES ($1, $2, $3, $4, $5::jsonb, $6)
	`, jobId, at, eventType, actor, string(bytes), hex.EncodeToString(h[:])))
}

// Encodes a present value for a nullable PostgreSQL JSON column. A typed nil
// pointer must become SQL NULL rather than the distinct JSON null value.
func nullableJson[T any](value *T) any {
	if value == nil {
		return nil
	}
	bytes, err := json.Marshal(value)
	server.Raise(err)
	return string(bytes)
}

// Decodes both SQL NULL (a nil byte slice from pgx) and historical JSON null
// as an absent pointer. Decoding through **T lets encoding/json preserve that
// distinction instead of leaving a preallocated zero-value result behind.
func decodeNullableJson[T any](encoded []byte) (*T, error) {
	if len(encoded) == 0 {
		return nil, nil
	}
	var value *T
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return string(value)
}

func captureDatabaseError(run func()) error {
	if recovered := server.HandleError(run); recovered != nil {
		if err, ok := recovered.(error); ok {
			return err
		}
		return fmt.Errorf("%v", recovered)
	}
	return nil
}

const (
	ScoreSchema   = model.CompetitionScoreSchema
	ScorerVersion = model.CompetitionScorerVersion
)

type HealthResult = model.CompetitionHealthResult

type ReadinessResult = model.CompetitionReadinessResult

type PatchPolicy = model.CompetitionPatchPolicy

type EvaluationPolicy = model.CompetitionEvaluationPolicy

type SeasonPolicy = model.CompetitionSeasonPolicy

type InfoResult = model.CompetitionInfoResult

type GenerateRoundArgs = model.CompetitionGenerateRoundArgs

type GenerateStagingRoundArgs = model.CompetitionGenerateStagingRoundArgs

type RoundResult = model.CompetitionRoundResult

type SeasonLeaderboardResult = model.CompetitionSeasonLeaderboardResult

type LeaderboardResult = model.CompetitionLeaderboardResult

type LeaderboardEntry = model.CompetitionLeaderboardEntry

type CandidateReviewState = model.CompetitionCandidateReviewState

type CandidateReviewCandidate = model.CompetitionCandidateReviewCandidate

type CandidateReviewDecision = model.CompetitionCandidateReviewDecision

type ScoreArgs = model.CompetitionScoreArgs

type ScoreAcceptedResult = model.CompetitionScoreAcceptedResult

type ScoreJobResult = model.CompetitionScoreJobResult

type EvaluationFailure = model.CompetitionEvaluationFailure

type ScoreResult = model.CompetitionScoreResult

type ScoreSignificance = model.CompetitionScoreSignificance

type Gate = model.CompetitionGate

type CompetitionError = model.CompetitionError

type roundRecord struct {
	RoundResult
	CompetitionId           string
	SeedNonce               []byte
	SeedCiphertext          []byte
	ProvidersPath           string
	PolicyJson              json.RawMessage
	Canceled                bool
	AutomationSealedAt      *time.Time
	AutomationPublicationAt *time.Time
}

// This append-only row binds the exact round control bytes to the source job,
// retained attempt, frozen source, evaluator, and qualified host identities.
type roundBaselineRecord struct {
	RoundId                      server.Id
	Json                         []byte
	Sha256                       string
	SourceJobId                  server.Id
	SourceAttempt                int
	SourceArtifactManifestSha256 string
	BaseSha                      string
	ProvidersSha256              string
	EvaluatorImageDigest         string
	ScorerVersion                string
	HardwareId                   string
	HostQualificationSha256      string
	CreatedAt                    time.Time
}

type queuedJob struct {
	ScoreJobResult
	EvaluationCycle    int
	CycleAttemptOffset int
	CycleStartedAt     *time.Time
	Patch              []byte
	PrincipalId        string
	AttemptCount       int
	LeaseOwner         string
	LeaseExpiresAt     *time.Time
	Round              roundRecord
	RoundBaseline      *roundBaselineRecord
	ExecutorHostId     string
	SlotId             int
	SlotFencingToken   int64
	ExecutionDeadline  *time.Time
	executorSettings   *Settings
	// Only a committed fresh distributed claim carries its acquisition time.
	// This never rewrites the original submission/cycle clock or its deadline.
	executorFreshClaimAt time.Time
}

type HostSelfCheck struct {
	Schema                       int             `json:"schema"`
	HostId                       string          `json:"host_id"`
	HardwareId                   string          `json:"hardware_id"`
	QualificationSha256          string          `json:"qualification_sha256"`
	ImageDigest                  string          `json:"image_digest"`
	KernelRelease                string          `json:"kernel_release"`
	MicrocodeRevision            string          `json:"microcode_revision"`
	IrqAffinitySha256            string          `json:"irq_affinity_sha256"`
	IrqPolicySha256              string          `json:"irq_policy_sha256"`
	LogicalCpuCount              int             `json:"logical_cpu_count"`
	SMTDisabled                  bool            `json:"smt_disabled"`
	GovernorPinned               bool            `json:"governor_pinned"`
	TurboPinned                  bool            `json:"turbo_pinned"`
	NumaPinned                   bool            `json:"numa_pinned"`
	IrqPinned                    bool            `json:"irq_pinned"`
	CgroupV2                     bool            `json:"cgroup_v2"`
	ServicesInJobCgroup          bool            `json:"services_in_job_cgroup"`
	DefaultDenyNetwork           bool            `json:"default_deny_network"`
	OfflineBuildCache            bool            `json:"offline_build_cache"`
	TemplateDatabase             bool            `json:"template_database"`
	RedisReset                   bool            `json:"redis_reset"`
	ArtifactStorage              bool            `json:"artifact_storage"`
	ImmutableReports             bool            `json:"immutable_reports"`
	NoProductionSecrets          bool            `json:"no_production_secrets"`
	CleanupVerified              bool            `json:"cleanup_verified"`
	ResourceLimitsVerified       bool            `json:"resource_limits_verified"`
	ManagementCpuReserved        bool            `json:"management_cpu_reserved"`
	ManagementMemoryReserved     bool            `json:"management_memory_reserved"`
	ResourceBombCleanupVerified  bool            `json:"resource_bomb_cleanup_verified"`
	RebaselinePassed             bool            `json:"rebaseline_passed"`
	RebaselineRoundId            *server.Id      `json:"rebaseline_round_id,omitempty"`
	NamespaceProbeSource         string          `json:"namespace_probe_source,omitempty"`
	NamespaceProbeFresh          bool            `json:"namespace_probe_fresh,omitempty"`
	PrivateRuntimeBoundarySha256 string          `json:"private_runtime_boundary_sha256,omitempty"`
	Checks                       map[string]bool `json:"checks"`
}

// Decodes exactly one checker-owned report while rejecting schema drift in
// either direction.
func decodeHostSelfCheck(content []byte) (HostSelfCheck, error) {
	result := HostSelfCheck{}
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return HostSelfCheck{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return HostSelfCheck{}, errors.New("self-check has trailing content")
	}
	return result, nil
}

func (self HostSelfCheck) Eligible(settings *Settings) bool {
	return self.commonContainmentEligible(settings) &&
		self.QualificationSha256 == competitionExecutorQualificationSha256(settings) &&
		(settings.executorHostId == "" || self.HostId == settings.executorHostId) &&
		self.ImageDigest == competitionExecutionImageDigest(settings) &&
		(!self.RebaselinePassed || self.RebaselineRoundId != nil) &&
		allChecks(self.Checks)
}

// Allows staging to bootstrap a newly pinned evaluator from a complete prior
// containment record. The evaluator re-proves every attempt-level security
// gate; only production requires the season-frozen host/image identity and
// same-round re-baseline before a worker may claim work.
func (self HostSelfCheck) EligibleForStaging(settings *Settings) bool {
	if !self.commonContainmentEligible(settings) ||
		!sha256Pattern.MatchString(self.QualificationSha256) ||
		!imageDigestPattern.MatchString(self.ImageDigest) {
		return false
	}
	qualificationPresent := false
	for name, passed := range self.Checks {
		if name == "qualification_match" {
			qualificationPresent = true
			continue
		}
		if !passed {
			return false
		}
	}
	return qualificationPresent
}

// Covers live containment facts shared by production qualification and the
// deliberately non-ranking staging integration era.
func (self HostSelfCheck) commonContainmentEligible(settings *Settings) bool {
	return self.Schema == 1 && self.HostId != "" &&
		self.HardwareId == settings.EvaluationPolicy.HardwareId &&
		self.KernelRelease != "" && self.MicrocodeRevision != "" &&
		sha256Pattern.MatchString(self.IrqAffinitySha256) &&
		sha256Pattern.MatchString(self.IrqPolicySha256) &&
		self.LogicalCpuCount == 12 &&
		self.SMTDisabled && self.GovernorPinned && self.TurboPinned && self.NumaPinned && self.IrqPinned &&
		self.CgroupV2 && self.ServicesInJobCgroup && self.DefaultDenyNetwork &&
		self.OfflineBuildCache && self.TemplateDatabase && self.RedisReset &&
		self.ArtifactStorage && self.ImmutableReports && self.NoProductionSecrets &&
		self.CleanupVerified && self.ResourceLimitsVerified &&
		self.ManagementCpuReserved && self.ManagementMemoryReserved &&
		self.ResourceBombCleanupVerified
}

var workerIdPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type Worker struct {
	settings          *Settings
	store             Store
	evaluator         Evaluator
	workerId          string
	workerImageDigest string
	pollEvery         time.Duration
	// Nil preserves production tickers; deterministic tests drive exact idle edges.
	pollTickForTest, hostTickForTest <-chan time.Time
	// Nil retains the production ticker; tests force the exact failure edge.
	evaluationTickForTest <-chan time.Time
	// Nil uses the original submission deadline; tests force that exact stop edge.
	evaluationContextForTest func(context.Context, time.Time) (context.Context, context.CancelFunc)
	// Nil does nothing; tests acknowledge a fully completed heartbeat cycle.
	evaluationHeartbeatForTest func()
	// Nil preserves the production result boundary; tests force shutdown after
	// the done case won but before it can obtain completion authority.
	evaluationResultForTest func()
	// Nil preserves the ready-result probe; tests hold job/host cleanup dispatch.
	evaluationCleanupForTest func(host bool)
	// Nil preserves final persistence; tests withdraw parent authority here.
	evaluationCompletionForTest func()
	heartbeatSettings           competitionHeartbeatSettings
	// Nil retains the idle owner's defaults; tests own cleanup cancellation.
	idleHeartbeatSettings *competitionIdleHostHeartbeatSettings
	// Only a successful actual host registration can move this conservative
	// freshness bound. Job lease acknowledgements never refresh it.
	confirmedHostLeaseExpiresAt time.Time
}

func NewWorker(settings *Settings, store Store, evaluator Evaluator, workerId string) (*Worker, error) {
	workerImageDigest, err := runtimeImageDigest()
	if err != nil {
		return nil, err
	}
	return newWorkerWithImageDigest(settings, store, evaluator, workerId, workerImageDigest)
}

func newWorkerWithImageDigest(
	settings *Settings,
	store Store,
	evaluator Evaluator,
	workerId string,
	workerImageDigest string,
) (*Worker, error) {
	if err := settings.Validate(); err != nil {
		return nil, err
	}
	if store == nil || evaluator == nil {
		return nil, errors.New("competition worker requires a store and evaluator")
	}
	if !workerIdPattern.MatchString(workerId) {
		return nil, errors.New("worker id must match [A-Za-z0-9][A-Za-z0-9._-]{0,127}")
	}
	if _, err := validateRuntimeImageDigest(workerImageDigest); err != nil {
		return nil, err
	}
	return &Worker{
		settings: settings, store: store, evaluator: evaluator, workerId: workerId,
		workerImageDigest: workerImageDigest, pollEvery: time.Second,
		heartbeatSettings: defaultCompetitionHeartbeatSettings(),
	}, nil
}

// Idle round/runtime/admission reads never own host-refresh progress. Each idle
// child is joined before baseline preparation or the existing job heartbeat
// takes over; no request manufactures containment or changes execution clocks.
func (self *Worker) Run(ctx context.Context) (resultErr error) {
	if err := requireConfiguredCompetitionRuntime(ctx, self.settings, self.store); err != nil {
		return err
	}
	hostCheck, err := self.preflight(ctx)
	if err != nil {
		return err
	}
	pollTicker := time.NewTicker(self.pollEvery)
	defer pollTicker.Stop()
	pollTick := pollTicker.C
	if self.pollTickForTest != nil {
		pollTick = self.pollTickForTest
	}
	workCtx, cancelWork := context.WithCancelCause(ctx)
	defer cancelWork(nil)
	var idle *competitionIdleHostHeartbeat
	startIdle := func() error {
		if idle != nil {
			return nil
		}
		var err error
		idle, err = newCompetitionIdleHostHeartbeat(workCtx, cancelWork, self, hostCheck, self.confirmedHostLeaseExpiresAt)
		return err
	}
	stopIdle := func() error {
		if idle == nil {
			return nil
		}
		latest, confirmed, err := idle.stop()
		idle = nil
		hostCheck, self.confirmedHostLeaseExpiresAt = latest, confirmed
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, stopIdle()) }()

	for {
		if err := startIdle(); err != nil {
			return err
		}
		if err := requireConfiguredCompetitionRuntime(workCtx, self.settings, self.store); err != nil {
			return err
		}
		finished, err := self.finishEpoch(workCtx)
		if err != nil && !errors.Is(err, ErrAutomationHeld) {
			return fmt.Errorf("finish competition epoch: %w", err)
		}
		if finished {
			return nil
		}
		var job *queuedJob
		if err == nil {
			hostCheck = idle.latest()
			job, err = self.claimWithPreparedRoundBaselineOwned(workCtx, hostCheck, idle, func() (HostSelfCheck, error) {
				// Only a genuinely reserved producer transfers ownership. Ordinary
				// polls retain one ticker even with a configured baseline profile.
				err := stopIdle()
				return hostCheck, err
			})
		}
		// An authorized grading pause is idle, not worker death. Keep genuine
		// self-check/host heartbeats alive without claiming or evaluating work.
		if err != nil && !errors.Is(err, ErrAutomationHeld) {
			return fmt.Errorf("claim competition job: %w", err)
		}
		if job != nil {
			if err := stopIdle(); err != nil {
				return err
			}
			if err := workCtx.Err(); err != nil {
				return context.Cause(workCtx)
			}
			if err := self.evaluateOne(workCtx, job, hostCheck); err != nil {
				return err
			}
			fresh, checkErr := self.selfCheck(workCtx)
			if checkErr != nil {
				if competitionFailedHostCheckCanInvalidate(self.settings, fresh) {
					_ = self.store.RegisterHost(context.WithoutCancel(ctx), self.settings, fresh)
				}
				return fmt.Errorf("competition evaluator lost self-check after job: %w", checkErr)
			}
			if err := self.registerHost(workCtx, fresh); err != nil {
				return fmt.Errorf("refresh evaluator host after job: %w", err)
			}
			hostCheck = fresh
			continue
		}
		if err := startIdle(); err != nil {
			return err
		}
		select {
		case <-workCtx.Done():
			return context.Cause(workCtx)
		case <-pollTick:
		case <-idle.updated:
		}
	}
}

// Verifies the database boundary and evaluator host before an operator closes
// admission. It does not claim work or start a heartbeat loop.
func (self *Worker) Preflight(ctx context.Context) error {
	_, err := self.preflight(ctx)
	return err
}

// Returns the authenticated host report used for subsequent job-level gates.
func (self *Worker) preflight(ctx context.Context) (HostSelfCheck, error) {
	hostCheck, err := self.selfCheck(ctx)
	if err != nil {
		if competitionFailedHostCheckCanInvalidate(self.settings, hostCheck) {
			_ = self.store.RegisterHost(context.WithoutCancel(ctx), self.settings, hostCheck)
		}
		return hostCheck, fmt.Errorf("competition evaluator self-check: %w", err)
	}
	if err := self.registerHost(ctx, hostCheck); err != nil {
		return hostCheck, fmt.Errorf("register evaluator host: %w", err)
	}
	return hostCheck, nil
}

// Keeps the production identity gate exact while allowing the staging era to
// exercise a newly pinned evaluator from an authenticated prior containment
// record. Staging scores never enter production winner selection or source
// promotion.
func (self *Worker) selfCheck(ctx context.Context) (HostSelfCheck, error) {
	hostCheck, checkErr := self.evaluator.SelfCheck(ctx, self.settings)
	if checkErr == nil || self.settings.AutomationPolicy.Enabled {
		return hostCheck, checkErr
	}
	productionRound, err := self.store.CurrentRound(ctx, self.settings)
	if err != nil {
		return hostCheck, fmt.Errorf("read production round after self-check failure: %w", err)
	}
	if productionRound != nil {
		return hostCheck, checkErr
	}
	stagingRound, err := self.store.CurrentStagingRound(ctx, self.settings)
	if err != nil {
		return hostCheck, fmt.Errorf("read staging round after self-check failure: %w", err)
	}
	if stagingRound == nil ||
		(stagingRound.Status != "scheduled" && stagingRound.Status != "open" && stagingRound.Status != "grading") ||
		!hostCheck.EligibleForStaging(self.settings) {
		return hostCheck, checkErr
	}
	glog.Warningf(
		"[competition]staging epoch %d is using prior qualified containment; production host identity remains ineligible\n",
		stagingRound.Epoch,
	)
	return hostCheck, nil
}

// Seals the one round owned by this process after admission closes and the
// immediate FIFO drains, including work that extends beyond closes_at.
// Staging names its best eligible job automatically; production leaves a
// significant candidate embargoed for the operator-controlled honesty gate.
func (self *Worker) finishEpoch(ctx context.Context) (bool, error) {
	latest, err := self.store.CurrentRound(ctx, self.settings)
	if err != nil {
		return false, err
	}
	if latest == nil {
		latest, err = self.store.CurrentStagingRound(ctx, self.settings)
		if err != nil {
			return false, err
		}
	}
	if latest == nil {
		return false, nil
	}
	if latest.FinalizedAt != nil {
		return true, nil
	}
	if latest.Staging && !roundUsesAutomation(latest) {
		latest, err = self.store.FinalizeStagingRound(ctx, self.settings, latest.Epoch)
		if err != nil {
			return false, err
		}
		if latest.FinalizedAt == nil {
			return false, nil
		}
		winner := "none"
		if latest.WinnerJobId != nil {
			winner = latest.WinnerJobId.String()
		}
		glog.Infof(
			"[competition]staging epoch %d finalized round=%s winner=%s\n",
			latest.Epoch,
			latest.RoundId,
			winner,
		)
		return true, nil
	}
	if roundUsesAutomation(latest) {
		store, ok := self.store.(interface {
			SealAndElect(context.Context, *Settings, server.Id) (*model.CompetitionV2RoundResult, error)
		})
		if !ok {
			return false, ErrUnsupportedDecisionMode
		}
		if poll, ok := self.store.(competitionAutomationEpochPollStore); ok {
			ready, err := poll.automationEpochSealReady(ctx, self.settings, latest.RoundId)
			if err != nil || !ready {
				return false, err
			}
		}
		_, err := store.SealAndElect(ctx, self.settings, latest.RoundId)
		if errors.Is(err, ErrReviewNotReady) || errors.Is(err, ErrFinalizationHeld) {
			return false, nil
		}
		return err == nil, err
	}
	state, err := self.store.PrepareCandidateReview(ctx, self.settings, latest.Epoch)
	if err != nil {
		return false, err
	}
	if state.Status == "pending_review" {
		glog.Infof(
			"[competition]epoch %d sealed round=%s candidate=%s rank=%d awaiting_honesty_review=true\n",
			state.Epoch,
			state.RoundId,
			state.Candidate.JobId,
			state.Candidate.Rank,
		)
		return true, nil
	}
	if state.Status == "finalized" {
		winner := "none"
		if state.WinnerJobId != nil {
			winner = state.WinnerJobId.String()
		}
		glog.Infof(
			"[competition]epoch %d finalized round=%s winner=%s\n",
			state.Epoch,
			state.RoundId,
			winner,
		)
		return true, nil
	}
	return false, nil
}

// Fresh work retains its full host gate and ordinary evaluator entrypoint.
func (self *Worker) evaluateOne(parent context.Context, job *queuedJob, hostCheck HostSelfCheck) error {
	return self.evaluateOneOwned(parent, job, hostCheck, nil)
}

// Both paths retain the original heartbeat/completion and cancellation owners.
// Existing observations never invoke Evaluate or publish host eligibility.
func (self *Worker) evaluateOneOwned(parent context.Context, job *queuedJob, hostCheck HostSelfCheck, existing *competitionExistingRunWitness) error {
	parent = withCompetitionJobAuthority(parent, job)
	startedAt := time.Now()
	metricOutcome := "infrastructure_failed"
	defer func() {
		competitionEvaluationSeconds.Observe(time.Since(startedAt).Seconds())
		competitionEvaluations.WithLabelValues(metricOutcome).Inc()
	}()
	if existing == nil && (!job.Staging || roundUsesAutomation(&job.Round)) && (!hostCheck.RebaselinePassed || hostCheck.RebaselineRoundId == nil || *hostCheck.RebaselineRoundId != job.RoundId) {
		metricOutcome = "rebaseline_mismatch"
		_ = self.handBackJob(job, "round_rebaseline_mismatch")
		return fmt.Errorf("competition evaluator host is not re-baselined for round %s", job.RoundId)
	}
	if job.StartedAt == nil {
		_ = self.handBackJob(job, "missing_execution_start")
		return fmt.Errorf("competition job %s has no execution start", job.JobId)
	}
	confirmedLeaseExpiresAt := time.Time{}
	if job.LeaseExpiresAt != nil {
		confirmedLeaseExpiresAt = *job.LeaseExpiresAt
	}
	executionStartedAt := job.StartedAt
	if job.EvaluationCycle > 0 {
		if job.CycleStartedAt == nil || job.CycleAttemptOffset < 1 || job.AttemptCount <= job.CycleAttemptOffset {
			_ = self.handBackJob(job, "missing_cycle_authority")
			return ErrLeaseLost
		}
		executionStartedAt = job.CycleStartedAt
	}
	executionDeadline := executionStartedAt.Add(
		time.Duration(self.settings.EvaluationPolicy.ScoreTimeoutSeconds) * time.Second,
	)
	if !server.NowUtc().Before(executionDeadline) {
		if existing != nil {
			existing.evaluator.cancelExistingRun(self.settings, job, existing.identity.RunId)
		}
		outcome := EvaluationOutcome{
			Error: terminalInfrastructureError(
				"evaluation_time_budget_exhausted",
				"submission exhausted its total evaluation time budget",
			),
		}
		retry, err := self.completeWithRetry(parent, job, confirmedLeaseExpiresAt, outcome)
		if err != nil {
			return fmt.Errorf("complete expired competition job %s: %w", job.JobId, err)
		}
		if retry {
			return fmt.Errorf("expired competition job %s was retained for retry", job.JobId)
		}
		return nil
	}
	if existing == nil && !job.executorFreshClaimAt.IsZero() {
		now := self.heartbeatNow()
		// A detached COMMIT can return late. Neither the old host ACK nor
		// the newly allocated job lease permits launch after its own expiry.
		if !now.Before(self.confirmedHostLeaseExpiresAt) || !now.Before(confirmedLeaseExpiresAt) {
			cause := ErrLeaseLost
			if err := self.handBackJob(job, "heartbeat_failed", cause); err != nil {
				cause = errors.Join(cause, fmt.Errorf("hand back committed authority: %w", safeCompetitionHeartbeatError(err)))
			}
			return fmt.Errorf("start competition job %s: %w", job.JobId, cause)
		}
	}
	newEvaluationContext := context.WithDeadline
	if self.evaluationContextForTest != nil {
		newEvaluationContext = self.evaluationContextForTest
	}
	evalCtx, cancel := newEvaluationContext(parent, executionDeadline)
	defer cancel()
	type evalReturn struct{ outcome EvaluationOutcome }
	done := make(chan evalReturn, 1)
	go func() {
		if existing != nil {
			done <- evalReturn{outcome: existing.evaluator.finishExisting(evalCtx, self.settings, job, existing)}
		} else {
			done <- evalReturn{outcome: self.evaluator.Evaluate(evalCtx, self.settings, job)}
		}
	}()
	joinPreservingReceive := func() { result := <-done; result.outcome.closeReceiveCustody() }
	heartbeatInterval := time.Duration(self.settings.WorkerHeartbeatSeconds) * time.Second
	heartbeatTick := self.evaluationTickForTest
	var firstHeartbeatTimer *time.Timer
	var heartbeatTicker *time.Ticker
	if heartbeatTick == nil {
		if existing == nil && !job.executorFreshClaimAt.IsZero() {
			// Acknowledging the claim cannot reset its first due heartbeat.
			firstHeartbeatTimer = time.NewTimer(job.executorFreshClaimAt.Add(heartbeatInterval).Sub(self.heartbeatNow()))
			defer firstHeartbeatTimer.Stop()
			heartbeatTick = firstHeartbeatTimer.C
		} else {
			heartbeatTicker = time.NewTicker(heartbeatInterval)
			heartbeatTick = heartbeatTicker.C
		}
	}
	defer func() {
		if heartbeatTicker != nil {
			heartbeatTicker.Stop()
		}
	}()
	budgetExpired := false
	evaluationDone := evalCtx.Done()
	// Scoring never restarts. The same evaluator may still be retaining its
	// bounded failure archive, whose ownership uses the live parent only.
	observeBudget := func() bool {
		if parent.Err() != nil {
			return false
		}
		if !budgetExpired && (evalCtx.Err() == context.DeadlineExceeded || !server.NowUtc().Before(executionDeadline)) {
			budgetExpired, evaluationDone = true, nil
			cancel()
		}
		return budgetExpired
	}
	// Retain immutable original-cause bytes and real archive-failure metadata.
	// Budget expiry grants neither a late score nor an empty synthetic success.
	applyBudget := func(outcome *EvaluationOutcome) {
		if observeBudget() {
			outcome.Score = nil
			outcome.Error = terminalInfrastructureError(
				"evaluation_time_budget_exhausted",
				"submission exhausted its total evaluation time budget",
			)
		}
	}
	// Every caller has already joined the evaluator, including its archive.
	handBackShutdown := func() error {
		shutdownCause := context.Cause(parent)
		if shutdownCause == context.Canceled {
			shutdownCause = nil
		}
		if err := self.handBackJob(job, "worker_shutdown", shutdownCause); err != nil {
			return fmt.Errorf("hand back competition job %s: %w", job.JobId, err)
		}
		return parent.Err()
	}
	// All result selections, including pre-dispatch probes, share the same
	// parent/integrity/budget ordering and retain the one joined outcome.
	finishEvaluation := func(outcome EvaluationOutcome) error {
		defer outcome.closeReceiveCustody()
		if self.evaluationResultForTest != nil {
			self.evaluationResultForTest()
		}
		if parent.Err() != nil {
			cancel()
			return handBackShutdown()
		}
		if competitionDistributedEnabled(self.settings) && outcome.distributedIntegrityRejected {
			if err := self.handBackJob(job, "executor_integrity_rejected"); err != nil {
				return fmt.Errorf("hold rejected executor job %s: %w", job.JobId, err)
			}
			return errCompetitionExecutorIntegrityRejected
		}
		applyBudget(&outcome)
		cancel()
		if parent.Err() != nil {
			return handBackShutdown()
		}
		if outcome.Score != nil {
			if err := validateScore(outcome.Score); err != nil {
				outcome.Score = nil
				outcome.Error = terminalInfrastructureError(
					"score_result_invalid",
					"pinned scorer returned an invalid result",
				)
			}
		}
		if self.evaluationCompletionForTest != nil {
			self.evaluationCompletionForTest()
		}
		if parent.Err() != nil {
			return handBackShutdown()
		}
		// Result validation or scheduling may have crossed the same immutable
		// deadline after the first observation. Never refresh that allowance.
		applyBudget(&outcome)
		if parent.Err() != nil {
			return handBackShutdown()
		}
		retry, err := self.completeWithRetry(parent, job, confirmedLeaseExpiresAt, outcome)
		if err != nil {
			return fmt.Errorf("complete competition job %s: %w", job.JobId, err)
		}
		if retry {
			metricOutcome = "infrastructure_retry"
			glog.Infof("[competition]job %s retained for infrastructure retry\n", job.JobId)
		} else if outcome.Score != nil && outcome.Error == nil {
			metricOutcome = "succeeded"
		} else if outcome.Error != nil && outcome.Error.Kind == "submission" {
			metricOutcome = "submission_failed"
		}
		return nil
	}
	var readyOutcome *EvaluationOutcome
	evaluationReady := errors.New("competition evaluator result ready before cleanup dispatch")
	// Capture only: a retry callback must never re-enter completion SQL. The
	// private nonretryable sentinel withdraws dispatch after the engine unwinds.
	probeReadyEvaluation := func(host bool) bool {
		if self.evaluationCleanupForTest != nil {
			self.evaluationCleanupForTest(host)
		}
		select {
		case result := <-done:
			readyOutcome = &result.outcome
			return true
		default:
			return false
		}
	}
	for {
		select {
		case result := <-done:
			return finishEvaluation(result.outcome)
		case <-evaluationDone:
			// A closed child channel is one edge, not a spin or a fresh cleanup
			// allowance. Only the original scoring deadline enters budget cleanup.
			evaluationDone = nil
			observeBudget()
		case <-heartbeatTick:
			if firstHeartbeatTimer != nil {
				firstHeartbeatTimer = nil
				heartbeatTicker = time.NewTicker(heartbeatInterval)
				heartbeatTick = heartbeatTicker.C
			}
			if parent.Err() != nil {
				cancel()
				joinPreservingReceive()
				return handBackShutdown()
			}
			if observeBudget() {
				if probeReadyEvaluation(false) {
					return finishEvaluation(*readyOutcome)
				}
			}
			// Metadata owns the live worker parent, not the scoring deadline.
			// Its original per-call/total budgets and confirmed fences still win.
			hostExpiry := self.confirmedHostLeaseExpiresAt
			if existing != nil {
				// Existing custody is not positive fresh-work host eligibility.
				// Keep only the original acquisition-safe retry predicate.
				hostExpiry = time.Time{}
			}
			observation := newCompetitionHeartbeatOwnerObservation(parent, confirmedLeaseExpiresAt, hostExpiry)
			attemptStartedAt, err := retryCompetitionJobHeartbeatOperationObserved(parent, confirmedLeaseExpiresAt, hostExpiry, self.heartbeatSettings, func(ctx context.Context) error {
				if observeBudget() && probeReadyEvaluation(false) {
					return evaluationReady
				}
				if err := parent.Err(); err != nil {
					return err
				}
				return self.store.Heartbeat(ctx, self.settings, self.workerId, job.JobId)
			}, observation)
			if readyOutcome != nil {
				return finishEvaluation(*readyOutcome)
			}
			if err != nil {
				if parent.Err() != nil {
					cancel()
					joinPreservingReceive()
					return handBackShutdown()
				}
				cancel()
				joinPreservingReceive()
				err = withCompetitionHeartbeatOwner(err, observation)
				_ = self.handBackJob(job, "heartbeat_failed", err)
				return fmt.Errorf("heartbeat competition job %s: %w", job.JobId, safeCompetitionHeartbeatError(err))
			}
			// PostgreSQL computes renewal time after its lock/fence waits. The
			// successful public operation's start is a conservative committed bound.
			confirmedLeaseExpiresAt = attemptStartedAt.Add(time.Duration(self.settings.WorkerLeaseSeconds) * time.Second)
			if existing != nil {
				if self.evaluationHeartbeatForTest != nil {
					self.evaluationHeartbeatForTest()
				}
				continue
			}

			if observeBudget() {
				if probeReadyEvaluation(true) {
					return finishEvaluation(*readyOutcome)
				}
			}
			err = self.refreshHostHeartbeatWithOperation(parent, confirmedLeaseExpiresAt, func(ctx context.Context) error {
				if observeBudget() && probeReadyEvaluation(true) {
					return evaluationReady
				}
				if err := parent.Err(); err != nil {
					return err
				}
				return self.store.RegisterHost(ctx, self.settings, hostCheck)
			})
			if readyOutcome != nil {
				return finishEvaluation(*readyOutcome)
			}
			if err != nil {
				if parent.Err() != nil {
					cancel()
					joinPreservingReceive()
					return handBackShutdown()
				}
				cancel()
				joinPreservingReceive()
				_ = self.handBackJob(job, "host_heartbeat_failed", err)
				return fmt.Errorf("refresh evaluator host during job %s: %w", job.JobId, safeCompetitionHeartbeatError(err))
			}
			if self.evaluationHeartbeatForTest != nil {
				self.evaluationHeartbeatForTest()
			}
		case <-parent.Done():
			cancel()
			joinPreservingReceive()
			return handBackShutdown()
		}
	}
}

// Persists the same finished outcome without another claim or evaluation. Its
// detached, bounded metadata lifetime never renews expired authority or scoring.
func (self *Worker) completeWithRetry(parent context.Context, job *queuedJob, leaseExpiresAt time.Time, outcome EvaluationOutcome) (bool, error) {
	defer outcome.closeReceiveCustody()
	var retry bool
	_, err := retryCompetitionLeaseOperation(withCompetitionJobAuthority(context.WithoutCancel(parent), job), leaseExpiresAt, self.heartbeatSettings.CompletionRetry, func(ctx context.Context) error {
		completedRetry, err := self.store.Complete(ctx, self.settings, self.workerId, job.JobId, outcome)
		if err == nil {
			retry = completedRetry
		}
		return err
	})
	// Housekeeping cannot alter an acknowledged database result. Shutdown,
	// late/ambiguous completion or changed custody only preserves local bytes.
	if err == nil && parent.Err() == nil && outcome.receiveCustody != nil {
		if cleanupErr := outcome.receiveCustody.cleanup(parent, self.heartbeatSettings.ReceiveCleanup, job, outcome); cleanupErr != nil {
			competitionReceiveCleanupFailures.WithLabelValues("cleanup").Inc()
		}
	}
	return err == nil && retry, err
}

func (self *Worker) handBack(jobId server.Id, reason string, failures ...error) error {
	return self.handBackContext(context.Background(), jobId, reason, failures...)
}

// Recovery cleanup carries the exact claim even after evaluator cancellation.
func (self *Worker) handBackJob(job *queuedJob, reason string, failures ...error) error {
	return self.handBackContext(withCompetitionJobAuthority(context.Background(), job), job.JobId, reason, failures...)
}

// The bounded detached cleanup owns metadata persistence, never evaluation.
func (self *Worker) handBackContext(parent context.Context, jobId server.Id, reason string, failures ...error) error {
	timeout := self.heartbeatSettings.HandBackTimeout
	if timeout <= 0 {
		timeout = defaultCompetitionHeartbeatSettings().HandBackTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if len(failures) != 0 && failures[0] != nil {
		if store, ok := self.store.(competitionHeartbeatFailureStore); ok {
			return store.handBackWithFailure(ctx, self.workerId, jobId, reason, competitionHeartbeatFailureDetails(failures[0]))
		}
	}
	return self.store.HandBack(ctx, self.workerId, jobId, reason)
}

const (
	workloadSeedDomain   = "urnetwork-sim-latency-generator-v1\x00"
	maxProvidersFileSize = 1 * 1024 * 1024 * 1024
)

type workloadArtifact struct {
	Path           string
	Sha256         string
	Bytes          int64
	RemoveAfterUse bool
}

// WorkloadGenerator is the trusted round-fixture boundary. The interface also
// lets database tests avoid creating a complete providers file.
type WorkloadGenerator interface {
	Generate(context.Context, *Settings, server.Id, string) (workloadArtifact, error)
}

// Generates round fixtures inside the API process without depending on the
// evaluator host.
type ControlPlaneWorkloadGenerator struct{}

// Generates the exact simulator workload in an API-local temporary file. The
// caller archives it before committing its immutable identity, so no evaluator
// host executable or filesystem is part of API round creation.
func (self ControlPlaneWorkloadGenerator) Generate(_ context.Context, settings *Settings, _ server.Id, seedHex string) (artifact workloadArtifact, err error) {
	seed, err := workloadSeed(seedHex)
	if err != nil {
		return artifact, err
	}
	workloadBytes, err := GenerateSimLatencyWorkload(
		seed,
		settings.EvaluationPolicy.ProviderCount,
		settings.EvaluationPolicy.ClientPoolSize,
		float64(settings.EvaluationPolicy.ArrivalsPerMinute),
		settings.EvaluationPolicy.QualityWindowSize,
	)
	if err != nil {
		return artifact, err
	}
	defer clear(workloadBytes)
	temporary, err := os.CreateTemp("", "urnetwork-competition-providers-*.yml")
	if err != nil {
		return artifact, err
	}
	temporaryPath := temporary.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0600); err != nil {
		temporary.Close()
		return artifact, err
	}
	if _, err := temporary.Write(workloadBytes); err != nil {
		temporary.Close()
		return artifact, err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return artifact, err
	}
	if err := temporary.Close(); err != nil {
		return artifact, err
	}
	if len(workloadBytes) == 0 || maxProvidersFileSize < int64(len(workloadBytes)) {
		return artifact, errors.New("generated providers file is empty or oversized")
	}
	digest := sha256.Sum256(workloadBytes)
	keep = true
	return workloadArtifact{
		Path: temporaryPath, Sha256: hex.EncodeToString(digest[:]),
		Bytes: int64(len(workloadBytes)), RemoveAfterUse: true,
	}, nil
}

func generateRoundWorkload(ctx context.Context, settings *Settings, roundId server.Id, seedHex string) (workloadArtifact, error) {
	generator := settings.workloadGenerator
	if generator == nil {
		generator = ControlPlaneWorkloadGenerator{}
	}
	artifact, err := generator.Generate(ctx, settings, roundId, seedHex)
	if err != nil {
		return workloadArtifact{}, err
	}
	if !filepath.IsAbs(artifact.Path) || !sha256Pattern.MatchString(artifact.Sha256) || artifact.Bytes <= 0 {
		return workloadArtifact{}, errors.New("workload generator returned an invalid artifact identity")
	}
	return artifact, nil
}

func workloadSeed(seedHex string) (int64, error) {
	seed, err := hex.DecodeString(seedHex)
	if err != nil || len(seed) != 32 {
		return 0, errors.New("round seed is malformed")
	}
	defer clear(seed)
	h := sha256.New()
	h.Write([]byte(workloadSeedDomain))
	h.Write(seed)
	digest := h.Sum(nil)
	value := binary.BigEndian.Uint64(digest[:8]) & math.MaxInt64
	if value == 0 {
		value = 1
	}
	return int64(value), nil
}

func readRoundWorkload(ctx context.Context, settings *Settings, round *roundRecord) ([]byte, error) {
	if settings == nil || round == nil || !sha256Pattern.MatchString(round.ProvidersSha256) {
		return nil, errors.New("round workload identity is missing")
	}
	expected := filepath.Join(settings.ArtifactRoot, "rounds", round.RoundId.String(), "providers.yml")
	if round.ProvidersPath != expected {
		return nil, errors.New("round workload path does not match its immutable identity")
	}
	bytes, err := readRegularFile(round.ProvidersPath, maxProvidersFileSize)
	if err != nil {
		if settings.artifactArchive == nil {
			return nil, err
		}

		return settings.artifactArchive.ReadRoundWorkload(ctx, settings, round)
	}
	digest := sha256.Sum256(bytes)
	if hex.EncodeToString(digest[:]) != round.ProvidersSha256 {
		clear(bytes)
		return nil, errors.New("round workload hash mismatch")
	}
	return bytes, nil
}

const (
	apexAdapterStateSchema = 1
	apexSubmissionFeeUsd   = 20
	apexResponseLimit      = 4 * 1024 * 1024
)

var apexSubmissionIdPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,191}$`)

// ApexAdapterRecord is the durable boundary between one Apex admission and the
// immutable job accepted by the competition API. Production records are paid;
// staging records are explicitly fee-free. PrivateScore is owner-only feedback,
// never publication or approval. Public outcomes require finalized publication.
type ApexAdapterRecord struct {
	Reevaluation          *model.CompetitionJobReevaluationCycle `json:"reevaluation,omitempty"`
	ReevaluationHistory   []ApexReevaluationObservation          `json:"reevaluation_history,omitempty"`
	Sequence              uint64                                 `json:"sequence"`
	SubmissionId          string                                 `json:"submission_id"`
	InputPatchSha256      string                                 `json:"input_patch_sha256"`
	RoundId               server.Id                              `json:"round_id,omitempty"`
	JobId                 server.Id                              `json:"job_id,omitempty"`
	CanonicalPatchSha256  string                                 `json:"canonical_patch_sha256,omitempty"`
	StatusUrl             string                                 `json:"status_url,omitempty"`
	Staging               bool                                   `json:"staging"`
	FeeUsd                int                                    `json:"fee_usd"`
	FeeReceipt            string                                 `json:"fee_receipt,omitempty"`
	State                 string                                 `json:"state"`
	EvaluationStatus      string                                 `json:"evaluation_status,omitempty"`
	EvaluationFailure     *EvaluationFailure                     `json:"evaluation_failure,omitempty"`
	Published             bool                                   `json:"published"`
	Winner                bool                                   `json:"winner,omitempty"`
	HonestyReview         string                                 `json:"honesty_review,omitempty"`
	PrivateScore          *ScoreResult                           `json:"private_score,omitempty"`
	PrivateScoreRefreshAt *time.Time                             `json:"private_score_refresh_at,omitempty"`
	Score                 *ScoreResult                           `json:"score,omitempty"`
	EvalError             *CompetitionError                      `json:"eval_error,omitempty"`
	SubmittedAt           time.Time                              `json:"submitted_at"`
	UpdatedAt             time.Time                              `json:"updated_at"`
	DecisionMode          string                                 `json:"decision_mode,omitempty"`
	RequiredApiCapability string                                 `json:"required_api_capability,omitempty"`
	CompetitionId         string                                 `json:"competition_id,omitempty"`
}

type apexAdapterState struct {
	ReevaluationRefreshCursor int                  `json:"reevaluation_refresh_cursor,omitempty"`
	ReevaluationRefreshNext   bool                 `json:"reevaluation_refresh_next,omitempty"`
	ReevaluationRefreshAt     map[string]time.Time `json:"reevaluation_refresh_at,omitempty"`
	Schema                    int                  `json:"schema"`
	NextSequence              uint64               `json:"next_sequence"`
	PrivateScoreRefreshNext   bool                 `json:"private_score_refresh_next,omitempty"`
	Records                   []ApexAdapterRecord  `json:"records"`
}

// ApexAdapterFileStore persists the emulator's admission identity in one
// fsync-and-rename state file. Methods are safe for concurrent goroutines and
// cooperating processes on the evaluator host.
type ApexAdapterFileStore struct {
	reevaluationSettings apexReevaluationRefreshSettings
	directory            string
	stateLock            sync.Mutex
}

// NewApexAdapterFileStore opens or creates a private state directory. Symlinks
// and group/world-writable directories are rejected before credentials or
// submission identities can be written.
func NewApexAdapterFileStore(directory string) (*ApexAdapterFileStore, error) {
	if strings.TrimSpace(directory) == "" {
		return nil, errors.New("Apex adapter state directory is required")
	}
	absDirectory, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDirectory, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(absDirectory)
	if err != nil || !info.IsDir() || info.Mode()&0077 != 0 {
		return nil, errors.New("Apex adapter state directory must be private and must not be a symlink")
	}
	store := &ApexAdapterFileStore{directory: absDirectory, reevaluationSettings: defaultApexReevaluationRefreshSettings()}
	if err := store.read(func(*apexAdapterState) error { return nil }); err != nil {
		return nil, err
	}
	return store, nil
}

// BeginSubmission durably assigns FIFO order before any fee or network side
// effect. Reuse is idempotent only for byte-identical patch input.
func (self *ApexAdapterFileStore) BeginSubmission(submissionId string, patchSha256 string, now time.Time) (*ApexAdapterRecord, error) {
	if !apexSubmissionIdPattern.MatchString(submissionId) || !sha256Pattern.MatchString(patchSha256) {
		return nil, errors.New("Apex submission identity is malformed")
	}
	var result ApexAdapterRecord
	err := self.update(func(state *apexAdapterState) error {
		for i := range state.Records {
			record := &state.Records[i]
			if record.SubmissionId != submissionId {
				continue
			}
			if record.InputPatchSha256 != patchSha256 {
				return errors.New("Apex submission id is already bound to different patch bytes")
			}
			result = *record
			return nil
		}
		state.NextSequence++
		result = ApexAdapterRecord{
			Sequence:         state.NextSequence,
			SubmissionId:     submissionId,
			InputPatchSha256: patchSha256,
			FeeUsd:           apexSubmissionFeeUsd,
			State:            "pending_fee",
			SubmittedAt:      now.UTC(),
			UpdatedAt:        now.UTC(),
		}
		state.Records = append(state.Records, result)
		return nil
	})
	if err != nil {
		return nil, err
	}
	result = apexAdapterRecordView(result)
	return &result, nil
}

// RecordFee binds the idempotent payment receipt before admission is retried.
func (self *ApexAdapterFileStore) RecordFee(submissionId string, receipt string, now time.Time) (*ApexAdapterRecord, error) {
	if strings.TrimSpace(receipt) == "" {
		return nil, errors.New("Apex fee receipt is required")
	}
	return self.changeRecord(submissionId, func(record *ApexAdapterRecord) error {
		if record.FeeReceipt != "" && record.FeeReceipt != receipt {
			return errors.New("Apex submission fee receipt changed")
		}
		record.FeeReceipt = receipt
		if record.JobId == (server.Id{}) {
			record.State = "pending_admission"
		}
		record.UpdatedAt = now.UTC()
		return nil
	})
}

// RecordRound freezes the open round before money is collected. A retry after
// close must fail against that round rather than silently buying admission to
// the next epoch. Epoch-zero staging admissions are explicitly fee-free.
func (self *ApexAdapterFileStore) RecordRound(
	submissionId string,
	roundId server.Id,
	staging bool,
	now time.Time,
) (*ApexAdapterRecord, error) {
	return self.recordRound(submissionId, RoundResult{RoundId: roundId, Staging: staging}, "", now)
}

// Freezes the admission contract alongside the round before the fee side effect.
func (self *ApexAdapterFileStore) recordRound(submissionId string, round RoundResult, competitionId string, now time.Time) (*ApexAdapterRecord, error) {
	roundId, staging := round.RoundId, round.Staging
	if round.DecisionMode == "" {
		competitionId = ""
	}
	if roundId == (server.Id{}) {
		return nil, errors.New("Apex submission round id is required")
	}
	return self.changeRecord(submissionId, func(record *ApexAdapterRecord) error {
		if record.RoundId != (server.Id{}) && (record.RoundId != roundId || record.Staging != staging ||
			record.DecisionMode != round.DecisionMode || record.RequiredApiCapability != round.RequiredApiCapability || record.CompetitionId != competitionId) {
			return errors.New("Apex submission round id changed")
		}
		if staging && record.FeeReceipt != "" {
			return errors.New("paid Apex submission cannot become a staging admission")
		}
		record.RoundId = roundId
		record.Staging = staging
		record.DecisionMode = round.DecisionMode
		record.RequiredApiCapability = round.RequiredApiCapability
		record.CompetitionId = competitionId
		if staging {
			record.FeeUsd = 0
			record.State = "pending_admission"
		} else {
			record.FeeUsd = apexSubmissionFeeUsd
			record.State = "pending_fee"
		}
		record.UpdatedAt = now.UTC()
		return nil
	})
}

// RecordAdmission freezes the first API identity and rejects a retry that maps
// the same Apex submission to any different competition job.
func (self *ApexAdapterFileStore) RecordAdmission(submissionId string, accepted ScoreAcceptedResult, now time.Time) (*ApexAdapterRecord, error) {
	if accepted.JobId == (server.Id{}) || accepted.RoundId == (server.Id{}) || !sha256Pattern.MatchString(accepted.PatchSha256) || accepted.StatusUrl == "" {
		return nil, errors.New("competition API returned a malformed admission identity")
	}
	if accepted.State != "queued" && accepted.State != "running" && accepted.State != "completed" {
		return nil, errors.New("competition API returned an invalid admission state")
	}
	return self.changeRecordInState(submissionId, func(state *apexAdapterState, record *ApexAdapterRecord) error {
		if !record.Staging && record.FeeReceipt == "" {
			return errors.New("competition admission cannot precede fee collection")
		}
		if accepted.Staging != record.Staging {
			return errors.New("competition API changed the staging admission identity")
		}
		if accepted.DecisionMode != record.DecisionMode || accepted.RequiredApiCapability != record.RequiredApiCapability {
			return errors.New("competition API changed the immutable admission contract")
		}
		if record.DecisionMode != "" && accepted.StatusUrl != "/competition/v2/score/"+accepted.JobId.String() {
			return errors.New("competition API returned a noncanonical v2 status URL")
		}
		if record.RoundId != (server.Id{}) && record.RoundId != accepted.RoundId {
			return errors.New("competition API admitted the submission to a different round")
		}
		alreadyAdmitted := record.JobId != (server.Id{})
		if alreadyAdmitted && (record.JobId != accepted.JobId || record.RoundId != accepted.RoundId ||
			record.CanonicalPatchSha256 != accepted.PatchSha256 || record.StatusUrl != accepted.StatusUrl) {
			return errors.New("competition API changed an immutable admission identity")
		}
		record.JobId = accepted.JobId
		record.RoundId = accepted.RoundId
		record.CanonicalPatchSha256 = accepted.PatchSha256
		record.StatusUrl = accepted.StatusUrl
		if !alreadyAdmitted {
			record.State = accepted.State
			// Admission predates the additive polling status. In particular,
			// cache-hit state completed is outcome-neutral until the job endpoint
			// supplies evaluation_status or a published outcome.
			if accepted.State == "completed" {
				record.EvaluationStatus = ""
			} else {
				record.EvaluationStatus = scoreJobEvaluationStatus(accepted.State)
			}
			record.EvaluationFailure = nil
		}
		record.UpdatedAt = now.UTC()
		return reconcileApexJobAssociations(state, record.JobId, now)
	})
}

// Checks the legacy public state and the outcome-neutral lifecycle projection
// together. Completed is deliberately ambiguous only on the legacy field: the
// additive status may distinguish a terminal failure from completed scoring.
func scoreJobEvaluationStatusMatchesState(state string, status string) bool {
	switch state {
	case "queued":
		return status == "queued"
	case "running":
		return status == "running"
	case "completed":
		return status == "completed" || status == "failed"
	case "succeeded":
		return status == "completed"
	case "failed":
		return status == "failed"
	case "canceled":
		return status == "canceled"
	default:
		return false
	}
}

// Rejects a poll that combines mutually exclusive lifecycle, score, and error
// evidence. A sanitized failure summary is terminal metadata, not publication
// of the embargoed evaluator result.
func validateScoreJobPoll(job ScoreJobResult) error {
	if job.Reevaluation != nil {
		if err := model.ValidateCompetitionJobReevaluationCycle(job.Reevaluation); err != nil {
			return err
		}
		if job.Reevaluation.JobId != job.JobId || job.Reevaluation.RoundId != job.RoundId || job.Reevaluation.PatchSha256 != job.PatchSha256 {
			return ErrConflict
		}
	}
	if !scoreJobEvaluationStatusMatchesState(job.State, job.EvaluationStatus) {
		return errors.New("competition poll returned contradictory evaluation state")
	}
	if job.EvaluationFailure != nil {
		expected := scoreJobEvaluationFailure(job.EvaluationStatus, &CompetitionError{
			Kind: job.EvaluationFailure.Kind,
			Code: job.EvaluationFailure.Code,
		})
		if expected == nil || job.EvaluationFailure.Retriable ||
			expected.Kind != job.EvaluationFailure.Kind || expected.Code != job.EvaluationFailure.Code {
			return errors.New("competition poll returned an invalid evaluation failure summary")
		}
	}

	stagingDiscard := isStagingDiscardedJob(job)
	if job.Score != nil {
		privateScore := job.State == "completed" && !job.Staging && privateScoreProjectionMatches(job.Score)
		if (job.State != "succeeded" && !privateScore) || job.EvaluationStatus != "completed" ||
			job.EvaluationFailure != nil || job.EvalError != nil || validateScore(job.Score) != nil {
			return errors.New("competition poll returned an invalid published score")
		}
		return nil
	}
	if job.EvalError != nil {
		if stagingDiscard {
			if job.EvaluationStatus != "canceled" || job.EvaluationFailure != nil ||
				validateEvaluationError(job.EvalError) != nil {
				return errors.New("competition poll returned an invalid staging cancellation")
			}
			return nil
		}
		if job.State != "failed" || job.EvaluationStatus != "failed" ||
			job.EvalError.Retriable || validateEvaluationError(job.EvalError) != nil {
			return errors.New("competition poll returned an invalid published error")
		}
		expected := scoreJobEvaluationFailure(job.EvaluationStatus, job.EvalError)
		if (expected == nil) != (job.EvaluationFailure == nil) ||
			expected != nil && (expected.Kind != job.EvaluationFailure.Kind || expected.Code != job.EvaluationFailure.Code) {
			return errors.New("competition poll returned inconsistent failure details")
		}
		return nil
	}
	if job.State == "succeeded" || job.State == "failed" || job.State == "canceled" {
		return errors.New("competition poll returned a terminal state without its published outcome")
	}
	return nil
}

// Supplies the strictly limited projection available from a pre-upgrade API
// response. Legacy completed stays outcome-neutral because it cannot prove
// whether the hidden terminal result succeeded or failed.
func normalizeLegacyScoreJobPoll(job *ScoreJobResult) error {
	if job.EvaluationStatus != "" {
		return nil
	}
	if job.EvaluationFailure != nil {
		return errors.New("competition poll returned a failure summary without evaluation status")
	}
	job.EvaluationStatus = scoreJobEvaluationStatus(job.State)
	if job.EvaluationStatus == "" {
		return errors.New("competition poll returned an invalid legacy state")
	}
	if job.EvaluationStatus == "failed" && job.EvalError != nil {
		evalError := *job.EvalError
		evalError.Retriable = false
		job.EvalError = &evalError
		job.EvaluationFailure = scoreJobEvaluationFailure(job.EvaluationStatus, job.EvalError)
	}
	return nil
}

// Private completed production feedback never sets Published, Score or winner
// approval. Finalized staging publishes through its job endpoint; production
// public outcomes still require finalized leaderboard reconciliation.
func (self *ApexAdapterFileStore) RecordPoll(submissionId string, job ScoreJobResult, now time.Time) (*ApexAdapterRecord, error) {
	return self.changeRecordInState(submissionId, func(state *apexAdapterState, selected *ApexAdapterRecord) error {
		if selected.JobId == (server.Id{}) || selected.JobId != job.JobId {
			return errors.New("competition poll changed an immutable job identity")
		}
		updateRecord := func(record *ApexAdapterRecord) error {
			return recordApexReevaluationAwarePoll(record, job, now)
		}
		for i := range state.Records {
			record := &state.Records[i]
			if record.JobId != selected.JobId {
				continue
			}
			if !apexAdapterJobIdentityMatches(*selected, *record) {
				return errors.New("competition cached job changed an immutable admission association")
			}
			if err := updateRecord(record); err != nil {
				return err
			}
		}
		return reconcileApexJobAssociations(state, selected.JobId, now)
	})
}

// Authenticates winner consistency without interpreting normalized versus raw
// historical ranking. Entries already carry the server's frozen order. Old
// no-winner staging boards remain valid even when they contain eligible scores.
func validateApexLeaderboard(leaderboard LeaderboardResult) error {
	if leaderboard.Status != "finalized" || leaderboard.RoundId == (server.Id{}) || leaderboard.FinalizedAt.IsZero() {
		return errors.New("Apex reconciliation received a non-finalized leaderboard")
	}
	winnerCount := 0
	var firstEligibleJobId *server.Id
	for _, entry := range leaderboard.Entries {
		if err := validateScore(&entry.Score); err != nil {
			return fmt.Errorf("Apex reconciliation received an invalid leaderboard score: %w", err)
		}
		eligible := entry.Score.Placeable && len(entry.Score.Gates) != 0
		if !leaderboard.Staging {
			eligible = eligible && entry.Score.TakeoverEligible &&
				entry.Score.Significance.StatisticallySignificant &&
				entry.Score.Significance.RecommendedNextEpochTakeoverMarginSupported
		}
		for _, gate := range entry.Score.Gates {
			eligible = eligible && gate.Passed
		}
		if eligible && firstEligibleJobId == nil {
			jobId := entry.JobId
			firstEligibleJobId = &jobId
		}
		matchesWinner := leaderboard.WinnerJobId != nil && *leaderboard.WinnerJobId == entry.JobId
		if entry.Winner != matchesWinner {
			return errors.New("Apex reconciliation received inconsistent leaderboard winner identities")
		}
		if leaderboard.Staging {
			if entry.HonestyReview != "not_reviewed" &&
				!(entry.Winner && entry.HonestyReview == "approved") {
				return errors.New("Apex reconciliation received staging honesty-review state")
			}
		} else {
			switch entry.HonestyReview {
			case "approved":
				if !entry.Winner {
					return errors.New("Apex reconciliation received an approved non-winner")
				}
			case "not_reviewed", "rejected":
			default:
				return errors.New("Apex reconciliation received an invalid honesty-review state")
			}
			if entry.Winner && entry.HonestyReview != "approved" {
				return errors.New("Apex reconciliation received an unapproved production winner")
			}
		}
		if entry.Winner {
			if !eligible {
				return errors.New("Apex reconciliation received an ineligible winner")
			}
			winnerCount++
		}
	}
	if leaderboard.WinnerJobId != nil {
		if winnerCount != 1 {
			return errors.New("Apex reconciliation received a winner missing its unique leaderboard entry")
		}
		if leaderboard.Staging && (firstEligibleJobId == nil || *firstEligibleJobId != *leaderboard.WinnerJobId) {
			return errors.New("Apex reconciliation received a staging winner behind an eligible candidate")
		}
	}
	return nil
}

// Publishes only internally consistent finalized results, then authenticates
// every returned job, patch, and staging admission identity before persisting.
func (self *ApexAdapterFileStore) ReconcileLeaderboard(leaderboards SeasonLeaderboardResult, now time.Time) error {
	return self.update(func(state *apexAdapterState) error {
		jobIdRecords := map[server.Id][]*ApexAdapterRecord{}
		for i := range state.Records {
			record := &state.Records[i]
			if record.JobId != (server.Id{}) {
				jobIdRecords[record.JobId] = append(jobIdRecords[record.JobId], record)
			}
		}
		seenJobIds := map[server.Id]bool{}
		for _, leaderboard := range leaderboards.Epochs {
			if err := validateApexLeaderboard(leaderboard); err != nil {
				return err
			}
			for _, entry := range leaderboard.Entries {
				if seenJobIds[entry.JobId] {
					return errors.New("Apex reconciliation received a duplicate leaderboard job")
				}
				seenJobIds[entry.JobId] = true
				records, ok := jobIdRecords[entry.JobId]
				if !ok {
					return fmt.Errorf("leaderboard job %s is not an admitted Apex submission", entry.JobId)
				}
				for _, record := range records {
					if record.RoundId != leaderboard.RoundId || record.CanonicalPatchSha256 != entry.PatchSha256 {
						return errors.New("leaderboard changed an immutable Apex submission identity")
					}
					if record.Staging != leaderboard.Staging {
						return errors.New("leaderboard changed the staging admission identity")
					}
					if record.DecisionMode != "" {
						return errors.New("legacy leaderboard cannot reinterpret a v2 provisional reward")
					}
					if record.EvaluationStatus == "failed" || record.EvaluationStatus == "canceled" {
						return errors.New("leaderboard score contradicts the terminal evaluation status")
					}
					score := entry.Score
					if err := validateApexJobObservation(*record, ApexAdapterRecord{Score: &score, EvaluationStatus: "completed"}); err != nil {
						return err
					}
					if record.PrivateScore != nil {
						if err := recordApexPrivateScore(record, ScoreJobResult{State: "succeeded", EvaluationStatus: "completed", Score: &score}); err != nil {
							return err
						}
					}
					record.Score = &score
					record.PrivateScore = nil
					record.PrivateScoreRefreshAt = nil
					record.EvaluationStatus = "completed"
					record.EvaluationFailure = nil
					record.Published = true
					record.Winner = entry.Winner
					record.HonestyReview = entry.HonestyReview
					record.State = "published"
					record.UpdatedAt = now.UTC()
				}
			}
		}
		return nil
	})
}

// Get returns a copy so callers cannot mutate durable state without a store
// transaction.
func (self *ApexAdapterFileStore) Get(submissionId string) (*ApexAdapterRecord, error) {
	var result *ApexAdapterRecord
	err := self.read(func(state *apexAdapterState) error {
		for i := range state.Records {
			if state.Records[i].SubmissionId == submissionId {
				record := apexAdapterRecordView(state.Records[i])
				result = &record
				return nil
			}
		}
		return os.ErrNotExist
	})
	return result, err
}

// Pending returns admitted records in the original durable FIFO order.
func (self *ApexAdapterFileStore) Pending() ([]ApexAdapterRecord, error) {
	var records []ApexAdapterRecord
	err := self.read(func(state *apexAdapterState) error {
		for _, record := range state.Records {
			if !apexAdapterRecordPending(record) {
				continue
			}
			record = apexAdapterRecordView(record)
			record.PrivateScore = nil
			record.Score = nil
			record.EvalError = nil
			records = append(records, record)
		}
		sort.Slice(records, func(i int, j int) bool { return records[i].Sequence < records[j].Sequence })
		return nil
	})
	return records, err
}

func (self *ApexAdapterFileStore) changeRecord(
	submissionId string,
	change func(*ApexAdapterRecord) error,
) (*ApexAdapterRecord, error) {
	return self.changeRecordInState(submissionId, func(_ *apexAdapterState, record *ApexAdapterRecord) error {
		return change(record)
	})
}

// Association-aware changes share one atomic state transaction; a job poll may
// update only the admissions already durably bound to its exact identity.
func (self *ApexAdapterFileStore) changeRecordInState(
	submissionId string,
	change func(*apexAdapterState, *ApexAdapterRecord) error,
) (*ApexAdapterRecord, error) {
	var result ApexAdapterRecord
	err := self.update(func(state *apexAdapterState) error {
		for i := range state.Records {
			record := &state.Records[i]
			if record.SubmissionId != submissionId {
				continue
			}
			if err := change(state, record); err != nil {
				return err
			}
			result = *record
			return nil
		}
		return os.ErrNotExist
	})
	if err != nil {
		return nil, err
	}
	result = apexAdapterRecordView(result)
	return &result, nil
}

// Returns a compatibility view of a saved adapter record without mutating the
// durable document. Old records lacked evaluation_status and may contain a
// terminal infrastructure error whose historical retry flag was true.
func apexAdapterRecordView(record ApexAdapterRecord) ApexAdapterRecord {
	if record.EvaluationStatus == "" {
		switch {
		case record.Score != nil:
			record.EvaluationStatus = "completed"
		case record.EvalError != nil:
			record.EvaluationStatus = "failed"
		case record.State == "completed":
			// A legacy completed poll carried no success/failure projection.
		default:
			record.EvaluationStatus = scoreJobEvaluationStatus(record.State)
		}
	}
	if record.EvaluationStatus == "failed" && record.EvalError != nil {
		evalError := *record.EvalError
		evalError.Retriable = false
		record.EvalError = &evalError
		if record.EvaluationFailure == nil {
			record.EvaluationFailure = scoreJobEvaluationFailure(record.EvaluationStatus, record.EvalError)
		}
	}
	return record
}

func (self *ApexAdapterFileStore) read(read func(*apexAdapterState) error) error {
	return self.withState(false, read)
}

func (self *ApexAdapterFileStore) update(change func(*apexAdapterState) error) error {
	return self.withState(true, change)
}

func (self *ApexAdapterFileStore) withState(write bool, operation func(*apexAdapterState) error) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	lockPath := filepath.Join(self.directory, "adapter.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	statePath := filepath.Join(self.directory, "adapter-state.json")
	state := apexAdapterState{Schema: apexAdapterStateSchema}
	encoded, err := os.ReadFile(statePath)
	if err == nil {
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&state); err != nil {
			return fmt.Errorf("decode Apex adapter state: %w", err)
		}
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return errors.New("decode Apex adapter state: trailing JSON")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if state.Schema != apexAdapterStateSchema {
		return fmt.Errorf("unsupported Apex adapter state schema %d", state.Schema)
	}
	if err := validateApexAdapterState(&state); err != nil {
		return err
	}
	if err := operation(&state); err != nil || !write {
		return err
	}
	if err := validateApexAdapterState(&state); err != nil {
		return err
	}
	encoded, err = json.MarshalIndent(&state, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	temporary, err := os.OpenFile(filepath.Join(self.directory, "adapter-state.json.new"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return errors.New("stale Apex adapter state transaction exists")
	}
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	committed := false
	defer func() {
		_ = temporary.Close()
		if !committed {
			_ = os.Remove(temporaryPath)
		}
	}()
	if _, err := temporary.Write(encoded); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, statePath); err != nil {
		return err
	}
	directoryFile, err := os.Open(self.directory)
	if err != nil {
		return err
	}
	if err := directoryFile.Sync(); err != nil {
		_ = directoryFile.Close()
		return err
	}
	if err := directoryFile.Close(); err != nil {
		return err
	}
	committed = true
	return nil
}

func validateApexAdapterState(state *apexAdapterState) error {
	if err := validateApexReevaluationRefreshState(state); err != nil {
		return err
	}
	seenSubmissionIds := map[string]bool{}
	jobIdRecords := map[server.Id]ApexAdapterRecord{}
	lastSequence := uint64(0)
	for _, record := range state.Records {
		if err := validateApexReevaluationRecord(record); err != nil {
			return err
		}
		if record.DecisionMode != "" || record.RequiredApiCapability != "" || record.CompetitionId != "" {
			if record.DecisionMode != model.CompetitionDecisionModeV2 || !model.SupportsCompetitionAutomationCapability(record.RequiredApiCapability) ||
				!tokenNamePattern.MatchString(record.CompetitionId) || record.Winner || record.HonestyReview != "" {
				return errors.New("Apex adapter state contains an invalid v2 contract or fabricated legacy approval")
			}
		}
		if !apexSubmissionIdPattern.MatchString(record.SubmissionId) || !sha256Pattern.MatchString(record.InputPatchSha256) ||
			record.Sequence <= lastSequence || record.Sequence > state.NextSequence || seenSubmissionIds[record.SubmissionId] ||
			(record.Staging && (record.FeeUsd != 0 || record.FeeReceipt != "")) ||
			(!record.Staging && record.FeeUsd != apexSubmissionFeeUsd) ||
			record.SubmittedAt.IsZero() || record.UpdatedAt.Before(record.SubmittedAt) {
			return errors.New("Apex adapter state contains an invalid submission record")
		}
		if record.JobId != (server.Id{}) {
			if record.RoundId == (server.Id{}) || !sha256Pattern.MatchString(record.CanonicalPatchSha256) || record.StatusUrl == "" {
				return errors.New("Apex adapter state contains an invalid job identity")
			}
			if previous, exists := jobIdRecords[record.JobId]; exists {
				if !apexAdapterJobIdentityMatches(previous, record) {
					return errors.New("Apex adapter cached job has inconsistent immutable admission associations")
				}
				if err := validateApexJobObservation(previous, record); err != nil {
					return err
				}
			}
			if previous, exists := jobIdRecords[record.JobId]; !exists || apexJobObservationRank(record) > apexJobObservationRank(previous) {
				jobIdRecords[record.JobId] = record
			}
		} else if record.EvaluationStatus != "" || record.EvaluationFailure != nil || record.PrivateScore != nil || record.PrivateScoreRefreshAt != nil {
			return errors.New("Apex adapter state contains evaluation state before admission")
		}
		if record.EvaluationStatus != "" {
			if record.State != "published" && !scoreJobEvaluationStatusMatchesState(record.State, record.EvaluationStatus) {
				return errors.New("Apex adapter state contains contradictory evaluation state")
			}
			if record.State == "published" && record.EvaluationStatus != "completed" {
				return errors.New("Apex adapter state contains a contradictory published state")
			}
		}
		if record.EvaluationFailure != nil {
			expected := scoreJobEvaluationFailure(record.EvaluationStatus, &CompetitionError{
				Kind: record.EvaluationFailure.Kind,
				Code: record.EvaluationFailure.Code,
			})
			if expected == nil || record.EvaluationFailure.Retriable {
				return errors.New("Apex adapter state contains an invalid evaluation failure summary")
			}
		}
		if !record.Published && (record.Score != nil || record.EvalError != nil) {
			return errors.New("Apex adapter state contains an unpublished outcome")
		}
		if record.PrivateScore != nil && (record.Staging || record.Published ||
			record.EvaluationStatus != "completed" || record.EvaluationFailure != nil ||
			!privateScoreProjectionMatches(record.PrivateScore)) {
			return errors.New("Apex adapter state contains invalid private completed-score feedback")
		}
		if record.PrivateScoreRefreshAt != nil && (record.PrivateScoreRefreshAt.IsZero() || !apexPrivateScoreRefreshEligible(record)) {
			return errors.New("Apex adapter state contains an invalid private score refresh schedule")
		}
		if record.Published && (record.Score == nil) == (record.EvalError == nil) {
			return errors.New("Apex adapter published a submission without exactly one outcome")
		}
		if record.Score != nil && record.EvaluationStatus != "" &&
			(record.EvaluationStatus != "completed" || record.EvaluationFailure != nil) {
			return errors.New("Apex adapter score contradicts its evaluation status")
		}
		if record.EvalError != nil && (!record.Staging && record.DecisionMode == "" ||
			record.EvalError.Retriable && record.EvaluationStatus != "" ||
			validateEvaluationError(record.EvalError) != nil) {
			return errors.New("Apex adapter state contains an invalid staging evaluation error")
		}
		if record.EvalError != nil && record.EvaluationStatus != "" {
			expected := scoreJobEvaluationFailure(record.EvaluationStatus, record.EvalError)
			if record.EvaluationStatus != "failed" || (expected == nil) != (record.EvaluationFailure == nil) ||
				expected != nil && (expected.Kind != record.EvaluationFailure.Kind || expected.Code != record.EvaluationFailure.Code) {
				return errors.New("Apex adapter error contradicts its evaluation status")
			}
		}
		seenSubmissionIds[record.SubmissionId] = true
		lastSequence = record.Sequence
	}
	return nil
}

// ApexFeeCollector must implement idempotency on submissionId. A retry after a
// process crash may call CollectOnce again before the local receipt is durable.
type ApexFeeCollector interface {
	CollectOnce(ctx context.Context, submissionId string, feeUsd int) (receipt string, err error)
}

// ApexAdapterOptions exposes retry hooks so the conformance suite can force
// every backpressure transition without timing or scheduler dependence.
type ApexAdapterOptions struct {
	HttpClient      *http.Client
	MaxAttempts     int
	Wait            func(context.Context, time.Duration) error
	Now             func() time.Time
	V2CompetitionId string
	// Minimum interval between refreshes when a completed production job's
	// replica still omits private feedback. Zero selects the default; negative
	// is invalid. The durable schedule also backs off failed refresh requests.
	PrivateScoreRefreshEvery time.Duration
}

// ApexAdapter maps production and fee-free evaluated staging admissions onto
// the authenticated async API. It has no evaluator, hidden-seed, MinIO,
// Docker, or operator privileges.
type ApexAdapter struct {
	baseUrl                  *url.URL
	submitterJwt             string
	store                    *ApexAdapterFileStore
	feeCollector             ApexFeeCollector
	httpClient               *http.Client
	maxAttempts              int
	wait                     func(context.Context, time.Duration) error
	now                      func() time.Time
	v2CompetitionId          string
	privateScoreRefreshEvery time.Duration
}

// NewApexAdapter constructs a fail-closed adapter. The bearer token is kept in
// memory and is sent only to the exact configured API origin.
func NewApexAdapter(
	baseUrl string,
	submitterJwt string,
	store *ApexAdapterFileStore,
	feeCollector ApexFeeCollector,
	options ApexAdapterOptions,
) (*ApexAdapter, error) {
	parsed, err := url.Parse(baseUrl)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("Apex adapter API URL must be an absolute origin")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	if parsed.Scheme != "https" && parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost" {
		return nil, errors.New("Apex adapter requires HTTPS outside loopback conformance tests")
	}
	if strings.TrimSpace(submitterJwt) == "" || store == nil || feeCollector == nil {
		return nil, errors.New("Apex adapter token, durable store, and fee collector are required")
	}
	defaults := DefaultApexAdapterOptions()
	if options.HttpClient == nil {
		options.HttpClient = defaults.HttpClient
	}
	httpClient := *options.HttpClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if options.MaxAttempts == 0 {
		options.MaxAttempts = defaults.MaxAttempts
	}
	if options.MaxAttempts < 1 || options.MaxAttempts > 20 {
		return nil, errors.New("Apex adapter max attempts must be between 1 and 20")
	}
	if options.PrivateScoreRefreshEvery == 0 {
		options.PrivateScoreRefreshEvery = defaults.PrivateScoreRefreshEvery
	}
	if options.PrivateScoreRefreshEvery < 0 {
		return nil, errors.New("Apex adapter private score refresh interval must be positive")
	}
	if options.Wait == nil {
		options.Wait = func(ctx context.Context, delay time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
				return nil
			}
		}
	}
	if options.Now == nil {
		options.Now = server.NowUtc
	}
	return &ApexAdapter{
		baseUrl:                  parsed,
		submitterJwt:             submitterJwt,
		store:                    store,
		feeCollector:             feeCollector,
		httpClient:               &httpClient,
		maxAttempts:              options.MaxAttempts,
		wait:                     options.Wait,
		now:                      options.Now,
		v2CompetitionId:          options.V2CompetitionId,
		privateScoreRefreshEvery: options.PrivateScoreRefreshEvery,
	}, nil
}

// Submit collects the fee once for production and retries the same immutable
// bytes through typed 429 or retriable 5xx responses until the durable API job
// is known. Every staging-era round is fee-free but uses the same evaluator.
func (self *ApexAdapter) Submit(ctx context.Context, submissionId string, patch []byte) (*ApexAdapterRecord, error) {
	patchDigest := sha256.Sum256(patch)
	record, err := self.store.BeginSubmission(submissionId, hex.EncodeToString(patchDigest[:]), self.now())
	if err != nil {
		return nil, err
	}
	if record.JobId != (server.Id{}) {
		if err := validateApexAdmissionContract(record.CompetitionId, RoundResult{DecisionMode: record.DecisionMode, RequiredApiCapability: record.RequiredApiCapability}, self.v2CompetitionId); err != nil {
			return nil, err
		}
		return record, nil
	}
	if record.RoundId == (server.Id{}) {
		var info InfoResult
		if err := self.requestWithRetry(ctx, http.MethodGet, "/competition/info", nil, false, &info); err != nil {
			return nil, err
		}
		selectedRound := info.ActiveRound
		if selectedRound == nil || selectedRound.Status != "open" {
			selectedRound = info.StagingRound
		}
		if selectedRound == nil || selectedRound.Status != "open" || selectedRound.RoundId == (server.Id{}) {
			return nil, errors.New("competition has no open round for Apex admission")
		}
		if err := validateApexAdmissionContract(info.CompetitionId, *selectedRound, self.v2CompetitionId); err != nil {
			return nil, err
		}
		record, err = self.store.recordRound(submissionId, *selectedRound, info.CompetitionId, self.now())
		if err != nil {
			return nil, err
		}
	}
	if err := validateApexAdmissionContract(record.CompetitionId, RoundResult{DecisionMode: record.DecisionMode, RequiredApiCapability: record.RequiredApiCapability}, self.v2CompetitionId); err != nil {
		return nil, err
	}
	if !record.Staging && record.FeeReceipt == "" {
		if record.DecisionMode == model.CompetitionDecisionModeV2 {
			var preflight model.CompetitionV2SubmissionPreflight
			if err := self.requestWithRetry(ctx, http.MethodPost, "/competition/v2/score/preflight", ScoreArgs{RoundId: record.RoundId, Patch: string(patch)}, true, &preflight); err != nil {
				return nil, err
			}
			if preflight.RoundId != record.RoundId || preflight.DecisionMode != record.DecisionMode || preflight.RequiredApiCapability != record.RequiredApiCapability ||
				!sha256Pattern.MatchString(preflight.PatchSha256) || !sha256Pattern.MatchString(preflight.BaseSourceLockSha256) {
				return nil, errors.New("v2 preflight changed an immutable submission identity")
			}
			if !preflight.RewardEligible {
				return nil, errors.New("v2 submission is excluded from a new reward entitlement: " + preflight.IneligibilityReason)
			}
		}
		receipt, err := self.feeCollector.CollectOnce(ctx, submissionId, apexSubmissionFeeUsd)
		if err != nil {
			return nil, fmt.Errorf("collect Apex submission fee: %w", err)
		}
		record, err = self.store.RecordFee(submissionId, receipt, self.now())
		if err != nil {
			return nil, err
		}
	}

	request := ScoreArgs{RoundId: record.RoundId, Patch: string(patch)}
	var accepted ScoreAcceptedResult
	endpoint := "/competition/score"
	if record.DecisionMode != "" {
		endpoint = "/competition/v2/score"
	}
	if err := self.requestWithRetry(ctx, http.MethodPost, endpoint, request, true, &accepted); err != nil {
		return nil, err
	}
	if accepted.State != "queued" && accepted.State != "running" && accepted.State != "completed" {
		return nil, errors.New("competition API returned an invalid admission state")
	}
	return self.store.RecordAdmission(submissionId, accepted, self.now())
}

// Alternates ordinary FIFO polls with due private-score refreshes of previously
// completed production jobs. Durable reservations bound rolling-replica retries
// and preserve fairness even across cooperating adapter instances.
func (self *ApexAdapter) PollNext(ctx context.Context) (*ApexAdapterRecord, error) {
	record, err := self.store.nextApexReevaluationAwarePoll(self.now(), self.privateScoreRefreshEvery)
	if err != nil || record == nil {
		return nil, err
	}
	if err := validateApexAdmissionContract(record.CompetitionId, RoundResult{DecisionMode: record.DecisionMode, RequiredApiCapability: record.RequiredApiCapability}, self.v2CompetitionId); err != nil {
		return nil, err
	}
	var job ScoreJobResult
	if err := self.requestWithRetry(ctx, http.MethodGet, record.StatusUrl, nil, true, &job); err != nil {
		return nil, err
	}
	return self.store.RecordPoll(record.SubmissionId, job, self.now())
}

// Reconcile fetches the default production-only leaderboard and atomically
// releases only identities that match prior paid admissions.
func (self *ApexAdapter) Reconcile(ctx context.Context) (*SeasonLeaderboardResult, error) {
	return self.reconcileLeaderboard(ctx, "/competition/leaderboard")
}

// Uses the same authenticated reconciliation path for finalized staging and
// production rows while retaining their explicit era identities.
func (self *ApexAdapter) ReconcileStaging(ctx context.Context) (*SeasonLeaderboardResult, error) {
	return self.reconcileLeaderboard(ctx, "/competition/leaderboard?include_staging=true")
}

// Authenticates the complete public response before committing any local
// publication state.
func (self *ApexAdapter) reconcileLeaderboard(ctx context.Context, path string) (*SeasonLeaderboardResult, error) {
	var leaderboards SeasonLeaderboardResult
	if err := self.requestWithRetry(ctx, http.MethodGet, path, nil, false, &leaderboards); err != nil {
		return nil, err
	}
	if err := self.store.ReconcileLeaderboard(leaderboards, self.now()); err != nil {
		return nil, err
	}
	return &leaderboards, nil
}

// Reveal downloads a finalized round workload and verifies both the response
// header and the commitment supplied by the finalized round record.
func (self *ApexAdapter) Reveal(ctx context.Context, round RoundResult) ([]byte, error) {
	if round.Status != "finalized" || round.RevealedSeed == nil || round.ProvidersUrl == "" || !sha256Pattern.MatchString(round.ProvidersSha256) {
		return nil, errors.New("round is not eligible for public reveal")
	}
	requestUrl, err := self.resolvePath(round.ProvidersUrl)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestUrl.String(), nil)
	if err != nil {
		return nil, err
	}
	response, err := self.httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("competition reveal returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, apexResponseLimit+1))
	if err != nil {
		return nil, err
	}
	if len(body) > apexResponseLimit {
		return nil, errors.New("competition reveal exceeded the response limit")
	}
	digest := sha256.Sum256(body)
	digestHex := hex.EncodeToString(digest[:])
	headerDigest := strings.Trim(response.Header.Get("X-Content-SHA256"), "\"")
	if digestHex != round.ProvidersSha256 || headerDigest != round.ProvidersSha256 {
		clear(body)
		return nil, errors.New("competition reveal does not match its published SHA-256")
	}
	return body, nil
}

func (self *ApexAdapter) requestWithRetry(
	ctx context.Context,
	method string,
	requestPath string,
	requestValue any,
	authenticated bool,
	responseValue any,
) error {
	requestUrl, err := self.resolvePath(requestPath)
	if err != nil {
		return err
	}
	var body []byte
	if requestValue != nil {
		body, err = json.Marshal(requestValue)
		if err != nil {
			return err
		}
	}
	for attempt := 1; attempt <= self.maxAttempts; attempt++ {
		request, err := http.NewRequestWithContext(ctx, method, requestUrl.String(), bytes.NewReader(body))
		if err != nil {
			return err
		}
		if requestValue != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		if authenticated {
			request.Header.Set("Authorization", "Bearer "+self.submitterJwt)
		}
		response, requestErr := self.httpClient.Do(request)
		if requestErr != nil {
			if attempt == self.maxAttempts {
				return requestErr
			}
			if err := self.wait(ctx, apexRetryDelay(nil, attempt)); err != nil {
				return err
			}
			continue
		}
		responseBody, readErr := io.ReadAll(io.LimitReader(response.Body, apexResponseLimit+1))
		closeErr := response.Body.Close()
		if readErr != nil || closeErr != nil {
			if readErr != nil {
				return readErr
			}
			return closeErr
		}
		if len(responseBody) > apexResponseLimit {
			return errors.New("competition API response exceeded the limit")
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			decoder := json.NewDecoder(bytes.NewReader(responseBody))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(responseValue); err != nil {
				return fmt.Errorf("decode competition API response: %w", err)
			}
			if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
				return errors.New("competition API response contains trailing JSON")
			}
			return nil
		}
		var apiError CompetitionError
		_ = json.Unmarshal(responseBody, &apiError)
		retriable := response.StatusCode == http.StatusTooManyRequests ||
			(response.StatusCode >= 500 && response.StatusCode <= 599)
		if !retriable || attempt == self.maxAttempts {
			if apiError.Code != "" {
				return &apiError
			}
			return fmt.Errorf("competition API returned HTTP %d", response.StatusCode)
		}
		if err := self.wait(ctx, apexRetryDelay(response, attempt)); err != nil {
			return err
		}
	}
	return errors.New("competition API retry loop exhausted")
}

func (self *ApexAdapter) resolvePath(requestPath string) (*url.URL, error) {
	reference, err := url.Parse(requestPath)
	if err != nil {
		return nil, err
	}
	resolved := self.baseUrl.ResolveReference(reference)
	if resolved.Scheme != self.baseUrl.Scheme || resolved.Host != self.baseUrl.Host || resolved.User != nil ||
		resolved.Fragment != "" || !strings.HasPrefix(resolved.EscapedPath(), "/competition/") {
		return nil, errors.New("competition API path escaped the configured origin")
	}
	return resolved, nil
}

func apexRetryDelay(response *http.Response, attempt int) time.Duration {
	if response != nil {
		value := strings.TrimSpace(response.Header.Get("Retry-After"))
		if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 && seconds <= 60 {
			return time.Duration(seconds) * time.Second
		}
	}
	delay := time.Duration(attempt) * time.Second
	if delay > 10*time.Second {
		return 10 * time.Second
	}
	return delay
}
