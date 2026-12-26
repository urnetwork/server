package controller

// A guest pays first and adds a sign-in after (owner, 2026-12-22), with every way
// to pay. A guest is a network with no login method (isGuestNetwork); guest signup
// is retired, so these are the ones made before.
//
// What a guest pays for is tied to the device it is signed in on. The balance says
// so until something signs back in to the network (paidWithoutSignIn), and the
// client asks for a sign-in right after the payment and at every start. AddAuth
// adds it to the same network, so the plan, its renewals and its data stay. A
// sign-in that belongs to another account is refused with a code
// (model.AddAuthErrorCodeSignInInUse), and neither account changes. Until then the
// idle device cleanup leaves the network's devices
// (model.RemoveDisconnectedNetworkClients).
//
// Every purchase used to refuse a guest, since nothing could sign back in to what
// it bought (support inbox 7334).

import (
	"context"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// What a guest with something paid is told when the sign-in it adds opens another
// account (owner, 2026-12-22). The clients show it as it is.
const paidGuestSignInInUseMessage = "This sign-in already belongs to another account. Use a different one, so you keep what you paid for here."

// Whether the session's network has something paid, by any store or with data, and
// no sign-in that opens it again. A free trial with a card counts: the card is
// charged at its end.
func paidWithoutSignIn(clientSession *session.ClientSession, markets []model.SubscriptionMarket, balances []*model.TransferBalance) bool {
	paid := 0 < len(markets)
	for _, balance := range balances {
		// the data of a Play data plan has only a subsidy revenue
		paid = paid || 0 < balance.NetRevenue || balance.Paid && !balance.Pro
	}
	return paid && !model.HasUsableAuthMethod(clientSession.Ctx, clientSession.ByJwt.UserId)
}

// Whether the network a buyer named is a visitor's of the speed test site, which is
// removed within the day (model/lag_guest_model.go): nothing is sold for it.
func expiringDestination(ctx context.Context, networkId server.Id) bool {
	return model.GetLagGuest(ctx, networkId) != nil
}
