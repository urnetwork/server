// SPDX-License-Identifier: MPL-2.0

package handlers

import (
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// The Products and CLI pages share this one account preference.
// Naturally idempotent under the account lock. Repeating a choice neither
// replaces the first consent time nor spends a second budget entry.
func TeamLaunchNotice(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(router.PrivateErrorsWithInput(model.SetTeamLaunchNotice), w, r)
}
