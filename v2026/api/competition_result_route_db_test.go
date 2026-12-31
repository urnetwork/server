package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// One stored round. With everything but the result and the publication time left
// at zero it is a published round of the season.
type competitionResultFixture struct {
	result          model.CompetitionV2RoundResult
	publicationTime time.Time
	unsealed        bool
	staging         bool
	disabled        bool
	environment     string
	competitionId   string
	seasonId        string
}

// The rows' guards check a running competition. These rows are what it left.
func openCompetitionResultTables(ctx context.Context) {
	server.Tx(ctx, func(tx server.PgTx) {
		for _, table := range []string{
			"competition_round",
			"competition_evaluation_seal",
			"competition_reward_decision",
			"competition_integrity_review",
			"competition_reward_outbox",
			"competition_settlement_receipt",
			"competition_source_activation",
			"competition_automation_incident",
		} {
			server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE `+table+` DISABLE TRIGGER USER`))
		}
		server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE competition_integrity_review DROP CONSTRAINT competition_integrity_review_job_id_fkey`))
	})
}

func insertCompetitionResultRound(ctx context.Context, fixture competitionResultFixture) {
	digest := func(parts ...any) string {
		sum := sha256.Sum256([]byte(fmt.Sprint(parts...)))
		return hex.EncodeToString(sum[:])
	}
	or := func(value string, defaultValue string) string {
		if value == "" {
			return defaultValue
		}
		return value
	}
	toJson := func(value any) string {
		valueJson, err := json.Marshal(value)
		server.Raise(err)
		return string(valueJson)
	}

	result := fixture.result
	roundId := result.Seal.RoundId
	competitionId := or(fixture.competitionId, model.CompetitionResultCompetitionId)
	policyJson := toJson(map[string]any{
		"automation_policy": map[string]any{
			"enabled":                 !fixture.disabled,
			"environment":             or(fixture.environment, model.CompetitionResultEnvironment),
			"season_id":               or(fixture.seasonId, model.CompetitionResultSeasonId),
			"required_api_capability": result.RequiredApiCapability,
		},
	})
	createTime := fixture.publicationTime.Add(-time.Hour)

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO competition_round (
					round_id, competition_id, workload_commitment, seed_nonce, seed_ciphertext,
					providers_sha256, providers_path, policy_json, opens_at, closes_at, reveal_at,
					created_at, epoch_number, staging
				)
				VALUES ($1, $2, $3, '', '', $3, '/synthetic', $4::jsonb, $5, $6, $6, $5, $7, $8)
			`,
			roundId, competitionId, digest("workload", roundId), policyJson, createTime, fixture.publicationTime, result.Seal.Epoch, fixture.staging,
		))
		for i, incident := range result.Incidents {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO competition_automation_incident (
						incident_id, round_id, environment, competition_id, season_id, invalidates_evaluation,
						actor_id, idempotency_key, request_sha256, incident_json, created_at
					)
					VALUES ($1, $2, 'synthetic', 'synthetic', 'synthetic', $3, 'synthetic', $4, $5, $6::jsonb, $7)
				`,
				incident.IncidentId, roundId, incident.Request.InvalidatesEvaluation, fmt.Sprint(i), digest("incident", i), toJson(incident), createTime.Add(time.Duration(i)*time.Second),
			))
		}
		if fixture.unsealed {
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO competition_evaluation_seal (round_id, sealed_at, publication_at, seal_sha256, seal_json)
				VALUES ($1, $2, $3, $4, $5::jsonb)
			`,
			roundId, createTime, fixture.publicationTime, digest("seal", roundId), toJson(result.Seal),
		))
		for _, decision := range result.Decisions {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO competition_reward_decision (round_id, revision, decision_sha256, previous_decision_sha256, decision_json, created_at)
					VALUES ($1, $2, $3, '', $4::jsonb, $5)
				`,
				roundId, decision.Revision, digest("decision", roundId, decision.Revision), toJson(decision), createTime,
			))
		}
		for i, review := range result.IntegrityReviews {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO competition_integrity_review (
						review_cursor, review_id, round_id, job_id, actor_id, idempotency_key, request_sha256, review_json, created_at
					)
					VALUES ($1, $2, $3, $4, 'synthetic', $5, $6, $7::jsonb, $8)
				`,
				1000*result.Seal.Epoch+i, review.ReviewId, roundId, review.Request.JobId, fmt.Sprint(i), digest("review", roundId, i), toJson(review), createTime,
			))
		}
		eventIds := map[int]server.Id{}
		for i, receipt := range result.SettlementReceipts {
			eventId, ok := eventIds[receipt.Revision]
			if !ok {
				eventId = server.NewId()
				eventIds[receipt.Revision] = eventId
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO competition_reward_outbox (
							event_cursor, event_id, round_id, revision, payload_sha256, payload_json, publication_at, created_at
						)
						VALUES ($1, $2, $3, $4, $5, '{}', $6, $6)
					`,
					1000*result.Seal.Epoch+i, eventId, roundId, receipt.Revision, digest("payload", i), createTime,
				))
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO competition_settlement_receipt (event_id, actor_id, status, payload_sha256, receipt_json, created_at)
					VALUES ($1, 'synthetic', $2, $3, $4::jsonb, $5)
				`,
				eventId, receipt.Status, digest("payload", i), toJson(receipt), createTime.Add(time.Duration(i)*time.Second),
			))
		}
		if source := result.SourceDecision; source != nil {
			insertCompetitionResultSourceInTx(ctx, tx, source, digest("source", roundId), createTime)
		}
	})
}

func insertCompetitionResultSourceInTx(ctx context.Context, tx server.PgTx, source *model.CompetitionSourceActivation, digest string, createTime time.Time) {
	sourceJson, err := json.Marshal(source)
	server.Raise(err)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO competition_source_activation (
				environment, competition_id, season_id, generation, target_epoch, intent_sha256, intent_json, created_at, activated_at, abandoned_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10)
		`,
		model.CompetitionResultEnvironment, model.CompetitionResultCompetitionId, model.CompetitionResultSeasonId,
		source.Generation, source.TargetEpoch, digest, string(sourceJson), createTime, source.ActivatedAt, source.AbandonedAt,
	))
}

func serveCompetitionResult(ctx context.Context, roundId string, view string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/competition/v2/rounds/"+roundId+"/"+view, nil)
	r.RemoteAddr = "198.51.100.42:4000"
	w := httptest.NewRecorder()
	router.NewRouter(ctx, Routes()).ServeHTTP(w, r)
	return w
}

// A published round of the season is answered on both routes, without a
// sign-in, with its current state and without its private parts.
func TestCompetitionResultRoutesServeAPublishedRound(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		openCompetitionResultTables(ctx)

		publicationTime := server.NowUtc().Add(-time.Minute).Truncate(time.Microsecond)
		roundId, firstJobId, secondJobId := server.NewId(), server.NewId(), server.NewId()
		insertCompetitionResultRound(ctx, competitionResultFixture{
			publicationTime: publicationTime,
			result: model.CompetitionV2RoundResult{
				RequiredApiCapability: "synthetic-capability",
				Seal: model.CompetitionEvaluationSeal{
					RoundId:        roundId,
					Epoch:          2,
					PublicationAt:  publicationTime,
					TerminalCounts: map[string]int{"succeeded": 2},
					Entries:        []model.CompetitionSealedEntry{{JobId: secondJobId, Rank: 1}, {JobId: firstJobId, Rank: 2}},
				},
				Decisions: []model.CompetitionRewardDecision{
					{RoundId: roundId, Revision: 1, SelectedJobId: &firstJobId},
					{RoundId: roundId, Revision: 2, SelectedJobId: &secondJobId},
				},
				IntegrityReviews: []model.CompetitionIntegrityReviewResult{
					{ReviewId: server.NewId(), ActorId: "private-reviewer", Request: model.CompetitionIntegrityReviewRequest{JobId: firstJobId, RewardDisposition: "disqualified", SourceDisposition: "unchanged"}},
					{ReviewId: server.NewId(), ActorId: "private-reviewer", Request: model.CompetitionIntegrityReviewRequest{JobId: secondJobId, RewardDisposition: "approved", SourceDisposition: "approved"}},
				},
				SettlementReceipts: []model.CompetitionSettlementReceipt{
					{Revision: 1, Status: "confirmed", ActorId: "private-settlement"},
					{Revision: 2, Status: "applied", ActorId: "private-settlement"},
					{Revision: 2, Status: "received", ActorId: "private-settlement"},
				},
				SourceDecision: &model.CompetitionSourceActivation{Generation: 3, TargetEpoch: 3, ActivatedAt: &publicationTime, Manifest: []byte("private-manifest")},
			},
		})
		// an abandoned source of the same epoch, though newer, was never used
		server.Tx(ctx, func(tx server.PgTx) {
			insertCompetitionResultSourceInTx(ctx, tx, &model.CompetitionSourceActivation{Generation: 4, TargetEpoch: 3, AbandonedAt: &publicationTime}, strings.Repeat("0", 64), publicationTime)
		})

		w := serveCompetitionResult(ctx, roundId.String(), "result")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s; want 200", w.Code, w.Body.String())
		}
		if contentType, cacheControl := w.Header().Get("Content-Type"), w.Header().Get("Cache-Control"); contentType != "application/json" || cacheControl != "no-store" {
			t.Errorf("content type %q, cache control %q", contentType, cacheControl)
		}
		if strings.Contains(w.Body.String(), "private-") || strings.Contains(w.Body.String(), "cHJpdmF0ZS1tYW5pZmVzdA==") {
			t.Errorf("the result has a private part: %s", w.Body.String())
		}
		if decisions := serveCompetitionResult(ctx, roundId.String(), "decisions"); decisions.Code != http.StatusOK || decisions.Body.String() != w.Body.String() {
			t.Errorf("decisions = %d, %s; want the result's answer", decisions.Code, decisions.Body.String())
		}
		var result model.CompetitionV2RoundResult
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.DecisionMode != "provisional_reward_v2" || result.RequiredApiCapability != "synthetic-capability" || result.Invalidated {
			t.Errorf("mode %q, capability %q, invalidated %t", result.DecisionMode, result.RequiredApiCapability, result.Invalidated)
		}
		if len(result.Seal.Entries) != 2 || result.Seal.Entries[0].JobId != secondJobId {
			t.Errorf("entries = %+v", result.Seal.Entries)
		}
		if result.RewardRevision != 2 || result.ProvisionalRewardWinner == nil || *result.ProvisionalRewardWinner != secondJobId {
			t.Errorf("revision %d, winner %v; want 2, %s", result.RewardRevision, result.ProvisionalRewardWinner, secondJobId)
		}
		if result.IntegrityReview != "approved" || result.SourceApproval != "approved" {
			t.Errorf("review %q, source %q; want approved, approved", result.IntegrityReview, result.SourceApproval)
		}
		if result.SettlementStatus != "applied" || len(result.SettlementReceipts) != 3 {
			t.Errorf("settlement %q with %d receipts; want applied with 3", result.SettlementStatus, len(result.SettlementReceipts))
		}
		if source := result.SourceDecision; source == nil || source.Generation != 3 || source.State != "active" || source.ActivatedAt == nil || !source.ActivatedAt.Equal(publicationTime) {
			t.Errorf("source = %+v; want the active generation 3", source)
		}
	})
}

// Only a published round of the season is answered. The refusals keep the
// competition's status codes and error codes and say nothing of the round.
func TestCompetitionResultRoutesRefuseEveryOtherRound(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		openCompetitionResultTables(ctx)

		publicationTime := server.NowUtc().Add(-time.Minute)
		cases := []struct {
			name    string
			fixture competitionResultFixture
			status  int
			code    string
		}{
			{name: "staging round", fixture: competitionResultFixture{staging: true}, status: http.StatusNotFound, code: "round_not_found"},
			{name: "round of the first contract", fixture: competitionResultFixture{disabled: true}, status: http.StatusNotFound, code: "round_not_found"},
			{name: "other environment", fixture: competitionResultFixture{environment: "synthetic"}, status: http.StatusNotFound, code: "round_not_found"},
			{name: "other competition", fixture: competitionResultFixture{competitionId: "synthetic"}, status: http.StatusNotFound, code: "round_not_found"},
			{name: "other season", fixture: competitionResultFixture{seasonId: "synthetic"}, status: http.StatusNotFound, code: "round_not_found"},
			{name: "round without a seal", fixture: competitionResultFixture{unsealed: true}, status: http.StatusConflict, code: "round_not_published"},
			{name: "round published later", fixture: competitionResultFixture{publicationTime: publicationTime.Add(time.Hour)}, status: http.StatusConflict, code: "round_not_published"},
		}
		requireRefusal := func(name string, w *httptest.ResponseRecorder, status int, code string) {
			var refusal map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
				t.Fatalf("%s: %v in %q", name, err, w.Body.String())
			}
			if w.Code != status || refusal["code"] != code || len(refusal) != 4 || refusal["retriable"] != (status == http.StatusServiceUnavailable) {
				t.Errorf("%s = %d, %s; want %d, %s", name, w.Code, w.Body.String(), status, code)
			}
		}
		for i, c := range cases {
			c.fixture.result.Seal = model.CompetitionEvaluationSeal{RoundId: server.NewId(), Epoch: i + 1}
			if c.fixture.publicationTime.IsZero() {
				c.fixture.publicationTime = publicationTime
			}
			insertCompetitionResultRound(ctx, c.fixture)
			requireRefusal(c.name, serveCompetitionResult(ctx, c.fixture.result.Seal.RoundId.String(), "result"), c.status, c.code)
		}
		requireRefusal("unknown round", serveCompetitionResult(ctx, server.NewId().String(), "result"), http.StatusNotFound, "round_not_found")
		requireRefusal("malformed round id", serveCompetitionResult(ctx, "synthetic", "result"), http.StatusBadRequest, "invalid_id")

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE competition_evaluation_seal RENAME TO competition_evaluation_seal_gone`))
		})
		requireRefusal("unreadable table", serveCompetitionResult(ctx, server.NewId().String(), "result"), http.StatusServiceUnavailable, "automation_unavailable")
	})
}
