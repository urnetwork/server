// Each early access action acts on the signed-in network alone.
package handlers

import (
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
)

// Request a place in the program.
func EarlyAccessRequest(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.RequestEarlyAccess, w, r)
}

// Leave the waitlist or the beta.
func EarlyAccessLeave(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.LeaveEarlyAccess, w, r)
}
