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
