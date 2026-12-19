package model

// GetNetworkCountrySignals against the database: the price tiers a network's
// sign-up, its Stripe card's billing country and its store rows kept (never a
// country), and the price tiers the latest connections of its newest active
// devices qualified for, each once, in one read. Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

func TestGetNetworkCountrySignals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "countrysignals", server.NewId())
		otherNetworkId := server.NewId()
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}

		connect.AssertEqual(t, GetNetworkCountrySignals(ctx, networkId, 32), &NetworkCountrySignals{
			StorePriceTiers:      []string{},
			ConnectionPriceTiers: []string{},
		})
		tierOf := func(country string) string {
			_, tier := MailOutcomesForCountry(country)
			return tier
		}

		indiaOutcomes, indiaTier := MailOutcomesForCountry("IN")
		connect.AssertEqual(t, CreateNetworkOnboarding(ctx, &NetworkOnboarding{
			NetworkId: networkId,
			CreatedAt: server.NowUtc(),
			Outcomes:  indiaOutcomes,
			PriceTier: indiaTier,
		}), true)
		connect.AssertEqual(t, CreateStripeCustomerForNetwork(ctx, networkId, "cus_countrysignals"), nil)
		connect.AssertEqual(t, SetStripeCustomerBillingCountry(ctx, "cus_countrysignals", "br"), true)

		// the latest store row of each store that recorded a country
		start := server.NowUtc().Add(-90 * 24 * time.Hour).Truncate(time.Second)
		storeRow := func(market SubscriptionMarket, transactionId string, startTime time.Time, country string) {
			connect.AssertEqual(t, AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   SubscriptionTypeSupporter,
				StartTime:          startTime,
				EndTime:            startTime.Add(30 * 24 * time.Hour),
				SubscriptionMarket: market,
				TransactionId:      transactionId,
			}), nil)
			server.Tx(ctx, func(tx server.PgTx) {
				SetSubscriptionRenewalCountryByTransactionInTx(tx, ctx, networkId, market, transactionId, country)
			})
		}
		storeRow(SubscriptionMarketApple, "apple-1", start, "DEU")
		storeRow(SubscriptionMarketGoogle, "play-1", start, "MX")
		storeRow(SubscriptionMarketGoogle, "play-2", start.Add(30*24*time.Hour), "PH")

		// A device whose latest connection resolved to priceTier, as a
		// connect leaves its row; nil is a device without a tier. Ids are
		// minted in order, so the last device made is the newest.
		device := func(networkId server.Id, priceTier *string) server.Id {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
			exec(`UPDATE network_client SET price_tier = $2 WHERE client_id = $1`, clientId, priceTier)
			return clientId
		}
		tier := func(name string) *string {
			return &name
		}
		device(networkId, tier("standard"))
		device(networkId, tier("regional"))
		// a device not connected since the tier was kept, or whose latest
		// address had no country, is no signal
		device(networkId, nil)
		device(otherNetworkId, tier("other"))
		// a client a device provisions connects from our servers, and an
		// inactive client is no device of the network any more
		provisioned := device(networkId, tier("provisioned"))
		parent := device(networkId, tier("regional"))
		exec(`UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`, provisioned, parent)
		inactive := device(networkId, tier("inactive"))
		exec(`UPDATE network_client SET active = false WHERE client_id = $1`, inactive)

		connect.AssertEqual(t, GetNetworkCountrySignals(ctx, networkId, 32), &NetworkCountrySignals{
			SignupPriceTier:      indiaTier,
			BillingPriceTier:     tierOf("BR"),
			StorePriceTiers:      []string{tierOf("DE"), tierOf("PH")},
			ConnectionPriceTiers: []string{"regional", "standard"},
		})
		// the newest devices only: the parent and the device without a tier
		connect.AssertEqual(t, GetNetworkCountrySignals(ctx, networkId, 2).ConnectionPriceTiers, []string{"regional"})
		connect.AssertEqual(t, GetNetworkCountrySignals(ctx, networkId, 0).ConnectionPriceTiers, []string{})
		connect.AssertEqual(t, GetNetworkCountrySignals(ctx, networkId, -1).ConnectionPriceTiers, []string{})
		connect.AssertEqual(t, GetNetworkCountrySignals(ctx, otherNetworkId, 32), &NetworkCountrySignals{
			StorePriceTiers:      []string{},
			ConnectionPriceTiers: []string{"other"},
		})

		// a device's next connect overwrites its tier: only its latest counts
		exec(`UPDATE network_client SET price_tier = 'standard' WHERE client_id = $1`, parent)
		connect.AssertEqual(t, GetNetworkCountrySignals(ctx, networkId, 2).ConnectionPriceTiers, []string{"standard"})

		// a sign-up row the release before wrote keeps the country and no
		// tier: its signal is the tier of the country, until the country is
		// replaced
		legacyNetworkId := server.NewId()
		exec(`INSERT INTO network_onboarding (network_id, created_at, email, country) VALUES ($1, $2, true, 'IN')`, legacyNetworkId, server.NowUtc())
		connect.AssertEqual(t, GetNetworkCountrySignals(ctx, legacyNetworkId, 32).SignupPriceTier, indiaTier)

		// purchases the release before recorded keep the country and no
		// outcomes: their signals are the tiers of the countries, until the
		// countries are replaced
		exec(`UPDATE stripe_customer SET billing_country = 'MX', no_marketing = NULL, no_offer = NULL, evidence_needed = NULL, price_tier = NULL, mail_language = NULL WHERE network_id = $1`, networkId)
		exec(`UPDATE subscription_renewal SET country = 'JP', no_marketing = NULL, no_offer = NULL, evidence_needed = NULL, price_tier = NULL, mail_language = NULL WHERE network_id = $1 AND transaction_id = 'play-2'`, networkId)
		legacySignals := GetNetworkCountrySignals(ctx, networkId, 32)
		connect.AssertEqual(t, legacySignals.BillingPriceTier, tierOf("MX"))
		connect.AssertEqual(t, legacySignals.StorePriceTiers, []string{tierOf("DE"), tierOf("JP")})
	})
}
