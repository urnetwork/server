package handlers

import (
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// §17.16's share tables, Client class on the strict_exp allowlist
// (api/route_authz.go): a sidecar of either network reads both sealed tables, the
// invited network replaces its own at a higher version, a device of an Owner or
// Admin of either ends the share or files what its network signed of it, and each
// network lists the shares it is a side of. POST /acl/invite and POST /acl/accept-invite, which file and bind a share,
// are ACL-M6-03's.

// GET /network/bridge/share/<share_id>. Any sidecar of either network reads it,
// whoever may end the share: each host reads the share it serves or reaches, and
// what it reads is sealed.
func GetNetworkBridgeShare(w http.ResponseWriter, r *http.Request) {
	shareId, err := server.ParseId(router.GetPathValues(r)[0])
	if err != nil {
		http.Error(w, "Invalid share id.", http.StatusBadRequest)
		return
	}
	impl := func(clientSession *session.ClientSession) (*model.NetworkBridgeShareResult, error) {
		return model.GetNetworkBridgeShareForSidecar(shareId, clientSession)
	}
	router.WrapRequireClient(impl, w, r)
}

// PUT /network/bridge/share/<share_id>.
func PutNetworkBridgeShare(w http.ResponseWriter, r *http.Request) {
	shareId, err := server.ParseId(router.GetPathValues(r)[0])
	if err != nil {
		http.Error(w, "Invalid share id.", http.StatusBadRequest)
		return
	}
	impl := func(put *model.PutNetworkBridgeShareArgs, clientSession *session.ClientSession) (*model.NetworkBridgeShareResult, error) {
		return model.PutNetworkBridgeShareForSidecar(shareId, put, clientSession)
	}
	router.WrapWithInputRequireClient(impl, w, r)
}

// DELETE /network/bridge/share/<share_id>.
func EndNetworkBridgeShare(w http.ResponseWriter, r *http.Request) {
	shareId, err := server.ParseId(router.GetPathValues(r)[0])
	if err != nil {
		http.Error(w, "Invalid share id.", http.StatusBadRequest)
		return
	}
	impl := func(clientSession *session.ClientSession) (*model.EndNetworkBridgeShareResult, error) {
		return model.EndNetworkBridgeShareForSidecar(shareId, clientSession)
	}
	router.WrapRequireClient(impl, w, r)
}

// PUT /network/bridge/share/<share_id>/statement.
func PutNetworkShareStatement(w http.ResponseWriter, r *http.Request) {
	shareId, err := server.ParseId(router.GetPathValues(r)[0])
	if err != nil {
		http.Error(w, "Invalid share id.", http.StatusBadRequest)
		return
	}
	impl := func(put *model.PutNetworkShareStatementArgs, clientSession *session.ClientSession) (*model.PutNetworkShareStatementResult, error) {
		return model.PutNetworkShareStatementForSidecar(shareId, put, clientSession)
	}
	router.WrapWithInputRequireClient(impl, w, r)
}

// GET /network/bridge/shares, with ?statements=false for the shares alone.
func GetNetworkBridgeShares(w http.ResponseWriter, r *http.Request) {
	statements := r.URL.Query().Get("statements") != "false"
	impl := func(clientSession *session.ClientSession) (*model.NetworkBridgeSharesResult, error) {
		return model.GetNetworkBridgeSharesForSidecar(statements, clientSession)
	}
	router.WrapRequireClient(impl, w, r)
}
