package handlers

import (
	"net/http"

	"github.com/urnetwork/server/controller"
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

// GET /account/removal-teams: the caller's Teams whose admins could not be
// changed any more once the caller's account is deleted, and what to sign
// before it (owner decision 1446).
func GetAccountRemovalTeams(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(router.PrivateErrors(controller.GetAccountRemovalTeams), w, r)
}
