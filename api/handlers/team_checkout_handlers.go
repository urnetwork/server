package handlers

import (
	"net/http"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
)

// POST /network/team-checkout: a Stripe Checkout session that buys the team
// tier for the caller's team network (§20.5's Becoming Team; QUOTA-M6-02), the
// network credential's, and the Owner's or a Billing admin's by the role gate
// (route_permission.go). Answers 503 until the binary links MG6.
func TeamCheckout(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.TeamCheckout, w, r)
}

// GET /network/team-billing: what bills the caller's team, its seats and what can be bought
// (controller/team_billing_controller.go), the network credential's, and in a team the Owner's or a
// Billing admin's by the role gate. Answers 503 until the binary links MG6, as the three below do.
func GetNetworkTeamBilling(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.GetNetworkTeamBilling, w, r)
}

// POST /network/team-seats-quote: what a change of the team's seats costs now.
func TeamSeatsQuote(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.TeamSeatsQuoteOf, w, r)
}

// POST /network/team-seats: adds seats, charged at once, or removes them with the next period.
func TeamSeats(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.TeamSeatsChange, w, r)
}
