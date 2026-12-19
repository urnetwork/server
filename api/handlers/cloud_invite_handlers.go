// A proved, authenticated sidecar may mint a single-use invite for its own member's VM.

package handlers

import (
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// POST /sidecar/cloud-invite. Never allow a cache to keep the returned bearer.
func CreateCloudInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	router.WrapWithInputRequireAuth(model.CreateCloudInvite, w, r)
}
