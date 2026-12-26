// The compute:buy grant of api's compute routes (DESIGN-COMPUTE §9.10, §16.2): a Member whom a rule of the network lets
// buy credits, redeems and buys as an Owner does. Judged by sidecar/handler over the gate cache's verified state, the
// same state that names the caller.
package api

import (
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/handler"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
)

func init() {
	handler.RegisterComputeBuyGrant(func(caller *handler.ComputeApiCaller) bool {
		state, acl, loaded := computeApiBuyState(caller.NetworkId)
		return loaded && handler.ComputeApiBuyGranted(state, acl, caller, time.Now())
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
