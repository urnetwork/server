package model

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A subscription row a store sold keeps what the store's country resolves to,
// never the country (owner, 2026-12-10: "Rule outcomes only";
// purchase_outcomes_model.go): the country is the App Store storefront (ISO
// alpha-3 in the signed transaction) or the Google Play region code, and the
// row keeps the mail policy's outcomes for it and its mail language beside the
// price tier the store purchase paths record from the same value
// (controller/onboarding_store_controller.go), which is filled here too where
// no path recorded one. Rows credited before the
// release before kept the country have none: the stores' signed payloads were
// not kept, so only their APIs know those countries. The re-engagement
// program reads the outcomes for a network that has no onboarding row
// (mmm/reengagement/PLAN.md "Server" 10), and the mail chain the language.

// SetSubscriptionRenewalCountryByTransactionInTx records what the store
// country resolves to on the renewal row of a store transaction. Returns the
// rows stamped.
func SetSubscriptionRenewalCountryByTransactionInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	transactionId string,
	country string,
) int64 {
	outcomes := PurchaseOutcomesForCountry(country)
	if transactionId == "" || outcomes == nil {
		return 0
	}
	noMarketing, noOffer, evidenceNeeded, priceTier, mailLanguage := purchaseOutcomeColumns(outcomes)
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE subscription_renewal
			SET
				no_marketing = $4,
				no_offer = $5,
				evidence_needed = $6,
				price_tier = COALESCE(price_tier, $7),
				mail_language = $8,
				country = NULL
			WHERE network_id = $1 AND market = $2 AND transaction_id = $3
		`,
		networkId,
		market,
		transactionId,
		noMarketing,
		noOffer,
		evidenceNeeded,
		priceTier,
		mailLanguage,
	))
	return tag.RowsAffected()
}

// SetSubscriptionRenewalCountryByPurchaseTokenInTx records what the store
// country resolves to on the renewal row of a Play purchase token ending at
// endTime.
func SetSubscriptionRenewalCountryByPurchaseTokenInTx(
	tx server.PgTx,
	ctx context.Context,
	networkId server.Id,
	market SubscriptionMarket,
	purchaseToken string,
	endTime time.Time,
	country string,
) int64 {
	outcomes := PurchaseOutcomesForCountry(country)
	if purchaseToken == "" || outcomes == nil {
		return 0
	}
	noMarketing, noOffer, evidenceNeeded, priceTier, mailLanguage := purchaseOutcomeColumns(outcomes)
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE subscription_renewal
			SET
				no_marketing = $5,
				no_offer = $6,
				evidence_needed = $7,
				price_tier = COALESCE(price_tier, $8),
				mail_language = $9,
				country = NULL
			WHERE network_id = $1 AND market = $2 AND purchase_token = $3 AND end_time = $4
		`,
		networkId,
		market,
		purchaseToken,
		endTime,
		noMarketing,
		noOffer,
		evidenceNeeded,
		priceTier,
		mailLanguage,
	))
	return tag.RowsAffected()
}
