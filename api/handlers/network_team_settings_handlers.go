package handlers

import (
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// GET /network/team-settings (AN-12; §7.5, §7.6, §20.5): the team's identity
// provider and SCIM state, never a token or secret, its domains with whether
// each is verified, and its seats {paid, used}. Network class with the members
// permission, the team's Owners and Admins (route_authz.go,
// route_permission.go), and the model answers only a person's own sign-in or
// the one command they agreed to (model/network_team_settings_model.go). 402 with a QuotaRefusal outside the
// team tier, and 503 until the binary links MG6. An unexpected failure answers
// 503 with a fixed message, its cause kept in the server log.
func GetNetworkTeamSettings(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(router.PrivateErrors(model.GetNetworkTeamSettings), w, r)
}
