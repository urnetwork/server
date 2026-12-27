package model

// A payment on its way to a network, for the deletion after a plan's end (network_plan_end_delete.go; owner decision 1504):
// somebody paid, and no plan or credit counts it yet. While one stands nothing of the network is deleted.
//
//	a coin's       a transfer that an invoice of the network received and that is neither credited nor given back: seen,
//	               confirmed, held for an operator, or dropped from its chain in the last 30 days, which may show it again;
//	               and a Solana transfer that an operator has yet to match or give back
//	a bank debit   a Stripe checkout that the person completed and whose money takes days to come. Its row is written by
//	               the webhook that says so and stands 14 days at most. The one that says that the money came leaves it a day
//	               more, since what the money buys is credited by an event of its own; the one that says that none will
//	               come takes it away
//
// An open invoice is no payment yet, but its coins may be on their way before any chain shows them, so nothing is deleted
// while one is open either (networkInvoiceOpenSql). It holds back no mail and moves no day.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/server"
)

const (
	// How long a completed checkout's money may take. The slowest bank debit that Stripe has settles in under two weeks.
	networkCheckoutUnpaidMax = 14 * 24 * time.Hour
	// How long after its money came a checkout still counts as on its way.
	networkCheckoutPaidRest = 24 * time.Hour
	// How long a transfer that its chain dropped may still come back.
	networkOrphanedReceiptDays = 30
)

var errNetworkCheckoutUnpaid = errors.New("network payment: the checkout's payment did not record")

// Whether a payment is on its way to the network that the SQL expression networkId names at now, a statement's argument, as
// SQL.
func networkPaymentUnderWaySql(networkId string, now string) string {
	return fmt.Sprintf(`(EXISTS (
		SELECT 1
		FROM crypto_payment_receipt receipt
		INNER JOIN crypto_payment_intent invoice ON invoice.intent_id = receipt.intent_id
		WHERE invoice.network_id = %[1]s AND (
			receipt.state IN ('%[3]s', '%[4]s', '%[5]s') OR
			(receipt.state = '%[6]s' AND %[2]s::timestamp - interval '%[7]d days' < receipt.update_time)
		)
	) OR EXISTS (
		SELECT 1
		FROM solana_unfulfilled_payment unmatched
		WHERE unmatched.network_id = %[1]s AND unmatched.reason <> '%[8]s'
	) OR EXISTS (
		SELECT 1
		FROM network_checkout_unpaid checkout
		WHERE checkout.network_id = %[1]s AND %[2]s::timestamp < checkout.end_time
	))`, networkId, now, CryptoReceiptStateSeen, CryptoReceiptStateConfirmed, CryptoReceiptStateReview, CryptoReceiptStateOrphaned, networkOrphanedReceiptDays, SolanaUnfulfilledReasonReturned)
}

// Whether an invoice of the network that the SQL expression networkId names is open at now, a statement's argument, as SQL.
func networkInvoiceOpenSql(networkId string, now string) string {
	return fmt.Sprintf(`(EXISTS (
		SELECT 1
		FROM crypto_payment_intent invoice
		WHERE invoice.network_id = %[1]s AND invoice.credited_at IS NULL AND invoice.voided_at IS NULL AND %[2]s::timestamp < invoice.expires_at
	) OR EXISTS (
		SELECT 1
		FROM solana_payment_intent invoice
		WHERE invoice.network_id = %[1]s AND invoice.tx_signature IS NULL AND %[2]s::timestamp < invoice.expires_at
	))`, networkId, now)
}

// Records that a checkout of the network was completed and its money is still to come. Told again, it stands no longer.
func AddNetworkCheckoutUnpaid(ctx context.Context, networkId server.Id, checkoutId string, now time.Time) error {
	if !server.SidecarPlanEndNoticeLinked() || checkoutId == "" {
		return nil
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_checkout_unpaid (network_id, checkout_id, end_time)
				VALUES ($1, $2, $3)
				ON CONFLICT (network_id, checkout_id) DO NOTHING
			`, networkId, checkoutId, now.UTC().Add(networkCheckoutUnpaidMax)))
		})
	}); r != nil {
		return errNetworkCheckoutUnpaid
	}
	return nil
}

// Records that the checkout's money came, or that none will.
func EndNetworkCheckoutUnpaid(ctx context.Context, networkId server.Id, checkoutId string, paid bool, now time.Time) error {
	if !server.SidecarPlanEndNoticeLinked() || checkoutId == "" {
		return nil
	}
	endTime := now.UTC()
	if paid {
		endTime = endTime.Add(networkCheckoutPaidRest)
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_checkout_unpaid
				SET end_time = LEAST(end_time, $3)
				WHERE network_id = $1 AND checkout_id = $2
			`, networkId, checkoutId, endTime))
		})
	}); r != nil {
		return errNetworkCheckoutUnpaid
	}
	return nil
}

// Removes the checkouts that count no longer.
func removeEndedNetworkCheckouts(ctx context.Context, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_checkout_unpaid WHERE end_time <= $1`, now.UTC()))
	})
}
