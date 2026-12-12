package handlers

import (
	"net/http"

	"github.com/urnetwork/server/v2026/controller"
	// "github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

func AccountPreferencesSet(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.AccountPreferencesSetBySettings, w, r)
}

func AccountPreferencesGet(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.AccountPreferencesGet, w, r)
}

// ProductUpdatesEmailConfirm is the button of ur.io's confirmation page for a
// product-updates address (no auth: the token from the email is the proof).
func ProductUpdatesEmailConfirm(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputNoAuth(controller.ProductUpdatesEmailConfirm, w, r)
}

// The account Settings switch for the epoch earnings email
// (controller/epoch_earnings_email_setting.go): the setting now.
func EpochEarningsEmailGet(w http.ResponseWriter, r *http.Request) {
	router.WrapRequireAuth(controller.EpochEarningsEmailGet, w, r)
}

// Turns the epoch earnings email on or off for the network's email login.
func EpochEarningsEmailSet(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(controller.EpochEarningsEmailSet, w, r)
}
