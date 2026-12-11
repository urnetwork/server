package model

// The signals the server holds about a network, which a purchase's price tier
// is decided from with the request's own address
// (controller/price_tier_signals.go). The plan response every app polls reads
// them too, so they are one statement.

import (
	"context"
	"slices"

	"github.com/urnetwork/server"
)

// NetworkCountrySignals are a network's countries by where the server got
// them, each upper-case alpha-2 as stored, "" or empty for none, and the price
// tiers its sign-up and its devices' connections qualified for.
type NetworkCountrySignals struct {
	// the price tier the address the account signed up from qualified for
	// (network_onboarding.price_tier), never its country (owner, 2026-12-10:
	// "Rule outcomes only"); "" when its country was unknown. A row the
	// release before wrote has its tier read from the country it kept.
	SignupPriceTier string
	// the Stripe customer's billing country (stripe_customer.billing_country,
	// as GetStripeCustomerBillingCountry)
	Billing string
	// the countries of the network's latest App Store row and latest Google
	// Play row that carry one (as NetworkStoreCountries)
	Stores []string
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
		Stores:               []string{},
		ConnectionPriceTiers: []string{},
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					(SELECT price_tier FROM network_onboarding WHERE network_id = $1),
					(SELECT country FROM network_onboarding WHERE network_id = $1),
					(SELECT billing_country FROM stripe_customer WHERE network_id = $1),
					ARRAY(
						SELECT DISTINCT ON (market) country::text
						FROM subscription_renewal
						WHERE network_id = $1 AND market = ANY($2::text[]) AND country IS NOT NULL
						ORDER BY market, start_time DESC, end_time DESC
					),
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
				var billing *string
				var stores []string
				var priceTiers []string
				server.Raise(result.Scan(&signupPriceTier, &signupLegacyCountry, &billing, &stores, &priceTiers))
				if signupPriceTier != nil {
					signals.SignupPriceTier = *signupPriceTier
				} else if signupLegacyCountry != nil {
					_, signals.SignupPriceTier = MailOutcomesForCountry(*signupLegacyCountry)
				}
				if billing != nil {
					signals.Billing = NormalizeCountryCode(*billing)
				}
				for _, country := range stores {
					if code := CountryCodeFromStorefront(country); code != "" {
						signals.Stores = append(signals.Stores, code)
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
