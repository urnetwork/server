package handlers

// The routes of a Team's bought seats (controller/team_seat_controller.go and team_seat_checkout.go; DESIGN.md §20.9).

import (
	"net/http"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
)

// GET /network/team-seats (§20.9's Seats on GitHub's model; owner decision
// 929): the seats a team bought, holds and waits for. The network credential's,
// and an Owner's, an Admin's or a Billing admin's by the model: every other role
// is refused 403, and who waits is named only to the roles that see the team's
// members. 402 with a QuotaRefusal outside the team tier, and 503 until the
// binary links the seats' group.
func GetNetworkTeamSeats(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(router.PrivateErrors(controller.GetNetworkTeamSeats), w, r)
}

// POST /network/team-seat-quote: what further seats cost now, by Stripe's own
// preview, prorated to the period's end. It charges nothing. This route and the
// three below are the Owner's or a Billing admin's by the role gate
// (route_permission.go), and take a person's own sign-in alone.
func QuoteTeamSeats(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.QuoteTeamSeats, w, r)
}

// POST /network/team-seat-approve: buys a quote's seats, charged at once and
// once, and lets in the joins that wait for them.
func ApproveTeamSeats(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.ApproveTeamSeats, w, r)
}

// POST /network/team-seat-remove: stops seats nobody holds from renewing at the
// period's end, with no refund.
func RemoveTeamSeats(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.RemoveTeamSeats, w, r)
}

// POST /network/team-seat-checkout: opens a Stripe checkout of the first further
// seats of a team whose included ones a store bills. The page takes the payment,
// so opening it charges nothing.
func CheckoutTeamSeats(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.CheckoutTeamSeats, w, r)
}
