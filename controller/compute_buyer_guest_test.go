package controller

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The buyer's login method, answered without a database.
func cryptoTestHasAuthMethod(t testing.TB, hasAnyAuthMethod bool) {
	previous := purchaseHasAnyAuthMethod
	purchaseHasAnyAuthMethod = func(context.Context, server.Id) bool { return hasAnyAuthMethod }
	t.Cleanup(func() { purchaseHasAnyAuthMethod = previous })
}

// A refreshed guest has no sign-in, whatever its token claims.
func TestComputeBuyerIsGuest(t *testing.T) {
	clientSession := session.NewLocalClientSession(context.Background(), "127.0.0.1:1", &session.ByJwt{
		NetworkId: server.NewId(),
		UserId:    server.NewId(),
	})
	cryptoTestHasAuthMethod(t, false)
	if !ComputeBuyerIsGuest(clientSession) {
		t.Fatal("a person with no sign-in may open a compute checkout")
	}
	cryptoTestHasAuthMethod(t, true)
	if ComputeBuyerIsGuest(clientSession) {
		t.Fatal("a person with a sign-in is refused a compute checkout")
	}
}
