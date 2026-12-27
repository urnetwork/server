package handlers

import (
	"net/http"

	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

func FeedbackSend(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.FeedbackSend, w, r)
}

func GetNetworkReferralCode(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.GetNetworkReferralCode, w, r)
}

// ValidateReferralCode answers the sign-up screens' "is this bonus code valid?"
// check, which every app makes before an account exists, so it cannot require
// a session; the address-scoped budget in the controller guards enumeration.
// (The July 2026 spec audit made it RequireAuth to match the spec, which broke
// referral entry at sign-up on every platform with a 401.)
func ValidateReferralCode(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.ValidateReferralCode, w, r)
}

// A request with `limit` or `cursor` reads a page of the points, in the
// paged shape; one with neither reads the whole list in its legacy shape, for
// the app versions that page nothing. An empty value is absent.
func GetAccountPoints(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	args := &controller.GetAccountPointsPageArgs{
		Cursor: query.Get("cursor"),
		Limit:  query.Get("limit"),
	}
	if args.Cursor == "" && args.Limit == "" {
		router.WrapRequireAuth(controller.GetAccountPoints, w, r)
		return
	}
	router.WrapRequireAuth(func(clientSession *session.ClientSession) (*controller.AccountPointsResult, error) {
		return controller.GetAccountPointsPage(args, clientSession)
	}, w, r)
}

func SetNetworkReferral(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.SetNetworkReferral, w, r)
}

func GetReferralNetwork(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.GetReferralNetwork, w, r)
}

func UnlinkReferralNetwork(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.UnlinkReferralNetwork, w, r)
}

func GetNetworkRedeemedBalanceCodes(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.GetNetworkRedeemedBalanceCodes, w, r)
}

func ChangeNetworkName(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.ChangeNetworkName, w, r)
}

func ClaimNetworkName(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.ClaimNetworkName, w, r)
}
