// The compute:buy grant of api's compute routes (DESIGN-COMPUTE §9.10, §16.2): a Member whom a rule of the network lets
// buy credits, redeems and buys as an Owner does. Judged by sidecar/handler over the gate cache's verified state, the
// same state that names the caller. A member whose access was ended at once stays in that state until the team signs it
// (owner decision 1446), so a grant is given only while network_member holds the member and not as pending.
package api

import (
	"context"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
)

func init() {
	handler.RegisterComputeBuyGrant(func(caller *handler.ComputeApiCaller) bool {
		state, acl, loaded := computeApiBuyState(caller.NetworkId)
		if !loaded || !handler.ComputeApiBuyGranted(state, acl, caller, time.Now()) {
			return false
		}
		role, _, live := computeApiMemberAccess(context.Background(), caller.NetworkId, *caller.MemberId)
		return live && role == bridge.MemberRole_MEMBER_ROLE_MEMBER
	})
}

// The verified state a grant is read from and its acl part; false while the gate cache holds none, which asks it for a
// load, so a Member's grant is read from their next request on. Tests replace it.
var computeApiBuyState = func(networkId server.Id) (handler.ComputeApiVerifiedState, *sidecar.AclState, bool) {
	cache := controller.ApiAuthorizationCache()
	if cache == nil {
		return nil, nil, false
	}
	snapshot := sidecar.RequestAclGateSnapshot(cache, networkId)
	state, err := handler.ComputeApiStateOf(snapshot)
	if err != nil {
		return nil, nil, false
	}
	return state, snapshot.Acl, true
}
