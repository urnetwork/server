// A proved, authenticated sidecar may mint the one enrollment key of an indexer enclave's incarnation that it started.

package handlers

import (
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// POST /sidecar/enclave-invite. Never allow a cache to keep the returned bearer.
func CreateEnclaveInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	router.WrapWithInputRequireAuth(model.CreateEnclaveInvite, w, r)
}
