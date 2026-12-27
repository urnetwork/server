package controller

// POST /sidecar/removal-preview {sidecar_id, admitted} (owner decision 1592): whether the removal of a device would sign
// its app out of URnetwork too, for the sentence a person reads before they confirm it. Nothing is changed.
//
// Client class, on the strict_exp allowlist. The caller is a sidecar's own client, as a signed removal's is, and
// admitted names the devices that its verified log admits without the removed one, since the server may hold no log and
// believes no row of its own there. The answer is the removal's own rule (model/network_client_remove_sign_in_preview.go):
// signs_out for a device that is lost, signs_out_compromise for one that somebody else may have used. Both are false for
// a removal that would be refused, and for a device the server doesn't know.

import (
	"fmt"
	"net/http"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

type SidecarRemovalPreviewArgs struct {
	SidecarId server.Id `json:"sidecar_id"`
	// the devices that the caller's verified log admits without it
	Admitted []server.Id `json:"admitted,omitempty"`
}

type SidecarRemovalPreviewResult struct {
	SignsOut           bool `json:"signs_out"`
	SignsOutCompromise bool `json:"signs_out_compromise"`
}

// See the file header.
func SidecarRemovalPreview(args *SidecarRemovalPreviewArgs, clientSession *session.ClientSession) (*SidecarRemovalPreviewResult, error) {
	if !server.SidecarMg1Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, sidecarIdentityUnavailableMessage)
	}
	if args == nil || args.SidecarId == (server.Id{}) {
		return nil, fmt.Errorf("%d A sidecar_id is required.", http.StatusBadRequest)
	}
	refusedCaller := fmt.Errorf("%d The caller is no device that could remove one.", http.StatusForbidden)
	if clientSession.ByJwt == nil || clientSession.ByJwt.ClientId == nil {
		return nil, refusedCaller
	}
	signOut, ok, err := model.PreviewRemovalSignOut(clientSession, args.SidecarId, args.Admitted)
	if err != nil {
		glog.Infof("[sidecar]network %s: no answer to what a removal would sign out: %s\n", clientSession.ByJwt.NetworkId, err)
		return nil, fmt.Errorf("%d The network's state is not available.", http.StatusServiceUnavailable)
	}
	if !ok {
		return nil, refusedCaller
	}
	return &SidecarRemovalPreviewResult{SignsOut: signOut.Lost, SignsOutCompromise: signOut.Compromise}, nil
}
