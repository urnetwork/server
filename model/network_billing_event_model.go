package model

// The admin events of what the network buys (§7.11): one a checkout of its plan, which names it by a hash of the
// processor's id, and one a change of its Team's seats.

import (
	"context"
	"crypto/sha256"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// POST /network/team-checkout, where it gave a checkout of the team plan (§7.11).
const AdminEventActionBillingCheckout = "billing.checkout"

// A checkout of the network's plan, by an id of its own that says nothing of the processor's (billingCheckoutId).
const AdminEventTargetCheckout = "checkout"

// POST /network/team-seats, where the processor made the change: seats bought, or removed with the next period.
const (
	AdminEventActionBillingSeats       = "billing.seats"
	AdminEventActionBillingSeatsRemove = "billing.seats_remove"
)

// A change of a Team's seats, by its own id (TeamSeatChange).
const AdminEventTargetSeatChange = "seat_change"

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
		if !billingEventRecordedInTx(ctx, tx, networkId, AdminEventTargetCheckout, checkoutId) {
			AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionBillingCheckout, AdminEventTargetCheckout, &checkoutId))
		}
	}, server.TxReadCommitted)
}

// Records a change of the Team's seats that the processor made, as the act of the person who asked for it. One change
// has one event, however often it is finished, and one that left the seats as they were has none.
func AddBillingSeatsEvent(ctx context.Context, change *TeamSeatChange) {
	if !server.SidecarMg1Linked() || change.ToSeatCount == change.FromSeatCount {
		return
	}
	action := AdminEventActionBillingSeats
	if change.ToSeatCount < change.FromSeatCount {
		action = AdminEventActionBillingSeatsRemove
	}
	changeId, userId := change.ChangeId, change.UserId
	server.Tx(ctx, func(tx server.PgTx) {
		if billingEventRecordedInTx(ctx, tx, change.NetworkId, AdminEventTargetSeatChange, changeId) {
			return
		}
		AddAdminEventInTx(ctx, tx, &AdminEvent{
			NetworkId:  change.NetworkId,
			ActorKind:  AdminEventActorUser,
			ActorId:    &userId,
			Action:     action,
			TargetKind: AdminEventTargetSeatChange,
			TargetId:   &changeId,
			Result:     AdminEventResultOk,
		})
	}, server.TxReadCommitted)
}

// Whether the network's log has an event on the target of the kind. The log's lock is held from here to tx's end, so two
// answers about one purchase record it once.
func billingEventRecordedInTx(ctx context.Context, tx server.PgTx, networkId server.Id, targetKind string, targetId server.Id) (recorded bool) {
	lockAdminEventChainInTx(ctx, tx, networkId)
	server.Raise(tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM network_admin_event WHERE network_id = $1 AND target_kind = $2 AND target_id = $3
		)
	`, networkId, targetKind, targetId).Scan(&recorded))
	return
}
