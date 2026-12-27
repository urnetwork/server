package handlers

import (
	"net/http"

	"github.com/urnetwork/server/v2026/controller"
)

// Backs `GET /blocker/update`: the signed list of the apps' blocker network
// updates, as raw bytes (connect ip_blocker_update.go). No auth by design: the
// list is public and the same for every caller, and the apps verify it against
// the key compiled into connect. 404 while no signed list is published.
func BlockerUpdate(w http.ResponseWriter, r *http.Request) {
	controller.ServeBlockerUpdate(w, r)
}
