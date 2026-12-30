package controller

// The refusal of a removed sidecar's read of the log (§5.6, §7.10; D-CORE-29): GET /network/config/projection's 401
// names the signed entry that removed the caller, and nothing else. The credential stays refused, here and everywhere.

import (
	"fmt"
	"net/http"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The refusal's JSON body: every coded refusal's {"error", "code"}, with the AuthEntry that removed the caller.
type NetworkConfigRemovedResult struct {
	Error      string `json:"error"`
	Code       string `json:"code"`
	Revocation []byte `json:"revocation"`
}

// A removed sidecar's 401.
type NetworkConfigRemovedError struct {
	// The AuthEntry as the log holds it.
	Entry []byte
}

// The status and the fixed text the router answers, as for any refused credential.
func (self *NetworkConfigRemovedError) Error() string {
	return fmt.Sprintf("%d Not authorized.", http.StatusUnauthorized)
}

// What the router writes under the status (router.RaiseHttpError).
func (self *NetworkConfigRemovedError) HttpErrorResultBody() any {
	return &NetworkConfigRemovedResult{Error: "Not authorized.", Code: sidecarBindCodeRevoked, Revocation: self.Entry}
}

// The answer to a read of the log authErr refused: a NetworkConfigRemovedError where the credential is one api signed,
// unexpired, of a client bound to a sidecar the caller's own network's log removed by a signed statement; nil, for the
// plain refusal, in every other case, a log api does not hold (Community's) and a read that fails among them. The log
// alone says so, never the identity's row, which the entry's effects mark a moment later: a member's removal ends their
// clients before it is signed, and their devices ask once it is (§7.10).
func NetworkConfigRefusal(clientSession *session.ClientSession, req *http.Request, authErr error) (refusal error) {
	if r := server.HandleError(func() {
		ctx := clientSession.Ctx
		byJwt := session.RefusedClientByJwt(ctx, req, authErr)
		if byJwt == nil || !server.SidecarMg1Linked() {
			return
		}
		identity := model.GetSidecarIdentityByClient(ctx, byJwt.NetworkId, *byJwt.ClientId)
		if identity == nil || identity.NetworkId != byJwt.NetworkId {
			return
		}
		if err := model.ConfigLogReadLocalCheck(ctx, byJwt.NetworkId); err != nil {
			return
		}
		sequencer, err := model.CurrentConfigLogSequencer()
		if err != nil {
			return
		}
		entry, err := sequencer.SidecarRemovalEntry(ctx, byJwt.NetworkId, identity.SidecarId)
		if err != nil {
			glog.Infof("[config]%s the removal of a refused client was not read: %v\n", byJwt.NetworkId, err)
			return
		}
		if entry != nil {
			refusal = &NetworkConfigRemovedError{Entry: entry}
		}
	}); r != nil {
		glog.Infof("[config]a refused client's removal was not read: %v\n", r)
		return nil
	}
	return refusal
}
