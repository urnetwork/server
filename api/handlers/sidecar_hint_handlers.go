package handlers

import (
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
)

// POST /sidecar/hint (D-PROTO-24, §6.8's Local stores; owner decision 816): the bearer, a sidecar's client, asks api
// to hint 1 to 64 sidecars of its network with the content-free evs:<repo_id> hint, Client class on the strict_exp
// allowlist (api/route_authz.go). While the route is dark, MG1 not in the binary or sidecar.yml's wake switch off, it
// answers 503 with Retry-After before it reads the body or authenticates, as a closed gate does.
func SidecarHint(w http.ResponseWriter, r *http.Request) {
	if !controller.SidecarHintOpen() {
		server.WriteGateClosed(w, 0)
		return
	}
	router.WrapWithInputRequireClient(controller.SidecarHint, w, r)
}
