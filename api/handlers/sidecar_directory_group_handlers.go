package handlers

import (
	"net/http"
	"strconv"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// GET /sidecar/directory-groups?after=<group_id>&limit=<n> (§7.6): the groups at the team's sign-in provider with the
// members in them, or who left them, a page at a time. Client class on §7.4's strict_exp allowlist (api/route_authz.go);
// the model answers a standing device of an Owner or Admin and the scim_signer, 403 to every other credential.
func GetSidecarDirectoryGroups(w http.ResponseWriter, r *http.Request) {
	args := &model.GetSidecarDirectoryGroupsArgs{}
	query := r.URL.Query()
	if value := query.Get("after"); value != "" {
		after, err := server.ParseId(value)
		if err != nil {
			http.Error(w, "Invalid group id.", http.StatusBadRequest)
			return
		}
		args.After = &after
	}
	if value := query.Get("limit"); value != "" {
		limit, err := strconv.Atoi(value)
		if err != nil || limit <= 0 {
			http.Error(w, "Invalid limit.", http.StatusBadRequest)
			return
		}
		args.Limit = limit
	}
	impl := func(clientSession *session.ClientSession) (*model.GetSidecarDirectoryGroupsResult, error) {
		return model.GetSidecarDirectoryGroups(args, clientSession)
	}
	router.WrapRequireAuth(router.PrivateErrors(impl), w, r)
}
