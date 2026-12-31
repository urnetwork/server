// The public record of the sim-latency competition, which ended on 2026-12-21.
// Its code was removed (connect/sim-latency/README.md). Its tables stay and
// nothing writes them any more. This file reads one published round of the
// season and leaves out what was never public. The types keep the published
// json: the same fields in the same order as while the competition ran.
package model

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// The season whose results are public. A staging round and a round of any other
// season is not found.
const (
	CompetitionResultEnvironment   = "main"
	CompetitionResultCompetitionId = "sim-latency-season-1"
	CompetitionResultSeasonId      = "sim-latency-production-20261028-r2"
)

const competitionResultDecisionMode = "provisional_reward_v2"

var (
	ErrCompetitionRoundNotFound     = errors.New("competition round not found")
	ErrCompetitionRoundNotPublished = errors.New("competition round is not published")
)

// The published record of one round.
type CompetitionV2RoundResult struct {
	Staging                 bool                               `json:"staging,omitempty"`
	Incidents               []CompetitionAutomationIncident    `json:"incidents"`
	Invalidated             bool                               `json:"invalidated"`
	DecisionMode            string                             `json:"decision_mode"`
	RequiredApiCapability   string                             `json:"required_api_capability"`
	Seal                    CompetitionEvaluationSeal          `json:"seal"`
	RewardRevision          int                                `json:"reward_revision"`
	ProvisionalRewardWinner *server.Id                         `json:"provisional_reward_winner"`
	IntegrityReview         string                             `json:"integrity_review"`
	SourceApproval          string                             `json:"source_approval"`
	Decisions               []CompetitionRewardDecision        `json:"decisions"`
	IntegrityReviews        []CompetitionIntegrityReviewResult `json:"integrity_reviews"`
	SourceDecision          *CompetitionSourceActivation       `json:"source_decision,omitempty"`
	SettlementStatus        string                             `json:"settlement_status"`
	SettlementReceipts      []CompetitionSettlementReceipt     `json:"settlement_receipts"`
}

// The inventory and ranking of a round, fixed when it closed.
type CompetitionEvaluationSeal struct {
	Staging          bool                     `json:"staging,omitempty"`
	RoundId          server.Id                `json:"round_id"`
	Environment      string                   `json:"environment"`
	CompetitionId    string                   `json:"competition_id"`
	SeasonId         string                   `json:"season_id"`
	Epoch            int                      `json:"epoch"`
	SealedAt         time.Time                `json:"sealed_at"`
	PublicationAt    time.Time                `json:"publication_at"`
	SourceChoiceAt   time.Time                `json:"source_choice_at"`
	PolicySha256     string                   `json:"policy_sha256"`
	BaselineSha256   string                   `json:"baseline_sha256,omitempty"`
	BaselineRawScore float64                  `json:"baseline_raw_score"`
	TakeoverMargin   float64                  `json:"takeover_margin"`
	InventorySha256  string                   `json:"inventory_sha256"`
	RankingSha256    string                   `json:"ranking_sha256"`
	SealSha256       string                   `json:"seal_sha256"`
	TerminalCounts   map[string]int           `json:"terminal_counts"`
	Entries          []CompetitionSealedEntry `json:"entries"`
}

// One job of the round, whatever its outcome.
type CompetitionSealedEntry struct {
	JobId                  server.Id               `json:"job_id"`
	PatchSha256            string                  `json:"patch_sha256"`
	BaseSourceLockSha256   string                  `json:"base_source_lock_sha256"`
	State                  string                  `json:"state"`
	SubmittedAt            time.Time               `json:"submitted_at"`
	StartedAt              *time.Time              `json:"started_at,omitempty"`
	CompletedAt            time.Time               `json:"completed_at"`
	Score                  *CompetitionScoreResult `json:"score,omitempty"`
	ScoreSha256            string                  `json:"score_sha256,omitempty"`
	ArtifactManifestSha256 string                  `json:"artifact_manifest_sha256,omitempty"`
	Rank                   int                     `json:"rank"`
	EligibleCandidateRank  int                     `json:"eligible_candidate_rank,omitempty"`
	Eligible               bool                    `json:"eligible"`
	IneligibilityReason    string                  `json:"ineligibility_reason,omitempty"`
}

// The score of one job.
type CompetitionScoreResult struct {
	ScoreSchema      int                           `json:"score_schema"`
	RawScore         *float64                      `json:"raw_score,omitempty"`
	NormalizedScore  *float64                      `json:"normalized_score,omitempty"`
	Placeable        bool                          `json:"placeable"`
	TakeoverEligible bool                          `json:"takeover_eligible,omitempty"`
	Gates            map[string]CompetitionGate    `json:"gates"`
	Significance     *CompetitionScoreSignificance `json:"significance"`
	Diagnostics      map[string]any                `json:"diagnostics,omitempty"`
}

// One pass or fail condition of a score.
type CompetitionGate struct {
	Passed  bool           `json:"passed"`
	Details map[string]any `json:"details"`
}

// The statistics of one evaluation. Percent fields use 100 for one hundred
// percent; variance is sample variance.
type CompetitionScoreSignificance struct {
	Method                                      string   `json:"method"`
	Alpha                                       float64  `json:"alpha"`
	ReplicateCount                              int      `json:"replicate_count"`
	BaselineMeanRawScore                        float64  `json:"baseline_mean_raw_score"`
	CandidateMeanRawScore                       float64  `json:"candidate_mean_raw_score"`
	BaselineSampleVariance                      *float64 `json:"baseline_sample_variance"`
	CandidateSampleVariance                     *float64 `json:"candidate_sample_variance"`
	ObservedImprovementPercent                  float64  `json:"observed_improvement_percent"`
	TakeoverMarginPercent                       float64  `json:"takeover_margin_percent"`
	MinimumSignificantImprovementPercent        *float64 `json:"minimum_significant_improvement_percent"`
	RequiredImprovementPercent                  *float64 `json:"required_improvement_percent"`
	OneSidedPValue                              *float64 `json:"one_sided_p_value"`
	WelchT                                      *float64 `json:"welch_t,omitempty"`
	WelchDegreesOfFreedom                       *float64 `json:"welch_degrees_of_freedom,omitempty"`
	StatisticallySignificant                    bool     `json:"statistically_significant"`
	NextEpochMinimumImprovementPercent          *float64 `json:"next_epoch_minimum_improvement_percent"`
	RecommendedNextEpochTakeoverMarginPercent   *float64 `json:"recommended_next_epoch_takeover_margin_percent"`
	RecommendedNextEpochTakeoverMarginSupported bool     `json:"recommended_next_epoch_takeover_margin_supported"`
}

// One revision of the reward decision; the previous digest links the revisions.
type CompetitionRewardDecision struct {
	Staging                   bool       `json:"staging,omitempty"`
	RoundId                   server.Id  `json:"round_id"`
	Environment               string     `json:"environment"`
	CompetitionId             string     `json:"competition_id"`
	SeasonId                  string     `json:"season_id"`
	Revision                  int        `json:"revision"`
	PreviousDecisionSha256    string     `json:"previous_decision_sha256,omitempty"`
	DecisionSha256            string     `json:"decision_sha256"`
	SealSha256                string     `json:"seal_sha256"`
	Action                    string     `json:"action"`
	SelectedJobId             *server.Id `json:"selected_job_id"`
	SupersededJobId           *server.Id `json:"superseded_job_id,omitempty"`
	SupersededRevision        int        `json:"superseded_revision,omitempty"`
	ReasonCode                string     `json:"reason_code"`
	ReviewId                  *server.Id `json:"review_id,omitempty"`
	DecidedAt                 time.Time  `json:"decided_at"`
	EffectiveSettlementAnchor *time.Time `json:"effective_settlement_anchor,omitempty"`
	SettlementPolicyVersion   string     `json:"settlement_policy_version"`
	BurnPolicyVersion         string     `json:"burn_policy_version"`
	SettlementMode            string     `json:"settlement_mode"`
}

// One integrity review of an entry.
type CompetitionIntegrityReviewResult struct {
	ReviewId         server.Id                         `json:"review_id"`
	RoundId          server.Id                         `json:"round_id"`
	ActorId          string                            `json:"actor_id"`
	CreatedAt        time.Time                         `json:"created_at"`
	Request          CompetitionIntegrityReviewRequest `json:"request"`
	RequestSha256    string                            `json:"request_sha256"`
	RewardDecision   CompetitionRewardDecision         `json:"reward_decision"`
	ModelCompletedAt *time.Time                        `json:"model_completed_at,omitempty"`
}

// What the reviewer decided. The idempotency key, the evidence digest, the
// expected replacement and the findings' text are private.
type CompetitionIntegrityReviewRequest struct {
	OfficialReviewOverride      *CompetitionOfficialReviewOverride `json:"official_review_override,omitempty"`
	IdempotencyKey              string                             `json:"idempotency_key"`
	ExpectedRevision            int                                `json:"expected_revision"`
	JobId                       server.Id                          `json:"job_id"`
	PatchSha256                 string                             `json:"patch_sha256"`
	BaseSourceLockSha256        string                             `json:"base_source_lock_sha256"`
	ScoreSha256                 string                             `json:"score_sha256"`
	BaselineSha256              string                             `json:"baseline_sha256"`
	ArtifactManifestSha256      string                             `json:"artifact_manifest_sha256"`
	CriteriaVersion             string                             `json:"criteria_version"`
	RewardDisposition           string                             `json:"reward_disposition"`
	SourceDisposition           string                             `json:"source_disposition"`
	ReasonCodes                 []string                           `json:"reason_codes"`
	PublicExplanation           string                             `json:"public_explanation"`
	WithheldEvidenceExplanation string                             `json:"withheld_evidence_explanation"`
	PrivateEvidenceSha256       string                             `json:"private_evidence_sha256"`
	Findings                    []CompetitionReviewFinding         `json:"findings"`
	SupersedesReviewId          *server.Id                         `json:"supersedes_review_id,omitempty"`
	AppealId                    string                             `json:"appeal_id,omitempty"`
	ExpectedReplacementJobId    *server.Id                         `json:"expected_replacement_job_id,omitempty"`
	ExpectedDecisionSha256      string                             `json:"expected_decision_sha256,omitempty"`
	ReviewerModel               string                             `json:"reviewer_model,omitempty"`
	ReviewerReasoning           string                             `json:"reviewer_reasoning,omitempty"`
	ProductionBenefitAddendum   *CompetitionReviewAddendum         `json:"production_benefit_addendum,omitempty"`
	HandoffId                   string                             `json:"handoff_id,omitempty"`
}

// One criterion of a review. The explanation and the evidence digest are
// private.
type CompetitionReviewFinding struct {
	Model          string `json:"model,omitempty"`
	Criterion      string `json:"criterion"`
	Disposition    string `json:"disposition"`
	ReasonCode     string `json:"reason_code"`
	Explanation    string `json:"explanation"`
	EvidenceSha256 string `json:"evidence_sha256"`
}

// The published addendum a review was decided under.
type CompetitionReviewAddendum struct {
	Version string `json:"version"`
	Sha256  string `json:"sha256"`
}

// An operator's authorization of a review outside the ordinary reviewers.
type CompetitionOfficialReviewOverride struct {
	AuthorizationSha256               string    `json:"authorization_sha256"`
	CompletedAt                       time.Time `json:"completed_at"`
	NativeQualificationWaived         bool      `json:"native_qualification_waived"`
	UnacceptedCalibrationAcknowledged bool      `json:"unaccepted_calibration_acknowledged"`
}

// One acknowledgment of a decision by the settlement side. The actor and the
// accounting reference are private.
type CompetitionSettlementReceipt struct {
	EventId             server.Id  `json:"event_id"`
	Environment         string     `json:"environment"`
	CompetitionId       string     `json:"competition_id"`
	SeasonId            string     `json:"season_id"`
	RoundId             server.Id  `json:"round_id"`
	Revision            int        `json:"revision"`
	PayloadSha256       string     `json:"payload_sha256"`
	DecisionSha256      string     `json:"decision_sha256"`
	Status              string     `json:"status"`
	AccountingReference string     `json:"accounting_reference"`
	ChainTransaction    string     `json:"chain_transaction,omitempty"`
	AppliedAt           *time.Time `json:"applied_at,omitempty"`
	ReceivedAt          time.Time  `json:"received_at"`
	ActorId             string     `json:"actor_id"`
}

// One incident of a round. The actor and the idempotency key are private.
type CompetitionAutomationIncident struct {
	IncidentId                server.Id                         `json:"incident_id"`
	RoundId                   server.Id                         `json:"round_id"`
	Environment               string                            `json:"environment"`
	CompetitionId             string                            `json:"competition_id"`
	SeasonId                  string                            `json:"season_id"`
	ActorId                   string                            `json:"actor_id"`
	CreatedAt                 time.Time                         `json:"created_at"`
	Request                   CompetitionAutomationIncidentArgs `json:"request"`
	RequestSha256             string                            `json:"request_sha256"`
	AffectedSourceGenerations []int64                           `json:"affected_source_generations"`
}

// What an incident changed.
type CompetitionAutomationIncidentArgs struct {
	IdempotencyKey         string `json:"idempotency_key"`
	ExpectedRewardRevision int    `json:"expected_reward_revision"`
	InvalidatesEvaluation  bool   `json:"invalidates_evaluation"`
	SourceCompromised      bool   `json:"source_compromised"`
	SourceLockSha256       string `json:"source_lock_sha256,omitempty"`
	ReasonCode             string `json:"reason_code"`
	PublicExplanation      string `json:"public_explanation"`
	EvidenceSha256         string `json:"evidence_sha256"`
}

// The source the next epoch ran on. The git refs and the manifest are private.
type CompetitionSourceActivation struct {
	G2VolumePolicy            string                             `json:"g2_volume_policy,omitempty"`
	WorkCoveragePolicy        *CompetitionWorkCoveragePolicy     `json:"work_coverage_policy,omitempty"`
	TrustedInstrument         *CompetitionTrustedInstrumentProof `json:"trusted_instrument,omitempty"`
	SimulatorSha256           string                             `json:"simulator_sha256,omitempty"`
	ScorerSha256              string                             `json:"scorer_sha256,omitempty"`
	Staging                   bool                               `json:"staging,omitempty"`
	StagingRoundWindowSeconds int                                `json:"staging_round_window_seconds,omitempty"`
	StagingPreparationSeconds int                                `json:"staging_preparation_seconds,omitempty"`
	Environment               string                             `json:"environment"`
	CompetitionId             string                             `json:"competition_id"`
	SeasonId                  string                             `json:"season_id"`
	Generation                int64                              `json:"generation"`
	ExpectedGeneration        int64                              `json:"expected_generation"`
	SourceGeneration          int                                `json:"source_generation"`
	TargetEpoch               int                                `json:"target_epoch"`
	TargetRoundId             server.Id                          `json:"target_round_id"`
	SourceDecisionDigest      string                             `json:"source_decision_digest"`
	ApprovedPatchSha256       string                             `json:"approved_patch_sha256,omitempty"`
	CandidatePathBase         string                             `json:"candidate_path_base,omitempty"`
	Kind                      string                             `json:"kind"`
	Reason                    string                             `json:"reason"`
	BaseSourceLockSha256      string                             `json:"base_source_lock_sha256"`
	SourceLockSha256          string                             `json:"source_lock_sha256"`
	Commits                   map[string]string                  `json:"commits"`
	GitRefs                   map[string]CompetitionSourceGitRef `json:"git_refs"`
	ReviewId                  *server.Id                         `json:"review_id,omitempty"`
	ReviewDecisionDigest      string                             `json:"review_decision_digest,omitempty"`
	RewardDecisionDigest      string                             `json:"reward_decision_digest,omitempty"`
	ManifestCommit            string                             `json:"manifest_commit"`
	ManifestSha256            string                             `json:"manifest_sha256"`
	Manifest                  []byte                             `json:"manifest,omitempty"`
	PublicationJournalSha256  string                             `json:"publication_journal_sha256"`
	ConfigExpectedCommit      string                             `json:"config_expected_commit"`
	EvaluatorImageDigest      string                             `json:"evaluator_image_digest"`
	EvaluatedImageDigest      string                             `json:"evaluated_image_digest,omitempty"`
	HostQualificationSha256   string                             `json:"host_qualification_sha256"`
	Threshold                 float64                            `json:"threshold"`
	ThresholdEvidenceSha256   string                             `json:"threshold_evidence_sha256"`
	PreparedAt                time.Time                          `json:"prepared_at"`
	BuildReadyAt              time.Time                          `json:"build_ready_at,omitempty"`
	OpensAt                   time.Time                          `json:"opens_at"`
	ActivatedAt               *time.Time                         `json:"activated_at,omitempty"`
	AbandonedAt               *time.Time                         `json:"abandoned_at,omitempty"`
	IntentSha256              string                             `json:"intent_sha256"`
	State                     string                             `json:"state"`
	WinnerReviewPolicy        string                             `json:"winner_review_policy,omitempty"`
	WinnerReview              *CompetitionWinnerReviewCheckpoint `json:"winner_review,omitempty"`
}

// The expected and the new commit of one branch.
type CompetitionSourceGitRef struct {
	Branch         string `json:"branch"`
	ExpectedCommit string `json:"expected_commit"`
	Commit         string `json:"commit"`
}

// The elected entry a review was opened for, with its deadline.
type CompetitionWinnerReviewCheckpoint struct {
	HandoffId            string    `json:"handoff_id,omitempty"`
	RoundId              server.Id `json:"round_id"`
	JobId                server.Id `json:"job_id"`
	RewardRevision       int       `json:"reward_revision"`
	RewardDecisionSha256 string    `json:"reward_decision_sha256"`
	StartedAt            time.Time `json:"started_at"`
	Deadline             time.Time `json:"deadline"`
}

// A change of the measuring instrument on top of the selected source.
type CompetitionTrustedInstrumentProof struct {
	Schema                          int                                    `json:"schema"`
	Approval                        CompetitionTrustedInstrumentApproval   `json:"approval"`
	SelectedProductKind             string                                 `json:"selected_product_kind"`
	SelectedProductCommits          map[string]string                      `json:"selected_product_commits"`
	SelectedProductSourceLockSha256 string                                 `json:"selected_product_source_lock_sha256"`
	SelectedProductReviewId         *server.Id                             `json:"selected_product_review_id,omitempty"`
	SelectedProductReviewDigest     string                                 `json:"selected_product_review_digest,omitempty"`
	SelectedProductPatchSha256      string                                 `json:"selected_product_patch_sha256,omitempty"`
	InstrumentedServerCommit        string                                 `json:"instrumented_server_commit"`
	BuildReceipt                    *CompetitionReviewedSourceBuildReceipt `json:"build_receipt,omitempty"`
}

// The approved change of the measuring instrument.
type CompetitionTrustedInstrumentApproval struct {
	WorkCoveragePolicy             *CompetitionWorkCoveragePolicy `json:"work_coverage_policy,omitempty"`
	Schema                         int                            `json:"schema"`
	ApprovalId                     string                         `json:"approval_id"`
	ApprovalSha256                 string                         `json:"approval_sha256,omitempty"`
	TargetEpoch                    int                            `json:"target_epoch"`
	G2VolumePolicy                 string                         `json:"g2_volume_policy"`
	InstrumentBaseCommits          map[string]string              `json:"instrument_base_commits"`
	InstrumentBaseSourceLockSha256 string                         `json:"instrument_base_source_lock_sha256"`
	InstrumentBaseImageDigest      string                         `json:"instrument_base_image_digest"`
	PatchSha256                    string                         `json:"patch_sha256"`
	Patch                          []byte                         `json:"patch"`
	ProtectedPaths                 []string                       `json:"protected_paths"`
}

// The isolated build of a reviewed source.
type CompetitionReviewedSourceBuildReceipt struct {
	Schema                   int                            `json:"schema"`
	Staging                  bool                           `json:"staging,omitempty"`
	ReviewId                 server.Id                      `json:"review_id"`
	PatchSha256              string                         `json:"patch_sha256"`
	SourceLockSha256         string                         `json:"source_lock_sha256"`
	EvaluatorImageDigest     string                         `json:"evaluator_image_digest"`
	HostQualificationSha256  string                         `json:"host_qualification_sha256"`
	ContainmentSha256        string                         `json:"containment_sha256"`
	TestEvidenceSha256       string                         `json:"test_evidence_sha256"`
	SandboxId                string                         `json:"sandbox_id"`
	Offline                  bool                           `json:"offline"`
	NoMainCredentials        bool                           `json:"no_main_credentials"`
	ReadOnlySource           bool                           `json:"read_only_source"`
	Passed                   bool                           `json:"passed"`
	TestModel                string                         `json:"test_model"`
	TestReasoning            string                         `json:"test_reasoning"`
	WinnerReviewPolicy       string                         `json:"winner_review_policy,omitempty"`
	Operation                string                         `json:"operation,omitempty"`
	InstrumentApprovalSha256 string                         `json:"instrument_approval_sha256,omitempty"`
	SimulatorSha256          string                         `json:"simulator_sha256,omitempty"`
	G2VolumePolicy           string                         `json:"g2_volume_policy,omitempty"`
	WorkCoveragePolicy       *CompetitionWorkCoveragePolicy `json:"work_coverage_policy,omitempty"`
}

// How much of the baseline's work an entry had to do.
type CompetitionWorkCoveragePolicy struct {
	Kind                     string  `json:"kind"`
	MinimumPageCoverageRatio float64 `json:"minimum_page_coverage_ratio"`
	MinimumByteCoverageRatio float64 `json:"minimum_byte_coverage_ratio"`
}

// Reads one round of the season as it was published. The rounds are immutable;
// one snapshot keeps the parts consistent without a lock.
func GetCompetitionV2RoundResult(ctx context.Context, roundId server.Id) (result *CompetitionV2RoundResult, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		result, returnErr = nil, nil
		published := &CompetitionV2RoundResult{
			Incidents:          []CompetitionAutomationIncident{},
			DecisionMode:       competitionResultDecisionMode,
			Decisions:          []CompetitionRewardDecision{},
			IntegrityReviews:   []CompetitionIntegrityReviewResult{},
			SettlementStatus:   "pending",
			SettlementReceipts: []CompetitionSettlementReceipt{},
		}
		var sealJson []byte
		var publicationTime *time.Time
		err := tx.QueryRow(
			ctx,
			`
				SELECT
					competition_evaluation_seal.seal_json,
					competition_evaluation_seal.publication_at,
					COALESCE(competition_round.policy_json->'automation_policy'->>'required_api_capability', '')
				FROM competition_round
				LEFT JOIN competition_evaluation_seal ON
					competition_evaluation_seal.round_id = competition_round.round_id
				WHERE
					competition_round.round_id = $1 AND
					competition_round.competition_id = $2 AND
					NOT competition_round.staging AND
					competition_round.policy_json->'automation_policy'->>'enabled' = 'true' AND
					competition_round.policy_json->'automation_policy'->>'environment' = $3 AND
					competition_round.policy_json->'automation_policy'->>'season_id' = $4
			`,
			roundId,
			CompetitionResultCompetitionId,
			CompetitionResultEnvironment,
			CompetitionResultSeasonId,
		).Scan(&sealJson, &publicationTime, &published.RequiredApiCapability)
		if errors.Is(err, pgx.ErrNoRows) {
			returnErr = ErrCompetitionRoundNotFound
			return
		}
		server.Raise(err)
		if publicationTime == nil || server.NowUtc().Before(*publicationTime) {
			returnErr = ErrCompetitionRoundNotPublished
			return
		}
		server.Raise(json.Unmarshal(sealJson, &published.Seal))
		published.Staging = published.Seal.Staging

		published.Incidents = append(published.Incidents, competitionResultRowsInTx[CompetitionAutomationIncident](ctx, tx, `
			SELECT incident_json FROM competition_automation_incident
			WHERE round_id = $1
			ORDER BY created_at, incident_id
		`, roundId)...)
		published.Decisions = append(published.Decisions, competitionResultRowsInTx[CompetitionRewardDecision](ctx, tx, `
			SELECT decision_json FROM competition_reward_decision
			WHERE round_id = $1
			ORDER BY revision
		`, roundId)...)
		published.IntegrityReviews = append(published.IntegrityReviews, competitionResultRowsInTx[CompetitionIntegrityReviewResult](ctx, tx, `
			SELECT review_json FROM competition_integrity_review
			WHERE round_id = $1
			ORDER BY review_cursor
		`, roundId)...)
		published.SettlementReceipts = append(published.SettlementReceipts, competitionResultRowsInTx[CompetitionSettlementReceipt](ctx, tx, `
			SELECT competition_settlement_receipt.receipt_json FROM competition_settlement_receipt
			INNER JOIN competition_reward_outbox ON
				competition_reward_outbox.event_id = competition_settlement_receipt.event_id
			WHERE competition_reward_outbox.round_id = $1
			ORDER BY
				competition_settlement_receipt.created_at,
				competition_reward_outbox.event_cursor,
				competition_settlement_receipt.status
		`, roundId)...)

		var sourceJson []byte
		var activatedTime *time.Time
		err = tx.QueryRow(
			ctx,
			`
				SELECT intent_json, activated_at FROM competition_source_activation
				WHERE
					environment = $1 AND
					competition_id = $2 AND
					season_id = $3 AND
					target_epoch = $4 AND
					abandoned_at IS NULL
				ORDER BY generation DESC
				LIMIT 1
			`,
			CompetitionResultEnvironment,
			CompetitionResultCompetitionId,
			CompetitionResultSeasonId,
			published.Seal.Epoch+1,
		).Scan(&sourceJson, &activatedTime)
		if err == nil {
			published.SourceDecision = &CompetitionSourceActivation{}
			server.Raise(json.Unmarshal(sourceJson, published.SourceDecision))
			published.SourceDecision.ActivatedAt = activatedTime
			if activatedTime != nil {
				published.SourceDecision.State = "active"
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			server.Raise(err)
		}

		setCompetitionResultState(published)
		redactCompetitionResult(published)
		result = published
	}, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	return
}

// Decodes the one json column of each row.
func competitionResultRowsInTx[T any](ctx context.Context, tx server.PgTx, sql string, roundId server.Id) []T {
	values := []T{}
	rows, err := tx.Query(ctx, sql, roundId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var valueJson []byte
			server.Raise(rows.Scan(&valueJson))
			var value T
			server.Raise(json.Unmarshal(valueJson, &value))
			values = append(values, value)
		}
	})
	return values
}

// Derives the current state from the stored records: the last decision, the
// furthest receipt of that decision, and the reviews of the selected entry.
func setCompetitionResultState(result *CompetitionV2RoundResult) {
	for _, incident := range result.Incidents {
		if incident.Request.InvalidatesEvaluation {
			result.Invalidated = true
		}
	}
	if 0 < len(result.Decisions) {
		current := result.Decisions[len(result.Decisions)-1]
		result.RewardRevision = current.Revision
		result.ProvisionalRewardWinner = current.SelectedJobId
	}
	statusRanks := map[string]int{"pending": 0, "received": 1, "rejected": 2, "applied": 3, "confirmed": 4}
	for _, receipt := range result.SettlementReceipts {
		if receipt.Revision == result.RewardRevision && statusRanks[result.SettlementStatus] < statusRanks[receipt.Status] {
			result.SettlementStatus = receipt.Status
		}
	}
	result.IntegrityReview, result.SourceApproval = competitionResultReviewState(result.ProvisionalRewardWinner, result.IntegrityReviews)
}

// Only the reviews of the selected entry count. A restored reward does not
// bring back the approval of a source that a disqualification rejected.
func competitionResultReviewState(selectedJobId *server.Id, reviews []CompetitionIntegrityReviewResult) (integrityReview string, sourceApproval string) {
	if selectedJobId == nil {
		return "not_applicable", "not_applicable"
	}
	integrityReview, sourceApproval = "not_reviewed", "pending"
	for _, review := range reviews {
		if review.Request.JobId != *selectedJobId {
			continue
		}
		if review.Request.SourceDisposition != "unchanged" {
			sourceApproval = review.Request.SourceDisposition
		}
		switch review.Request.RewardDisposition {
		case "approved", "restored":
			integrityReview = "approved"
		case "disqualified":
			integrityReview, sourceApproval = "disqualified", "rejected"
		}
	}
	return
}

// Clears what was never public: token names, request keys, private evidence and
// findings, accounting references, git refs and the source manifest.
func redactCompetitionResult(result *CompetitionV2RoundResult) {
	for i := range result.IntegrityReviews {
		review := &result.IntegrityReviews[i]
		review.ActorId = ""
		review.Request.IdempotencyKey = ""
		review.Request.PrivateEvidenceSha256 = ""
		review.Request.ExpectedReplacementJobId = nil
		for j := range review.Request.Findings {
			review.Request.Findings[j].EvidenceSha256 = ""
			review.Request.Findings[j].Explanation = ""
		}
	}
	for i := range result.SettlementReceipts {
		result.SettlementReceipts[i].ActorId = ""
		result.SettlementReceipts[i].AccountingReference = ""
	}
	for i := range result.Incidents {
		result.Incidents[i].ActorId = ""
		result.Incidents[i].Request.IdempotencyKey = ""
	}
	if result.SourceDecision != nil {
		result.SourceDecision.GitRefs = nil
		result.SourceDecision.Manifest = nil
	}
}
