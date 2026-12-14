package handlers

import (
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// GET /account/networks (AN-12; §7.5): the networks the signed-in person may
// switch to, each its id, name, the person's role there and its tier, and
// nothing about anyone else. Network class with the self permission
// (route_authz.go, route_permission.go), and the model answers only a person's
// own network sign-in (model/network_membership_list_model.go). An unexpected
// failure answers 503 with a fixed message, its cause kept in the server log.
func GetAccountNetworks(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(router.PrivateErrors(model.GetAccountNetworks), w, r)
}
