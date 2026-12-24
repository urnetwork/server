package handlers

import (
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// GET /network/team-charges (§7.8, §13.7; owner decision 1145): whether the team pays for its members' data at other
// networks' sites, for every member, with whether the caller may change it. 403 outside a team, and 503 until the binary
// links the setting (model/network_team_charges_model.go).
func GetNetworkTeamCharges(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(router.PrivateErrors(model.GetNetworkTeamCharges), w, r)
}

// POST /network/team-charges {allowed}: an Owner, an Admin or a Billing admin sets it. Off ends every charge the members
// let the team pay for at other networks' sites.
func SetNetworkTeamCharges(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(router.PrivateErrorsWithInput(model.SetNetworkTeamCharges), w, r)
}
