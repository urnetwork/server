package controller

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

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
		if result.DeletedNetworkId == nil || *result.DeletedNetworkId != networkId || !model.IsNetworkDeleted(ctx, networkId) {
			tb.Fatal("the confirmed personal deletion did not report its committed network")
		}
		if body, err := json.Marshal(result); err != nil || string(body) != `{"deleted_network_id":"`+networkId.String()+`"}` {
			tb.Fatalf("unexpected personal deletion answer: %s %v", body, err)
		}
		if model.GetNetwork(adminSession) != nil {
			tb.Fatal("the admin's sign-in did not delete the network")
		}
	})
}

// The refusal comes before the provider steps: with a Stripe renewal active, a
// client token of the admin cancels nothing and deletes nothing. With only the
// admin check, one device's token cancelled the account's subscription on its
// way to deleting the account.
func TestNetworkRemoveClientTokenCancelsNoSubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		networkId, adminUserId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "removeclientstripe", adminUserId)
		fake := newNetworkRemoveStripeFake(tb)
		now := server.NowUtc()
		invoiceId, subscriptionId := "in_synthetic_client_token", "sub_synthetic_client_token"
		addNetworkRemoveStripeRenewal(tb, ctx, networkId, invoiceId, now.Add(-time.Hour), now.Add(time.Hour))
		fake.add(invoiceId, subscriptionId, "active", http.StatusOK)

		signIn := session.NewByJwt(networkId, adminUserId, "removeclientstripe", false, false)
		deviceSession := session.Testing_CreateClientSession(ctx, signIn.Client(server.NewId(), server.NewId()))
		defer deviceSession.Cancel()
		result, err := NetworkRemove(deviceSession)
		if get, deleted := fake.counts(invoiceId, subscriptionId); get != 0 || deleted != 0 {
			tb.Fatalf("a client token's provider calls = get %d delete %d, want 0/0 (remove = %#v, %v)", get, deleted, result, err)
		}
		requireRefusalAnswer(tb, err, http.StatusForbidden, "Could not remove network")
		if !networkRemoveStripeRenewalActive(ctx, networkId, invoiceId) {
			tb.Fatal("a client token closed the renewal")
		}
		if model.GetNetwork(networkRemoveTestSession(ctx, networkId, adminUserId)) == nil {
			tb.Fatal("a client token deleted the network")
		}
	})
}
