package handlers

import (
	"net/http"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// §8.17's api routes, Client class on the strict_exp allowlist
// (api/route_authz.go).

// POST /acl/ack: a client token only, the client that applied the version.
func AclAck(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireClient(model.AclAck, w, r)
}

// POST /acl/invite: §8.11's invite, by a sidecar of the inviting network
// (ACL-M6-03).
func AclInvite(w http.ResponseWriter, r *http.Request) {
	router.WrapWithInputRequireClient(model.AclInvite, w, r)
}

// POST /acl/accept-invite: §8.11's look, claim or completion, by a sidecar of the
// invited network (ACL-M6-03). A look answers the invite, the others the share.
func AclAcceptInvite(w http.ResponseWriter, r *http.Request) {
	impl := func(accept *model.AclAcceptInviteArgs, clientSession *session.ClientSession) (any, error) {
		if accept != nil && accept.Look {
			return model.AclLookInvite(accept, clientSession)
		}
		return model.AclAcceptInvite(accept, clientSession)
	}
	router.WrapWithInputRequireClient(impl, w, r)
}
