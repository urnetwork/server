package controller

import (
	"net/http"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Account deletion takes the admin's sign-in, never a client token. A client
// token carries the admin's user id, and every device of the network keeps
// one, a provider host's too, so with only the admin check any one device
// could delete the whole account. The router refuses a client token on the
// route first (api/route_authz.go); this is the same rule where the deletion
// is decided.
func TestNetworkRemoveRefusesTheAdminsClientToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		networkId, adminUserId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "removeclienttoken", adminUserId)
		// the removal's Stripe step searches the network's subscriptions
		newNetworkRemoveStripeFake(tb)
		signIn := session.NewByJwt(networkId, adminUserId, "removeclienttoken", false, false)

		deviceSession := session.Testing_CreateClientSession(ctx, signIn.Client(server.NewId(), server.NewId()))
		defer deviceSession.Cancel()
		_, err := NetworkRemove(deviceSession)
		requireRefusalAnswer(tb, err, http.StatusForbidden, "Could not remove network")

		adminSession := session.Testing_CreateClientSession(ctx, signIn)
		defer adminSession.Cancel()
		if model.GetNetwork(adminSession) == nil {
			tb.Fatal("a client token of the admin deleted the network")
		}
		result, err := NetworkRemove(adminSession)
		if err != nil || result == nil || result.Error != nil {
			tb.Fatalf("the admin's sign-in: remove = %#v, %v", result, err)
		}
		if model.GetNetwork(adminSession) != nil {
			tb.Fatal("the admin's sign-in did not delete the network")
		}
	})
}
