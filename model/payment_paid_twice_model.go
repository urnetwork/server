package model

// Support's list of plans that a network paid for twice (owner decision 1601): the second payment of two first plans,
// a compute plan's or a Team's, that crossed. The second plan does not renew beside the first
// (controller/compute_stripe_tier_twice.go, controller/team_stripe_duplicate.go). Whether its money goes back is
// support's to decide, each case by itself, and nothing gives it back alone.
//
// An entry is a payment_reconciliation_event of store stripe, action paid_twice, its evidence the second subscription,
// written once for each. It waits until a person says what became of it: paid_twice_decided, the same evidence, with
// their reason. `bringyourctl payments paid-twice` lists what waits and writes the decision; the hourly payment
// reconciliation counts what waits (urnetwork_payment_reconcile_paid_twice_waiting).

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server"
)

const (
	PaymentReconcileActionPaidTwice        = "paid_twice"
	PaymentReconcileActionPaidTwiceDecided = "paid_twice_decided"
)

// What was paid for twice.
const (
	PaidTwicePlanCompute = "compute"
	PaidTwicePlanTeam    = "team"
)

// No plan on the list waits under that subscription.
var ErrPaidTwiceNotWaiting = errors.New("no plan paid twice waits under this subscription")

// One second payment.
type PaidTwice struct {
	NetworkId server.Id
	Plan      string
	// The subscription that was paid for although the first one ran, and the first.
	SubscriptionId      string
	FirstSubscriptionId string
	// The invoice that the second payment paid, "" where the event named none.
	InvoiceId string
	// When it came on the list.
	Time time.Time
}

func (self *PaidTwice) event() *PaymentReconciliationEvent {
	return &PaymentReconciliationEvent{
		RunId: server.NewId(), Store: SubscriptionMarketStripe, NetworkId: &self.NetworkId,
		Action: PaymentReconcileActionPaidTwice, Evidence: self.SubscriptionId,
		Details: map[string]any{"plan": self.Plan, "first_subscription": self.FirstSubscriptionId, "invoice": self.InvoiceId},
	}
}

// Puts paidTwice on the list, once for its subscription.
func AddPaidTwice(ctx context.Context, paidTwice *PaidTwice) error {
	_, err := AddPaymentReconciliationEventOnceInConn(nil, ctx, paidTwice.event())
	return err
}

// AddPaidTwice in the caller's transaction.
func AddPaidTwiceInTx(ctx context.Context, tx server.PgTx, paidTwice *PaidTwice) {
	AddPaymentReconciliationEventOnceInTx(tx, ctx, paidTwice.event())
}

// What waits for a person's decision, the oldest first, at most limit.
func ListPaidTwice(ctx context.Context, limit int) []*PaidTwice {
	return ListPaidTwiceInConn(nil, ctx, limit)
}

// ListPaidTwice on the caller's PostgreSQL session; nil acquires one.
func ListPaidTwiceInConn(connOwner server.PgConn, ctx context.Context, limit int) []*PaidTwice {
	waiting := []*PaidTwice{}
	events := getUnresolvedPaymentReconcileEventsInConn(
		connOwner, ctx, SubscriptionMarketStripe, PaymentReconcileActionPaidTwice, []string{PaymentReconcileActionPaidTwiceDecided}, limit,
	)
	for _, event := range events {
		text := func(key string) string {
			value, _ := event.Details[key].(string)
			return value
		}
		paidTwice := &PaidTwice{
			Plan: text("plan"), SubscriptionId: event.Evidence, FirstSubscriptionId: text("first_subscription"), InvoiceId: text("invoice"),
			Time: event.EventTime.UTC(),
		}
		if event.NetworkId != nil {
			paidTwice.NetworkId = *event.NetworkId
		}
		waiting = append(waiting, paidTwice)
	}
	return waiting
}

// How many wait, on the caller's PostgreSQL session; nil acquires one.
func CountPaidTwiceInConn(connOwner server.PgConn, ctx context.Context) (count int64) {
	server.DbInConn(ctx, connOwner, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT count(DISTINCT e.evidence) FROM payment_reconciliation_event e
			WHERE e.store = $1 AND e.action = $2 AND NOT e.dry_run AND NOT EXISTS (
				SELECT 1 FROM payment_reconciliation_event decided
				WHERE decided.store = e.store AND decided.action = $3 AND decided.evidence = e.evidence AND NOT decided.dry_run
			)
			`,
			SubscriptionMarketStripe, PaymentReconcileActionPaidTwice, PaymentReconcileActionPaidTwiceDecided,
		).Scan(&count))
	})
	return
}

// Writes what a person decided of the plan that waits under subscriptionId, which takes it off the list. It moves no
// money. ErrPaidTwiceNotWaiting where none waits, so a decision is written once.
func DecidePaidTwice(ctx context.Context, subscriptionId string, reason string) (returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			returnErr = nil
			var networkId *server.Id
			waits := false
			result, err := tx.Query(
				ctx,
				`
				SELECT network_id FROM payment_reconciliation_event
				WHERE store = $1 AND action = $2 AND evidence = $3 AND NOT dry_run
				ORDER BY event_time, event_id
				LIMIT 1
				FOR UPDATE
				`,
				SubscriptionMarketStripe, PaymentReconcileActionPaidTwice, subscriptionId,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&networkId))
					waits = true
				}
			})
			if !waits || !AddPaymentReconciliationEventOnceInTx(tx, ctx, &PaymentReconciliationEvent{
				RunId: server.NewId(), Store: SubscriptionMarketStripe, NetworkId: networkId,
				Action: PaymentReconcileActionPaidTwiceDecided, Evidence: subscriptionId, Details: map[string]any{"reason": reason},
			}) {
				returnErr = ErrPaidTwiceNotWaiting
			}
		}, server.TxReadCommitted)
	}, func(err error) {
		returnErr = err
	})
	return
}
