package handlers

import (
	"net/http"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
)

// GET /sidecar/waiting (decision 1232): the bearer's own member's devices that wait to be let in, Client class on the
// strict_exp allowlist (api/route_authz.go).
func GetSidecarWaiting(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireClient(router.PrivateErrors(controller.SidecarWaiting), w, r)
}

// POST /sidecar/waiting-refuse {sidecar_id} (D-UI-69): a device of the network's takes one that waits off its list, Client
// class on the strict_exp allowlist (api/route_authz.go).
func SidecarWaitingRefuse(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireClient(router.PrivateErrorsWithInput(controller.SidecarWaitingRefuse), w, r)
}

// POST /sidecar/removal-preview {sidecar_id, admitted} (decision 1592): whether a device's removal signs its app out too,
// Client class on the strict_exp allowlist (api/route_authz.go).
func SidecarRemovalPreview(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireClient(router.PrivateErrorsWithInput(controller.SidecarRemovalPreview), w, r)
}
