package model

// App Store Family Sharing grants (owner 2026-12-08, "Give family members
// Pro"). Family Sharing is on for the App Store subscription: when the
// organizer subscribes, each family member's Apple account gets a copy of the
// subscription (inAppOwnershipType FAMILY_SHARED) with its own original
// transaction id, renewed and revoked with the organizer's. A copy is not a
// purchase (the organizer pays once), so it is never credited as one: the
// apple_subscription_transaction ledger, revenue, sales notices, founder,
// trial and win-back reads never see it. It is a family grant:
//
//   - a family member's copy is bound, once, to the network whose signed-in
//     app reports it, in apple_offer_code_binding with offer identifier
//     AppleBindingFamilyShared (controller/apple_family_grant_controller.go);
//     one copy binds to one network and the binding never moves;
//   - each of the copy's transactions writes one supporter window on that
//     network in the SubscriptionMarketAppleFamily market: no revenue, its paid
//     end at the transaction's expiry, its end a day of grace later as every
//     App Store window has, and a Pro marker of 0 bytes for the same window,
//     so the network is Pro and its cycle grant gives Pro's data for as long
//     as the organizer keeps paying (pro_grant_cycle_model.go);
//   - a revocation (REVOKE: the organizer stopped sharing, left the family or
//     was refunded; REFUND), and an expiry, end the transaction's window now
//     (EndReconciledEntitlementForTransactionsInTx).
//
// The market is outside SubscriptionMarkets, so the subscription dashboard,
// its revenue and the payment monitor count no family grant as a sale or a
// subscriber; the snapshot counts the grants on their own
// (subscription_metrics_model.go). With no revenue its traffic is unpaid, as a
// sandbox tester's is: the organizer's payment already pays for the period on
// the organizer's network.

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server/v2026"
)

// SubscriptionMarketAppleFamily is the market of an App Store Family Sharing
// grant: a family member's Pro from the organizer's subscription, not a sale.
const SubscriptionMarketAppleFamily = "apple_family"

// AppleBindingFamilyShared is the offer_identifier of a binding of a family
// member's copy of the subscription to the network whose signed-in app
// reported it.
const AppleBindingFamilyShared = "family_shared"

// AppleFamilyGrant is one transaction of a family member's copy, as a grant
// to the network the copy is bound to.
type AppleFamilyGrant struct {
	NetworkId     server.Id
	TransactionId string
	// Apple's purchaseDate and expiresDate of the transaction
	StartTime   time.Time
	PaidEndTime time.Time
	// the window's end: PaidEndTime and the store's grace
	EndTime time.Time
}

// AddAppleFamilyGrantInTx writes the grant's window and Pro marker and
// grants its cycle, once per transaction: true when this call wrote it. The
// grant's lock serializes reports and notifications of one transaction, and
// the window it wrote is the record that it was granted. The tx must be
// ReadCommitted, so the check after the lock sees a concurrent grant, and the
// cycle grant reads the chain after its own lock (GrantProCycleInTx).
func AddAppleFamilyGrantInTx(tx server.PgTx, ctx context.Context, grant *AppleFamilyGrant) (granted bool, returnErr error) {
	if grant.TransactionId == "" || !grant.StartTime.Before(grant.EndTime) {
		return false, fmt.Errorf("invalid family grant window for transaction %q", grant.TransactionId)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("apple-family-grant:%s", grant.TransactionId),
	))
	exists := false
	result, err := tx.Query(
		ctx,
		`
			SELECT 1 FROM subscription_renewal
			WHERE network_id = $1
			  AND subscription_type = $2
			  AND market = $3
			  AND transaction_id = $4
			LIMIT 1
		`,
		grant.NetworkId,
		SubscriptionTypeSupporter,
		SubscriptionMarketAppleFamily,
		grant.TransactionId,
	)
	server.WithPgResult(result, err, func() {
		exists = result.Next()
	})
	if exists {
		return false, nil
	}
	paidEndTime := grant.PaidEndTime
	if err := AddSubscriptionRenewalInTx(tx, ctx, &SubscriptionRenewal{
		NetworkId:          grant.NetworkId,
		SubscriptionType:   SubscriptionTypeSupporter,
		StartTime:          grant.StartTime,
		EndTime:            grant.EndTime,
		NetRevenue:         0,
		SubscriptionMarket: SubscriptionMarketAppleFamily,
		TransactionId:      grant.TransactionId,
		PaidEndTime:        &paidEndTime,
	}); err != nil {
		return false, err
	}
	// the window's Pro marker holds no data and no revenue; the cycle grant
	// below holds the period's data
	AddTransferBalanceInTx(ctx, tx, &TransferBalance{
		NetworkId:             grant.NetworkId,
		StartTime:             grant.StartTime,
		EndTime:               grant.EndTime,
		StartBalanceByteCount: 0,
		NetRevenue:            0,
		SubsidyNetRevenue:     0,
		BalanceByteCount:      0,
		Pro:                   true,
	})
	GrantProCycleInTx(tx, ctx, grant.NetworkId)
	return true, nil
}

// EndAppleFamilyGrantsInTx ends, now, the family grants of the transactions
// still open (their windows, Pro markers and, for a network left with no
// supporter window open, its running cycle grant), and returns the networks
// whose grant ended. Naturally idempotent: only windows that end after now
// are ended.
func EndAppleFamilyGrantsInTx(tx server.PgTx, ctx context.Context, transactionIds []string, now time.Time) []server.Id {
	return EndReconciledEntitlementForTransactionsInTx(tx, ctx, SubscriptionMarketAppleFamily, transactionIds, now)
}
