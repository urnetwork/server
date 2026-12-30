package handlers

import (
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// Where the network stands with an early access program.
func EarlyAccessGet(w http.ResponseWriter, r *http.Request) {
	args := &model.EarlyAccessArgs{Program: r.URL.Query().Get("program")}
	router.WrapRequireAuth(func(clientSession *session.ClientSession) (*model.EarlyAccessResult, error) {
		return model.GetEarlyAccess(args, clientSession)
	}, w, r)
}

// Asks for an early access program.
func EarlyAccessRequest(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.RequestEarlyAccess, w, r)
}

// Leaves an early access program's waiting list.
func EarlyAccessLeave(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireAuth(model.LeaveEarlyAccess, w, r)
}
