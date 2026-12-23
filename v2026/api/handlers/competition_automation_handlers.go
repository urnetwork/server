// The sim-latency competition ended on 2026-12-21. Its published v2 round
// results stay public and read-only, behind the competition's own
// publication gate; every other competition route was removed.
package handlers

import (
	"net/http"

	"github.com/urnetwork/server/v2026/controller"
)

// Publishes a sealed evaluation separately from reward and source decisions.
func CompetitionV2RoundResult(w http.ResponseWriter, r *http.Request) {
	controller.CompetitionV2RoundResultHandler(w, r)
}

// Returns append-only reward history after the same publication gate as results.
func CompetitionV2Decisions(w http.ResponseWriter, r *http.Request) {
	controller.CompetitionV2DecisionsHandler(w, r)
}
