package model

// The signals the server holds about a network, which a purchase's price tier
// is decided from with the request's own address
// (controller/price_tier_signals.go). The plan response every app polls reads
// them too, so they are one statement.

import (
	"context"
	"slices"

	"github.com/urnetwork/server/v2026"
)

// NetworkCountrySignals are the price tiers a network's countries resolved to,
// by where the server got them, never a country: "" or empty for none.
type NetworkCountrySignals struct {
	// the price tier the address the account signed up from qualified for
	// (network_onboarding.price_tier), never its country (owner, 2026-12-10:
	// "Rule outcomes only"); "" when its country was unknown. A row the
	// release before wrote has its tier read from the country it kept.
	SignupPriceTier string
	// the price tier the billing country of the Stripe customer's card
	// resolved to, which the customer kept in place of the country
	// (stripe_customer.price_tier, as GetStripeCustomerBillingPriceTier;
	// owner, 2026-12-10: "Rule outcomes only"); "" when none was recorded. A
	// row that still keeps a country, which only the release before writes,
	// has its tier read from that country, the later of the two (owner
	// decision 27, 2026-12-11).
	BillingPriceTier string
	// the price tiers the countries of the network's latest App Store row and
	// latest Google Play row that recorded one resolved to, which the rows kept
	// in place of the countries (subscription_renewal.price_tier, as
	// NetworkStoreOutcomes); a row whose tier is unknown is no signal. A row
	// that still keeps a country, which only the release before writes, has
	// its tier read from that country, the later of the two.
	StorePriceTiers []string
	// the price tiers the latest connections of the network's newest active
	// devices qualified for, distinct and sorted: each device's row keeps the
	// name of the tier its latest connection's address resolved to as it
	// connected (network_client.price_tier, ConnectionPriceTier), overwritten
	// by each connect, never the country. A device without one (one that has
	// not connected since the tier was kept, or whose latest address had no
	// country) is no signal. A device is a top-level client: a client a device
	// provisions (source_client_id, such as a hosted proxy) connects from our
	// servers rather than from the device, and is not read
	ConnectionPriceTiers []string
}

// GetNetworkCountrySignals reads the network's signals in one statement, of
// indexed reads: at most maxDeviceCount devices are read, newest first;
// non-positive reads none.
func GetNetworkCountrySignals(ctx context.Context, networkId server.Id, maxDeviceCount int) *NetworkCountrySignals {
	signals := &NetworkCountrySignals{
		StorePriceTiers:      []string{},
		ConnectionPriceTiers: []string{},
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				WITH store AS (
					SELECT DISTINCT ON (market)
						market,
						no_marketing IS NOT NULL AS kept,
						price_tier,
						country
					FROM subscription_renewal
					WHERE network_id = $1 AND market = ANY($2::text[]) AND (no_marketing IS NOT NULL OR country IS NOT NULL)
					ORDER BY market, start_time DESC, end_time DESC
				), billing AS (
					SELECT
						no_marketing IS NOT NULL AS kept,
						price_tier,
						billing_country
					FROM stripe_customer
					WHERE network_id = $1 AND (no_marketing IS NOT NULL OR COALESCE(billing_country, '') <> '')
					ORDER BY create_time DESC
					LIMIT 1
				)
				SELECT
					(SELECT price_tier FROM network_onboarding WHERE network_id = $1),
					(SELECT country FROM network_onboarding WHERE network_id = $1),
					(SELECT CASE WHEN kept THEN price_tier END FROM billing),
					(SELECT billing_country FROM billing),
					ARRAY(SELECT CASE WHEN kept THEN COALESCE(price_tier, '') ELSE '' END::text FROM store ORDER BY market),
					ARRAY(SELECT COALESCE(country, '')::text FROM store ORDER BY market),
					ARRAY(
						SELECT DISTINCT device.price_tier::text
						FROM (
							SELECT price_tier
							FROM network_client
							WHERE
								network_id = $1 AND
								active = true AND
								source_client_id IS NULL
							ORDER BY client_id DESC
							LIMIT $3
						) device
						WHERE device.price_tier IS NOT NULL
					)
			`,
			networkId,
			[]string{SubscriptionMarketApple, SubscriptionMarketGoogle},
			max(0, maxDeviceCount),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var signupPriceTier *string
				var signupLegacyCountry *string
				var billingPriceTier *string
				var billingLegacyCountry *string
				var storePriceTiers []string
				var storeLegacyCountries []string
				var priceTiers []string
				server.Raise(result.Scan(
					&signupPriceTier,
					&signupLegacyCountry,
					&billingPriceTier,
					&billingLegacyCountry,
					&storePriceTiers,
					&storeLegacyCountries,
					&priceTiers,
				))
				if signupPriceTier != nil {
					signals.SignupPriceTier = *signupPriceTier
				} else if signupLegacyCountry != nil {
					_, signals.SignupPriceTier = MailOutcomesForCountry(*signupLegacyCountry)
				}
				signals.BillingPriceTier = purchasePriceTierFromColumns(billingPriceTier, billingLegacyCountry)
				for index, priceTier := range storePriceTiers {
					var legacyCountry *string
					if index < len(storeLegacyCountries) {
						legacyCountry = &storeLegacyCountries[index]
					}
					priceTier = purchasePriceTierFromColumns(&priceTier, legacyCountry)
					if priceTier != "" {
						signals.StorePriceTiers = append(signals.StorePriceTiers, priceTier)
					}
				}
				for _, priceTier := range priceTiers {
					if priceTier != "" && !slices.Contains(signals.ConnectionPriceTiers, priceTier) {
						signals.ConnectionPriceTiers = append(signals.ConnectionPriceTiers, priceTier)
					}
				}
			}
		})
	})
	slices.Sort(signals.ConnectionPriceTiers)
	return signals
}
