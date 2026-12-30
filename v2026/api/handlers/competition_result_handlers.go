// The sim-latency competition ended on 2026-12-21. Its published v2 round
// results stay public and read-only; every other competition route was removed.
package handlers

import (
	"net/http"

	"github.com/urnetwork/server/v2026/controller"
)

// The published result of one round.
func CompetitionV2RoundResult(w http.ResponseWriter, r *http.Request) {
	controller.CompetitionV2RoundResultHandler(w, r)
}

// The same result under its second address.
func CompetitionV2Decisions(w http.ResponseWriter, r *http.Request) {
	controller.CompetitionV2RoundResultHandler(w, r)
}
