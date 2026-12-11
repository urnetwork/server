// SPDX-License-Identifier: MPL-2.0

package model

// What a purchase keeps of its country (owner, 2026-12-10: "Rule outcomes
// only", for purchases on 2026-12-11; server purchase_outcomes_schema.go):
// the outcomes the country resolves to as the purchase is recorded, never the
// country. A Stripe card's billing country (stripe_customer) and the App Store
// storefront or Google Play region a store sold a subscription row in
// (subscription_renewal) each keep:
//
//   - the price tier the country resolves to (pro.yml), a price signal of the
//     purchases the server prices itself (controller/price_tier_signals.go)
//     and the tier a network without a sign-up row is mailed at;
//   - the mail policy's outcomes for it (onboarding.MailOutcomes), which the
//     re-engagement program reads for a network without a sign-up row
//     (controller/reengagement_context.go);
//   - the email locale it resolves to (onboarding.CountryLanguage over every
//     email locale, under onboarding.yml's mail_language), the language a
//     reader whose own languages have no template is written in
//     (controller/mail_context.go); "" when the country resolves to none.
//
// The outcomes are those of the policy, the tiers and the language rule of
// the day the purchase is recorded: a later change to onboarding.yml or
// pro.yml reaches only purchases recorded after it.
//
// The release before kept the country, and while it runs beside this one it
// still writes it, with no outcomes. Such a row is read from its country until
// ReplaceKeptPurchaseCountries fills it and removes the country, so it is
// priced and mailed as before in the meantime.

import (
	"context"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
)

// PurchaseOutcomes are what a purchase keeps of its country.
type PurchaseOutcomes struct {
	// the mail policy's outcomes for the country
	Outcomes *onboarding.MailOutcomes
	// the pro.yml tier the country resolves to
	PriceTier string
	// the email locale the country resolves to, "" for none (English)
	MailLanguage string
}

// PurchaseOutcomesForCountry are the outcomes a purchase in the country keeps,
// under the configured policy, tiers and language rule; nil for a value that
// is no country (IsCountryCode), which the price signals never counted
// either. The country is an alpha-2 code or an App Store storefront's
// alpha-3, in any case.
func PurchaseOutcomesForCountry(country string) *PurchaseOutcomes {
	code := CountryCodeFromStorefront(country)
	if !IsCountryCode(code) {
		return nil
	}
	outcomes, tier := MailOutcomesForCountry(code)
	language, _ := onboarding.CountryLanguage(code, onboarding.EmailLocales, Onboarding().EffectiveMailLanguageSettings())
	return &PurchaseOutcomes{
		Outcomes:     outcomes,
		PriceTier:    tier,
		MailLanguage: language,
	}
}

// The outcomes a purchase row's columns keep: nil unless its three outcome
// columns are set, when the row is read from the country it kept
// (legacyCountry, nil for none), which only the release before writes.
func purchaseOutcomesFromColumns(
	noMarketing *bool,
	noOffer *bool,
	evidenceNeeded *bool,
	priceTier *string,
	mailLanguage *string,
	legacyCountry *string,
) *PurchaseOutcomes {
	if outcomes := mailOutcomesFromColumns(noMarketing, noOffer, evidenceNeeded); outcomes != nil {
		p := &PurchaseOutcomes{Outcomes: outcomes}
		if priceTier != nil {
			p.PriceTier = *priceTier
		}
		if mailLanguage != nil {
			p.MailLanguage = *mailLanguage
		}
		return p
	}
	if legacyCountry != nil {
		return PurchaseOutcomesForCountry(*legacyCountry)
	}
	return nil
}

// The columns' values for kept outcomes: every one NULL for nil.
func purchaseOutcomeColumns(p *PurchaseOutcomes) (noMarketing *bool, noOffer *bool, evidenceNeeded *bool, priceTier *string, mailLanguage *string) {
	if p == nil {
		return
	}
	noMarketing = mailOutcomeNoMarketing(p.Outcomes)
	noOffer = mailOutcomeNoOffer(p.Outcomes)
	evidenceNeeded = mailOutcomeEvidenceNeeded(p.Outcomes)
	priceTier = nullablePriceTier(p.PriceTier)
	language := p.MailLanguage
	mailLanguage = &language
	return
}

// NetworkStripeBillingOutcomes are the outcomes the billing country of the
// network's newest Stripe customer that recorded one resolves to, nil when
// none did.
func NetworkStripeBillingOutcomes(ctx context.Context, networkId server.Id) (outcomes *PurchaseOutcomes) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT no_marketing, no_offer, evidence_needed, price_tier, mail_language, billing_country
				FROM stripe_customer
				WHERE network_id = $1 AND (no_marketing IS NOT NULL OR COALESCE(billing_country, '') <> '')
				ORDER BY create_time DESC
				LIMIT 1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var noMarketing, noOffer, evidenceNeeded *bool
				var priceTier, mailLanguage, country *string
				server.Raise(result.Scan(&noMarketing, &noOffer, &evidenceNeeded, &priceTier, &mailLanguage, &country))
				outcomes = purchaseOutcomesFromColumns(noMarketing, noOffer, evidenceNeeded, priceTier, mailLanguage, country)
			}
		})
	})
	return
}

// The price tier a purchase in the country keeps, "" for a value that is no
// country: the tier a row the release before wrote is read with.
func purchasePriceTierForCountry(country string) string {
	if outcomes := PurchaseOutcomesForCountry(country); outcomes != nil {
		return outcomes.PriceTier
	}
	return ""
}

// GetStripeCustomerBillingPriceTier is the price tier the billing country of
// the network's Stripe card resolved to, "" when none was recorded.
func GetStripeCustomerBillingPriceTier(ctx context.Context, networkId server.Id) string {
	if outcomes := NetworkStripeBillingOutcomes(ctx, networkId); outcomes != nil {
		return outcomes.PriceTier
	}
	return ""
}

// NetworkStoreOutcomes are the outcomes of the countries of the network's
// latest App Store row and latest Google Play row that recorded one, nil for
// a store without one.
func NetworkStoreOutcomes(ctx context.Context, networkId server.Id) (appStore *PurchaseOutcomes, play *PurchaseOutcomes) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT ON (market)
					market, no_marketing, no_offer, evidence_needed, price_tier, mail_language, country
				FROM subscription_renewal
				WHERE network_id = $1 AND market = ANY($2::text[]) AND (no_marketing IS NOT NULL OR country IS NOT NULL)
				ORDER BY market, start_time DESC, end_time DESC
			`,
			networkId,
			[]string{SubscriptionMarketApple, SubscriptionMarketGoogle},
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var market string
				var noMarketing, noOffer, evidenceNeeded *bool
				var priceTier, mailLanguage, country *string
				server.Raise(result.Scan(&market, &noMarketing, &noOffer, &evidenceNeeded, &priceTier, &mailLanguage, &country))
				outcomes := purchaseOutcomesFromColumns(noMarketing, noOffer, evidenceNeeded, priceTier, mailLanguage, country)
				switch market {
				case SubscriptionMarketApple:
					appStore = outcomes
				case SubscriptionMarketGoogle:
					play = outcomes
				}
			}
		})
	})
	return
}

// The most rows one batch of ReplaceKeptPurchaseCountries reads.
const replaceKeptPurchaseCountriesBatchSize = 1000

// ReplaceKeptPurchaseCountriesAfterTheMigration is the nightly replacement:
// it keeps the countries while the release before may still run, which prices
// and mails from them, within server.ReleaseBeforeWindow of the purchase
// outcomes migration, and removes them after. Returns how many rows it
// changed.
func ReplaceKeptPurchaseCountriesAfterTheMigration(ctx context.Context) int64 {
	return ReplaceKeptPurchaseCountries(ctx, server.ReleaseBeforeMayRun(ctx, server.PurchaseOutcomesSchemaVersion()))
}

// ReplaceKeptPurchaseCountries replaces the countries the purchases kept with
// the outcomes they resolve to: a Stripe customer and a subscription row that
// keep a country take its outcomes where they have none, and, unless
// keepCountries, lose the country. keepCountries is for a release before this
// one, which reads the countries (the nightly run while that release may
// still run). Idempotent and resumable: each table is read once in key order,
// in bounded batches, under read committed so the live purchase paths' updates
// interleave; a row with nothing to change is passed over. Returns how many
// rows it changed.
func ReplaceKeptPurchaseCountries(ctx context.Context, keepCountries bool) (replacedCount int64) {
	replacedCount += replaceKeptStripeBillingCountries(ctx, keepCountries)
	replacedCount += replaceKeptStoreCountries(ctx, keepCountries)
	if 0 < replacedCount {
		glog.Infof("[mail]replaced the kept countries of %d purchases\n", replacedCount)
	}
	return
}

// The Stripe customers, keyed by stripe_customer_id.
func replaceKeptStripeBillingCountries(ctx context.Context, keepCountries bool) (replacedCount int64) {
	lastCustomerId := ""
	for {
		type keptRow struct {
			customerId  string
			country     string
			noMarketing *bool
		}
		rows := []keptRow{}
		changedCount := 0
		server.Tx(ctx, func(tx server.PgTx) {
			// the tx is retried on transient errors; do not carry rows from a
			// rolled-back attempt
			rows = rows[:0]
			changedCount = 0
			result, err := tx.Query(
				ctx,
				`
					SELECT stripe_customer_id, billing_country, no_marketing
					FROM stripe_customer
					WHERE stripe_customer_id > $1 AND billing_country IS NOT NULL
					ORDER BY stripe_customer_id
					LIMIT $2
					FOR UPDATE
				`,
				lastCustomerId,
				replaceKeptPurchaseCountriesBatchSize,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row keptRow
					server.Raise(result.Scan(&row.customerId, &row.country, &row.noMarketing))
					rows = append(rows, row)
				}
			})
			server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
				for _, row := range rows {
					var fill *PurchaseOutcomes
					if row.noMarketing == nil {
						fill = PurchaseOutcomesForCountry(row.country)
					}
					if fill == nil && keepCountries {
						continue
					}
					noMarketing, noOffer, evidenceNeeded, priceTier, mailLanguage := purchaseOutcomeColumns(fill)
					batch.Queue(
						`
							UPDATE stripe_customer
							SET
								no_marketing = COALESCE(no_marketing, $2),
								no_offer = COALESCE(no_offer, $3),
								evidence_needed = COALESCE(evidence_needed, $4),
								price_tier = COALESCE(price_tier, $5),
								mail_language = COALESCE(mail_language, $6),
								billing_country = CASE WHEN $7::bool THEN billing_country ELSE NULL END
							WHERE stripe_customer_id = $1
						`,
						row.customerId,
						noMarketing,
						noOffer,
						evidenceNeeded,
						priceTier,
						mailLanguage,
						keepCountries,
					)
					changedCount += 1
				}
			})
		}, server.TxReadCommitted)
		if len(rows) == 0 {
			return
		}
		replacedCount += int64(changedCount)
		lastCustomerId = rows[len(rows)-1].customerId
	}
}

// The subscription rows, keyed by their primary key (network_id,
// subscription_type, end_time, start_time, market).
func replaceKeptStoreCountries(ctx context.Context, keepCountries bool) (replacedCount int64) {
	type keptRow struct {
		networkId        server.Id
		subscriptionType string
		endTime          time.Time
		startTime        time.Time
		market           string
		country          string
		noMarketing      *bool
	}
	var last *keptRow
	for {
		rows := []keptRow{}
		changedCount := 0
		server.Tx(ctx, func(tx server.PgTx) {
			rows = rows[:0]
			changedCount = 0
			var result server.PgResult
			var err error
			if last == nil {
				result, err = tx.Query(
					ctx,
					`
						SELECT network_id, subscription_type, end_time, start_time, market, country, no_marketing
						FROM subscription_renewal
						WHERE country IS NOT NULL
						ORDER BY network_id, subscription_type, end_time, start_time, market
						LIMIT $1
						FOR UPDATE
					`,
					replaceKeptPurchaseCountriesBatchSize,
				)
			} else {
				result, err = tx.Query(
					ctx,
					`
						SELECT network_id, subscription_type, end_time, start_time, market, country, no_marketing
						FROM subscription_renewal
						WHERE
							(network_id, subscription_type, end_time, start_time, market) > ($1, $2, $3, $4, $5) AND
							country IS NOT NULL
						ORDER BY network_id, subscription_type, end_time, start_time, market
						LIMIT $6
						FOR UPDATE
					`,
					last.networkId,
					last.subscriptionType,
					last.endTime,
					last.startTime,
					last.market,
					replaceKeptPurchaseCountriesBatchSize,
				)
			}
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row keptRow
					server.Raise(result.Scan(
						&row.networkId,
						&row.subscriptionType,
						&row.endTime,
						&row.startTime,
						&row.market,
						&row.country,
						&row.noMarketing,
					))
					rows = append(rows, row)
				}
			})
			server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
				for _, row := range rows {
					var fill *PurchaseOutcomes
					if row.noMarketing == nil {
						fill = PurchaseOutcomesForCountry(row.country)
					}
					if fill == nil && keepCountries {
						continue
					}
					noMarketing, noOffer, evidenceNeeded, priceTier, mailLanguage := purchaseOutcomeColumns(fill)
					batch.Queue(
						`
							UPDATE subscription_renewal
							SET
								no_marketing = COALESCE(no_marketing, $6),
								no_offer = COALESCE(no_offer, $7),
								evidence_needed = COALESCE(evidence_needed, $8),
								price_tier = COALESCE(price_tier, $9),
								mail_language = COALESCE(mail_language, $10),
								country = CASE WHEN $11::bool THEN country ELSE NULL END
							WHERE
								network_id = $1 AND
								subscription_type = $2 AND
								end_time = $3 AND
								start_time = $4 AND
								market = $5
						`,
						row.networkId,
						row.subscriptionType,
						row.endTime,
						row.startTime,
						row.market,
						noMarketing,
						noOffer,
						evidenceNeeded,
						priceTier,
						mailLanguage,
						keepCountries,
					)
					changedCount += 1
				}
			})
		}, server.TxReadCommitted)
		if len(rows) == 0 {
			return
		}
		replacedCount += int64(changedCount)
		lastRow := rows[len(rows)-1]
		last = &lastRow
	}
}
