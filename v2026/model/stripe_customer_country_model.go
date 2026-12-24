package model

import (
	"context"

	"github.com/urnetwork/server/v2026"
)

// A Stripe customer keeps what its card's billing country resolves to (the
// card's billing details or the customer address), never the country (owner,
// 2026-12-10: "Rule outcomes only"; purchase_outcomes_model.go): the price
// tier, so the plan response resolves the tier with one cheap read instead of
// a Stripe API call per request, the mail policy's outcomes and the mail
// language. The Stripe webhooks keep them current.

// SetStripeCustomerBillingCountry records what the billing country resolves
// to for a Stripe customer id known to the network table, and removes a
// country the release before kept. Returns true when a row was updated.
func SetStripeCustomerBillingCountry(ctx context.Context, stripeCustomerId string, countryCode string) (updated bool) {
	outcomes := PurchaseOutcomesForCountry(NormalizeCountryCode(countryCode))
	if stripeCustomerId == "" || outcomes == nil {
		return false
	}
	noMarketing, noOffer, evidenceNeeded, priceTier, mailLanguage := purchaseOutcomeColumns(outcomes)
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE stripe_customer
				SET
					no_marketing = $2,
					no_offer = $3,
					evidence_needed = $4,
					price_tier = $5,
					mail_language = $6,
					billing_country = NULL
				WHERE stripe_customer_id = $1
			`,
			stripeCustomerId,
			noMarketing,
			noOffer,
			evidenceNeeded,
			priceTier,
			mailLanguage,
		))
		updated = tag.RowsAffected() == 1
	}, server.TxReadCommitted)
	return
}

// GetStripeCustomerNetworkId maps a Stripe customer id back to its network (the
// webhooks arrive with only the customer id).
func GetStripeCustomerNetworkId(ctx context.Context, stripeCustomerId string) (networkId *server.Id) {
	if stripeCustomerId == "" {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id
				FROM stripe_customer
				WHERE stripe_customer_id = $1
			`,
			stripeCustomerId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var id server.Id
				server.Raise(result.Scan(&id))
				networkId = &id
			}
		})
	})
	return
}

// GetStripeCustomerIdForNetwork is GetStripeCustomer without a session.
func GetStripeCustomerIdForNetwork(ctx context.Context, networkId server.Id) (stripeCustomerId string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT stripe_customer_id
				FROM stripe_customer
				WHERE network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&stripeCustomerId))
			}
		})
	})
	return
}
