package model

// The admin event of a checkout of the network's plan (§7.11): one a checkout, which names it by a hash of the
// processor's id.

import (
	"crypto/sha256"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// POST /network/team-checkout, where it gave a checkout of the team plan (§7.11).
const AdminEventActionBillingCheckout = "billing.checkout"

// A checkout of the network's plan, by an id of its own that says nothing of the processor's (billingCheckoutId).
const AdminEventTargetCheckout = "checkout"

// The domain of the id a checkout's event names, so no other hash in the server can pass for one.
const billingCheckoutIdDomain = "urnetwork billing checkout v1\x00"

// The id a checkout's event names: a hash of the processor's session id, the same for each of its answers.
func billingCheckoutId(checkoutSessionId string) server.Id {
	digest := sha256.Sum256([]byte(billingCheckoutIdDomain + checkoutSessionId))
	return server.RequireIdFromBytes(digest[:len(server.Id{})])
}

// Records that the session's caller was given a checkout of its network's plan. One checkout has one event, the first
// caller's, however many requests are answered with it.
func AddBillingCheckoutEvent(clientSession *session.ClientSession, checkoutSessionId string) {
	if !server.SidecarMg1Linked() {
		return
	}
	ctx, networkId := clientSession.Ctx, clientSession.ByJwt.NetworkId
	checkoutId := billingCheckoutId(checkoutSessionId)
	server.Tx(ctx, func(tx server.PgTx) {
		lockAdminEventChainInTx(ctx, tx, networkId)
		var recorded bool
		server.Raise(tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM network_admin_event WHERE network_id = $1 AND action = $2 AND target_id = $3
			)
		`, networkId, AdminEventActionBillingCheckout, checkoutId).Scan(&recorded))
		if !recorded {
			AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionBillingCheckout, AdminEventTargetCheckout, &checkoutId))
		}
	}, server.TxReadCommitted)
}
