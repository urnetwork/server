// The published round results of the sim-latency competition, which ended on
// 2026-12-21. They are public and read-only. No setting, credential or running
// round is needed to read them.
package controller

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// The error body of the competition api (sn/api/competition.yml).
type competitionResultError struct {
	Kind      string `json:"kind"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retriable bool   `json:"retriable"`
}

// Answers with one round of the season, or 404 for a round that is not public,
// 409 for one with no published result and 503 when the database can't be read.
func CompetitionV2RoundResultHandler(w http.ResponseWriter, r *http.Request) {
	write := func(status int, value any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(value)
	}

	var roundId server.Id
	err := errors.New("the path has no round id")
	if pathValues := router.GetPathValues(r); len(pathValues) == 1 {
		roundId, err = server.ParseId(pathValues[0])
	}
	if err != nil {
		write(http.StatusBadRequest, competitionResultError{Kind: "submission", Code: "invalid_id", Message: "the requested competition identity is malformed"})
		return
	}

	var result *model.CompetitionV2RoundResult
	server.HandleError(func() {
		result, err = model.GetCompetitionV2RoundResult(r.Context(), roundId)
	}, func(handleErr error) {
		err = handleErr
	})
	switch {
	case err == nil:
		write(http.StatusOK, result)
	case errors.Is(err, model.ErrCompetitionRoundNotFound):
		write(http.StatusNotFound, competitionResultError{Kind: "submission", Code: "round_not_found", Message: "the requested competition record does not exist"})
	case errors.Is(err, model.ErrCompetitionRoundNotPublished):
		write(http.StatusConflict, competitionResultError{Kind: "submission", Code: "round_not_published", Message: "results are unavailable until close, complete drain, and reveal"})
	default:
		write(http.StatusServiceUnavailable, competitionResultError{Kind: "infrastructure", Code: "automation_unavailable", Message: "competition automation storage is unavailable", Retriable: true})
	}
}
