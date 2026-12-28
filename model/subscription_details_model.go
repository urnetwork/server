package model

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// ActiveSubscriptionRenewal is one subscription_renewal row, with the store
// handles a caller needs to ask that store about it: the Play purchase token,
// the Stripe invoice id / App Store original transaction id / Solana payment
// reference in transaction_id. GetActiveSubscriptionRenewals returns the rows
// billing the network right now (start_time <= now < end_time);
// GetLastSubscriptionRenewal returns a store's last row whatever its window.
type ActiveSubscriptionRenewal struct {
	Market        SubscriptionMarket
	StartTime     time.Time
	EndTime       time.Time
	PurchaseToken string
	TransactionId string
	// the end that says which of two card plans goes on: the later one's
	// (renewalPlanEndSql)
	PlanEndTime time.Time
}

// renewalPlanEndSql is the end of a subscription_renewal row when two plans of a
// store are compared: the one whose window ends last was bought last, and goes on.
// The window of a failed renewal that was paid only after another plan was waits
// behind that plan's days (controller.stripeCreditInvoicePaidInTx), and the other
// plan goes on all the same, so while it waits it counts to its start. One that was
// refunded while it waited ended before its start, and counts to its end. Once the
// late window runs it is the last one again, until the other plan's next charge.
func renewalPlanEndSql(now string) string {
	return `CASE WHEN ` + now + ` < start_time AND start_time < end_time AND EXISTS (
		SELECT 1 FROM stripe_invoice_payment_failure failure WHERE failure.invoice_id = subscription_renewal.transaction_id
	) THEN start_time ELSE end_time END`
}

// GetActiveSubscriptionRenewals returns every renewal row currently billing the
// network for subscriptionType, newest window first within each market.
//
// GetActiveSubscriptionRenewalMarkets collapses the same rows to the set of
// markets; this keeps the rows, so a caller can show WHEN each store's window
// ends and name the store object to look up or cancel. Market is nullable (it
// predates the column) and older rows also wrote the empty string, so both are
// normalized to "".
func GetActiveSubscriptionRenewals(
	ctx context.Context,
	networkId server.Id,
	subscriptionType SubscriptionType,
) []*ActiveSubscriptionRenewal {
	now := server.NowUtc()
	return slices.DeleteFunc(GetOpenSubscriptionRenewals(ctx, networkId, subscriptionType, now), func(renewal *ActiveSubscriptionRenewal) bool {
		return now.Before(renewal.StartTime)
	})
}

// GetOpenSubscriptionRenewals is GetActiveSubscriptionRenewals with the windows
// that wait for their start.
func GetOpenSubscriptionRenewals(
	ctx context.Context,
	networkId server.Id,
	subscriptionType SubscriptionType,
	now time.Time,
) []*ActiveSubscriptionRenewal {
	renewals := []*ActiveSubscriptionRenewal{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				COALESCE(market, '') AS market,
				start_time,
				end_time,
				COALESCE(purchase_token, ''),
				COALESCE(transaction_id, ''),
				`+renewalPlanEndSql("$3")+` AS plan_end_time
			FROM subscription_renewal
			WHERE
				network_id = $1
				AND subscription_type = $2
				AND $3 < end_time
			ORDER BY market, end_time DESC, start_time DESC
			`,
			networkId,
			subscriptionType,
			now,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				renewal := &ActiveSubscriptionRenewal{}
				server.Raise(result.Scan(
					&renewal.Market,
					&renewal.StartTime,
					&renewal.EndTime,
					&renewal.PurchaseToken,
					&renewal.TransactionId,
					&renewal.PlanEndTime,
				))
				renewals = append(renewals, renewal)
			}
		})
	})
	return renewals
}

// The network's renewal row for subscriptionType in market that ends last
// (renewalPlanEndSql), whether or not its window still covers now, or nil when the
// market never billed the network.
//
// A store can go on charging after the last window it was paid for: a Stripe
// renewal whose payment fails stays past_due and is retried for days or weeks
// after that window and its grace have ended. No row covers now then, so
// GetActiveSubscriptionRenewals has nothing for that store, and this row's
// handles (the Stripe invoice id in transaction_id) are what is left to ask
// the store about the subscription. The row is a handle, not evidence: only
// the store's answer says the subscription still bills.
func GetLastSubscriptionRenewal(
	ctx context.Context,
	networkId server.Id,
	subscriptionType SubscriptionType,
	market SubscriptionMarket,
) *ActiveSubscriptionRenewal {
	return getLastSubscriptionRenewal(ctx, networkId, subscriptionType, market, nil)
}

// GetLastEndedSubscriptionRenewal is GetLastSubscriptionRenewal of the rows whose
// window is over at now.
func GetLastEndedSubscriptionRenewal(
	ctx context.Context,
	networkId server.Id,
	subscriptionType SubscriptionType,
	market SubscriptionMarket,
	now time.Time,
) *ActiveSubscriptionRenewal {
	return getLastSubscriptionRenewal(ctx, networkId, subscriptionType, market, &now)
}

func getLastSubscriptionRenewal(
	ctx context.Context,
	networkId server.Id,
	subscriptionType SubscriptionType,
	market SubscriptionMarket,
	endedBy *time.Time,
) *ActiveSubscriptionRenewal {
	var renewal *ActiveSubscriptionRenewal
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				market,
				start_time,
				end_time,
				COALESCE(purchase_token, ''),
				COALESCE(transaction_id, ''),
				`+renewalPlanEndSql("$5")+` AS plan_end_time
			FROM subscription_renewal
			WHERE
				network_id = $1
				AND subscription_type = $2
				AND market = $3
				AND ($4::timestamp IS NULL OR end_time <= $4)
			ORDER BY plan_end_time DESC, end_time, start_time DESC
			LIMIT 1
			`,
			networkId,
			subscriptionType,
			market,
			endedBy,
			server.NowUtc(),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				renewal = &ActiveSubscriptionRenewal{}
				server.Raise(result.Scan(
					&renewal.Market,
					&renewal.StartTime,
					&renewal.EndTime,
					&renewal.PurchaseToken,
					&renewal.TransactionId,
					&renewal.PlanEndTime,
				))
			}
		})
	})
	return renewal
}

// The network's newest renewal of any market and of a paid tier's type, supporter or team, ended or not: the row whose
// market says why the paid tier ended (controller.ReadNetworkFallEndReason; storage-grace-pass, D-QUOTA-18). nil with
// none.
func GetNetworkFallSubscriptionRenewal(ctx context.Context, networkId server.Id) *ActiveSubscriptionRenewal {
	return networkFallSubscriptionRenewal(ctx, networkId, "")
}

// The same but for the Pro that came with a compute plan, whose rows say nothing of why it ended.
func GetNetworkOwnFallSubscriptionRenewal(ctx context.Context, networkId server.Id) *ActiveSubscriptionRenewal {
	return networkFallSubscriptionRenewal(ctx, networkId, SubscriptionMarketComputeTier)
}

func networkFallSubscriptionRenewal(ctx context.Context, networkId server.Id, exceptMarket string) *ActiveSubscriptionRenewal {
	var renewal *ActiveSubscriptionRenewal
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				COALESCE(market, ''),
				start_time,
				end_time,
				COALESCE(purchase_token, ''),
				COALESCE(transaction_id, '')
			FROM subscription_renewal
			WHERE
				network_id = $1
				AND subscription_type IN ($2, $3)
				AND ($4 = '' OR COALESCE(market, '') <> $4)
			ORDER BY end_time DESC, start_time DESC
			LIMIT 1
			`,
			networkId,
			SubscriptionTypeSupporter,
			SubscriptionTypeTeam,
			exceptMarket,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				renewal = &ActiveSubscriptionRenewal{}
				server.Raise(result.Scan(
					&renewal.Market,
					&renewal.StartTime,
					&renewal.EndTime,
					&renewal.PurchaseToken,
					&renewal.TransactionId,
				))
			}
		})
	})
	return renewal
}

// GetGoingOnTransactionInTx is the transaction id of the network's window of `market`,
// beside the one of besideTransactionId, whose plan goes on (renewalPlanEndSql), ""
// for none.
func GetGoingOnTransactionInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	subscriptionType SubscriptionType,
	market SubscriptionMarket,
	besideTransactionId string,
	now time.Time,
) (transactionId string) {
	result, err := tx.Query(
		ctx,
		`
			SELECT transaction_id
			FROM subscription_renewal
			WHERE
				network_id = $1
				AND subscription_type = $2
				AND market = $3
				AND start_time < end_time
				AND COALESCE(transaction_id, '') NOT IN ('', $4)
			ORDER BY `+renewalPlanEndSql("$5")+` DESC, end_time, start_time DESC
			LIMIT 1
		`,
		networkId,
		subscriptionType,
		market,
		besideTransactionId,
		now,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&transactionId))
		}
	})
	return
}
