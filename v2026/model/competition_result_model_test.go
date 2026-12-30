package model

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Token names, request keys, private evidence and findings, accounting
// references, git refs and the source manifest never leave with a result. The
// public explanations do.
func TestCompetitionResultRedactsPrivateParts(t *testing.T) {
	replacementJobId := server.NewId()
	result := &CompetitionV2RoundResult{
		Incidents: []CompetitionAutomationIncident{{
			ActorId: "private-incident-actor",
			Request: CompetitionAutomationIncidentArgs{IdempotencyKey: "private-incident-key", PublicExplanation: "public incident"},
		}},
		IntegrityReviews: []CompetitionIntegrityReviewResult{{
			ActorId: "private-reviewer",
			Request: CompetitionIntegrityReviewRequest{
				IdempotencyKey:              "private-review-key",
				PrivateEvidenceSha256:       "private-evidence-digest",
				ExpectedReplacementJobId:    &replacementJobId,
				PublicExplanation:           "public explanation",
				WithheldEvidenceExplanation: "public withheld explanation",
				Findings:                    []CompetitionReviewFinding{{Criterion: "public-criterion", Explanation: "private-finding", EvidenceSha256: "private-finding-digest"}},
			},
		}},
		SettlementReceipts: []CompetitionSettlementReceipt{{ActorId: "private-settlement-actor", AccountingReference: "private-accounting"}},
		SourceDecision: &CompetitionSourceActivation{
			SourceLockSha256: "public-source-lock",
			GitRefs:          map[string]CompetitionSourceGitRef{"server": {Branch: "private-branch"}},
			Manifest:         []byte("private-manifest"),
		},
	}

	redactCompetitionResult(result)

	resultJson, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-", replacementJobId.String(), "cHJpdmF0ZS1tYW5pZmVzdA=="} {
		if strings.Contains(string(resultJson), private) {
			t.Errorf("the result has %q: %s", private, resultJson)
		}
	}
	for _, public := range []string{"public incident", "public explanation", "public withheld explanation", "public-criterion", "public-source-lock"} {
		if !strings.Contains(string(resultJson), public) {
			t.Errorf("the result lost %q: %s", public, resultJson)
		}
	}
}

// The review of another job says nothing about the selected one.
func TestCompetitionResultReviewStateBelongsToSelectedJob(t *testing.T) {
	selectedJobId, otherJobId := server.NewId(), server.NewId()
	reviews := []CompetitionIntegrityReviewResult{
		{Request: CompetitionIntegrityReviewRequest{JobId: otherJobId, RewardDisposition: "approved", SourceDisposition: "approved"}},
	}
	if integrityReview, sourceApproval := competitionResultReviewState(&selectedJobId, reviews); integrityReview != "not_reviewed" || sourceApproval != "pending" {
		t.Errorf("another job's review = %s, %s; want not_reviewed, pending", integrityReview, sourceApproval)
	}
	if integrityReview, sourceApproval := competitionResultReviewState(&otherJobId, reviews); integrityReview != "approved" || sourceApproval != "approved" {
		t.Errorf("the job's own review = %s, %s; want approved, approved", integrityReview, sourceApproval)
	}
	if integrityReview, sourceApproval := competitionResultReviewState(nil, reviews); integrityReview != "not_applicable" || sourceApproval != "not_applicable" {
		t.Errorf("no selected job = %s, %s; want not_applicable, not_applicable", integrityReview, sourceApproval)
	}
}

// A restored reward does not approve the source again.
func TestCompetitionResultSourceStaysRejectedAfterDisqualification(t *testing.T) {
	jobId := server.NewId()
	reviews := []CompetitionIntegrityReviewResult{
		{Request: CompetitionIntegrityReviewRequest{JobId: jobId, RewardDisposition: "approved", SourceDisposition: "approved"}},
		{Request: CompetitionIntegrityReviewRequest{JobId: jobId, RewardDisposition: "disqualified", SourceDisposition: "unchanged"}},
		{Request: CompetitionIntegrityReviewRequest{JobId: jobId, RewardDisposition: "restored", SourceDisposition: "unchanged"}},
	}
	if integrityReview, sourceApproval := competitionResultReviewState(&jobId, reviews); integrityReview != "approved" || sourceApproval != "rejected" {
		t.Errorf("restored reward = %s, %s; want approved, rejected", integrityReview, sourceApproval)
	}
	reviews[2].Request.SourceDisposition = "approved"
	if integrityReview, sourceApproval := competitionResultReviewState(&jobId, reviews); integrityReview != "approved" || sourceApproval != "approved" {
		t.Errorf("a new source approval = %s, %s; want approved, approved", integrityReview, sourceApproval)
	}
}
