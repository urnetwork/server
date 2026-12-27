package handlers

import (
	"net/http"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
)

// A sign-in challenge is public. A subnet payout wallet challenge (purpose
// "connect") is issued to the caller's network, so that request is
// authenticated when it carries a bearer; without one it is refused.
func AuthWalletChallenge(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputOptionalAuthWhen(controller.AuthWalletChallengeWantsCaller, controller.AuthWalletChallenge, w, r)
}
