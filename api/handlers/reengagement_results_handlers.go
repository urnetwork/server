package handlers

import (
	"net/http"
	"strconv"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// AdminReengagementResults pages the nightly re-engagement results aggregate
// (mmm/reengagement/PLAN.md "MEASUREMENT") under the onboarding admin bearer.
// For each Team arm, divide the sum of answers_agents by the sum of the six
// answers_* counts, and the sum of teammates_invited_21d by the sum of
// teams_21d for mature cohorts. Unavailable counts are null, with details in
// not_measured. The CLI count observes current device registrations and can
// change on recompute after device removal or a device spec update.
func AdminReengagementResults(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit := 0
	if v := query.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	args := &controller.AdminReengagementResultsArgs{
		Experiment: query.Get("experiment"),
		From:       query.Get("from"),
		To:         query.Get("to"),
		Stream:     query.Get("stream"),
		Platform:   query.Get("platform"),
		Tier:       query.Get("tier"),
		Cursor:     query.Get("cursor"),
		Limit:      limit,
	}
	router.WrapNoAuth(
		func(clientSession *session.ClientSession) (*controller.AdminReengagementResultsResult, error) {
			return controller.AdminReengagementResults(args, clientSession)
		},
		w,
		r,
	)
}
