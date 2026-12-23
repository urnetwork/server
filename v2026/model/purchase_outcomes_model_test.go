package model

// What a purchase keeps of its country (purchase_outcomes_model.go): the
// outcomes it resolves to, read back by the price and mail readers, and the
// replacement of the countries the release before kept. The database tests
// need the test database (server.DefaultTestEnv).

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A country's outcomes are the mail policy's, its tier and its mail
// language; an App Store storefront's alpha-3 alike.
func TestPurchaseOutcomesForCountry(t *testing.T) {
	outcomes, tier := MailOutcomesForCountry("JP")
	japan := PurchaseOutcomesForCountry("JP")
	connect.AssertEqual(t, japan, &PurchaseOutcomes{Outcomes: outcomes, PriceTier: tier, MailLanguage: "ja"})
	connect.AssertEqual(t, PurchaseOutcomesForCountry("jpn"), japan)
	connect.AssertEqual(t, PurchaseOutcomesForCountry(" jp "), japan)
	// a country whose readers the rule leaves to English keeps no language,
	// and one whose language is English keeps it
	connect.AssertEqual(t, PurchaseOutcomesForCountry("CH").MailLanguage, "")
	connect.AssertEqual(t, PurchaseOutcomesForCountry("US").MailLanguage, "en")
	// nor does a value that is no country, as the price signals never
	// counted one
	for _, value := range []string{"", "B1", "ZZZ", "EU"} {
		if outcomes := PurchaseOutcomesForCountry(value); outcomes != nil {
			t.Fatalf("%q, no country, kept %+v", value, outcomes)
		}
	}
}

// The readers read the outcomes a purchase kept, and a purchase the release
// before recorded from its country; the replacement fills the outcomes of
// the latter, keeps the country while the release before may run (within
// two days of the migration) and removes it after, and the readers read the
// same throughout.
func TestPurchaseOutcomesReadAndReplace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}
		keptCountries := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT (SELECT count(*) FROM stripe_customer WHERE billing_country IS NOT NULL) + (SELECT count(*) FROM subscription_renewal WHERE country IS NOT NULL)`,
				).Scan(&count))
			})
			return
		}
		start := server.NowUtc().Add(-60 * 24 * time.Hour).Truncate(time.Second)
		renewal := func(networkId server.Id, market SubscriptionMarket, transactionId string, purchaseToken string, startTime time.Time) *SubscriptionRenewal {
			r := &SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   SubscriptionTypeSupporter,
				StartTime:          startTime,
				EndTime:            startTime.Add(30 * 24 * time.Hour),
				SubscriptionMarket: market,
				TransactionId:      transactionId,
				PurchaseToken:      purchaseToken,
			}
			connect.AssertEqual(t, AddSubscriptionRenewal(ctx, r), nil)
			return r
		}

		// recorded by the purchase paths: the tier and the outcomes, as the
		// store paths record them together
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "purchaseoutcomes", server.NewId())
		connect.AssertEqual(t, CreateStripeCustomerForNetwork(ctx, networkId, "cus_purchaseoutcomes"), nil)
		connect.AssertEqual(t, SetStripeCustomerBillingCountry(ctx, "cus_purchaseoutcomes", "jp"), true)
		renewal(networkId, SubscriptionMarketApple, "apple-purchaseoutcomes", "", start)
		play := renewal(networkId, SubscriptionMarketGoogle, "", "token-purchaseoutcomes", start.Add(24*time.Hour))
		server.Tx(ctx, func(tx server.PgTx) {
			SetSubscriptionRenewalPriceTierByTransactionInTx(tx, ctx, networkId, SubscriptionMarketApple, "apple-purchaseoutcomes", PurchaseOutcomesForCountry("KR").PriceTier)
			SetSubscriptionRenewalCountryByTransactionInTx(tx, ctx, networkId, SubscriptionMarketApple, "apple-purchaseoutcomes", "KOR")
			SetSubscriptionRenewalPriceTierByPurchaseTokenInTx(tx, ctx, networkId, SubscriptionMarketGoogle, "token-purchaseoutcomes", play.EndTime, PurchaseOutcomesForCountry("BR").PriceTier)
			SetSubscriptionRenewalCountryByPurchaseTokenInTx(tx, ctx, networkId, SubscriptionMarketGoogle, "token-purchaseoutcomes", play.EndTime, "BR")
		})
		expect := func(name string) {
			connect.AssertEqual(t, NetworkStripeBillingOutcomes(ctx, networkId), PurchaseOutcomesForCountry("JP"))
			connect.AssertEqual(t, GetStripeCustomerBillingPriceTier(ctx, networkId), PurchaseOutcomesForCountry("JP").PriceTier)
			appStore, play := NetworkStoreOutcomes(ctx, networkId)
			connect.AssertEqual(t, appStore, PurchaseOutcomesForCountry("KR"))
			connect.AssertEqual(t, play, PurchaseOutcomesForCountry("BR"))
		}
		expect("recorded")
		connect.AssertEqual(t, keptCountries(), 0)

		// recorded by the release before: the country, no outcomes
		legacyId := server.NewId()
		Testing_CreateNetwork(ctx, legacyId, "purchaselegacy", server.NewId())
		connect.AssertEqual(t, CreateStripeCustomerForNetwork(ctx, legacyId, "cus_purchaselegacy"), nil)
		exec(`UPDATE stripe_customer SET billing_country = 'DE' WHERE network_id = $1`, legacyId)
		renewal(legacyId, SubscriptionMarketGoogle, "", "token-purchaselegacy", start)
		exec(`UPDATE subscription_renewal SET country = 'MX' WHERE network_id = $1`, legacyId)
		expectLegacy := func(name string) {
			connect.AssertEqual(t, NetworkStripeBillingOutcomes(ctx, legacyId), PurchaseOutcomesForCountry("DE"))
			connect.AssertEqual(t, GetStripeCustomerBillingPriceTier(ctx, legacyId), PurchaseOutcomesForCountry("DE").PriceTier)
			appStore, play := NetworkStoreOutcomes(ctx, legacyId)
			if appStore != nil {
				t.Fatalf("%s: an App Store purchase that was never made: %+v", name, appStore)
			}
			connect.AssertEqual(t, play, PurchaseOutcomesForCountry("MX"))
		}
		expectLegacy("the release before")
		connect.AssertEqual(t, keptCountries(), 2)

		// while the release before may run, the outcomes are filled and the
		// countries kept; a second run has nothing to do
		connect.AssertEqual(t, ReplaceKeptPurchaseCountries(ctx, true), int64(2))
		connect.AssertEqual(t, ReplaceKeptPurchaseCountries(ctx, true), int64(0))
		connect.AssertEqual(t, keptCountries(), 2)
		expect("filled")
		expectLegacy("filled")

		// the nightly run within two days of the migration keeps them, and
		// two days after removes them, as the command does after the deploy
		migratedAt := func(sql string) {
			var updated int64
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE migration_audit SET migration_time = `+sql+` WHERE status = 'success' AND end_version_number = $1`, server.PurchaseOutcomesSchemaVersion()))
				updated = tag.RowsAffected()
			})
			if updated == 0 {
				t.Fatal("the migration has no success row in migration_audit")
			}
		}
		migratedAt(`LOCALTIMESTAMP - interval '47 hours'`)
		connect.AssertEqual(t, ReplaceKeptPurchaseCountriesAfterTheMigration(ctx), int64(0))
		connect.AssertEqual(t, keptCountries(), 2)
		migratedAt(`LOCALTIMESTAMP - interval '49 hours'`)
		connect.AssertEqual(t, ReplaceKeptPurchaseCountriesAfterTheMigration(ctx), int64(2))
		connect.AssertEqual(t, keptCountries(), 0)
		connect.AssertEqual(t, ReplaceKeptPurchaseCountries(ctx, false), int64(0))
		expect("replaced")
		expectLegacy("replaced")
	})
}

// Price tiers of the test's own, a different one for each of its countries and
// none of them the United States' standard tier: an environment with no pro.yml
// prices every country standard.
func usePurchaseOutcomePriceTiers(t testing.TB) {
	t.Helper()
	t.Cleanup(Testing_SetProPriceTiers(
		Testing_ProPriceTier("standard", 10, 100),
		Testing_ProPriceTier("tier-br", 4, 40, "BR"),
		Testing_ProPriceTier("tier-mx", 5, 50, "MX"),
		Testing_ProPriceTier("tier-jp", 6, 60, "JP"),
		Testing_ProPriceTier("tier-in", 2, 20, "IN"),
	))
}

// The latest country wins (owner decision 27, 2026-12-11): a row whose
// outcomes this release recorded and whose country the release before wrote
// after, as an old replica does during the overlap, is read from that
// country, and the replacement recomputes its outcomes from it before it
// removes the country: a card's billing country, and a store row's country,
// whose price tier its purchase stamped from the same value.
func TestPurchaseOutcomesLatestCountryWins(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		usePurchaseOutcomePriceTiers(t)
		ctx := context.Background()
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}
		// the outcomes differ, tier and language included
		us, brazil := PurchaseOutcomesForCountry("US"), PurchaseOutcomesForCountry("BR")
		japan, mexico := PurchaseOutcomesForCountry("JP"), PurchaseOutcomesForCountry("MX")
		if us.PriceTier == brazil.PriceTier || us.MailLanguage == brazil.MailLanguage || japan.PriceTier == mexico.PriceTier || japan.MailLanguage == mexico.MailLanguage {
			t.Fatalf("the countries resolve alike: %+v %+v %+v %+v", us, brazil, japan, mexico)
		}

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "purchaselatest", server.NewId())
		// recorded by this release: the United States on the card, Japan in
		// the App Store
		connect.AssertEqual(t, CreateStripeCustomerForNetwork(ctx, networkId, "cus_purchaselatest"), nil)
		connect.AssertEqual(t, SetStripeCustomerBillingCountry(ctx, "cus_purchaselatest", "us"), true)
		startTime := server.NowUtc().Add(-24 * time.Hour).Truncate(time.Second)
		connect.AssertEqual(t, AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   SubscriptionTypeSupporter,
			StartTime:          startTime,
			EndTime:            startTime.Add(30 * 24 * time.Hour),
			SubscriptionMarket: SubscriptionMarketApple,
			TransactionId:      "apple-purchaselatest",
		}), nil)
		server.Tx(ctx, func(tx server.PgTx) {
			SetSubscriptionRenewalPriceTierByTransactionInTx(tx, ctx, networkId, SubscriptionMarketApple, "apple-purchaselatest", japan.PriceTier)
			SetSubscriptionRenewalCountryByTransactionInTx(tx, ctx, networkId, SubscriptionMarketApple, "apple-purchaselatest", "JPN")
		})
		connect.AssertEqual(t, NetworkStripeBillingOutcomes(ctx, networkId), us)

		// then an old replica records Brazil on the card, and Mexico in the
		// App Store with its tier stamped, as the release before does
		exec(`UPDATE stripe_customer SET billing_country = 'BR' WHERE network_id = $1`, networkId)
		server.Tx(ctx, func(tx server.PgTx) {
			SetSubscriptionRenewalPriceTierByTransactionInTx(tx, ctx, networkId, SubscriptionMarketApple, "apple-purchaselatest", mexico.PriceTier)
		})
		exec(`UPDATE subscription_renewal SET country = 'MX' WHERE network_id = $1 AND transaction_id = 'apple-purchaselatest'`, networkId)

		columns := func() (billingCountry *string, billingTier *string, billingLanguage *string, storeCountry *string, storeTier *string, storeLanguage *string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`
						SELECT
							(SELECT billing_country FROM stripe_customer WHERE network_id = $1),
							(SELECT price_tier FROM stripe_customer WHERE network_id = $1),
							(SELECT mail_language FROM stripe_customer WHERE network_id = $1),
							(SELECT country FROM subscription_renewal WHERE network_id = $1 AND transaction_id = 'apple-purchaselatest'),
							(SELECT price_tier FROM subscription_renewal WHERE network_id = $1 AND transaction_id = 'apple-purchaselatest'),
							(SELECT mail_language FROM subscription_renewal WHERE network_id = $1 AND transaction_id = 'apple-purchaselatest')
					`,
					networkId,
				).Scan(&billingCountry, &billingTier, &billingLanguage, &storeCountry, &storeTier, &storeLanguage))
			})
			return
		}
		expect := func(name string) {
			t.Helper()
			if outcomes := NetworkStripeBillingOutcomes(ctx, networkId); !reflect.DeepEqual(outcomes, brazil) {
				t.Fatalf("%s: the card reads as %+v, want Brazil's %+v", name, outcomes, brazil)
			}
			if tier := GetStripeCustomerBillingPriceTier(ctx, networkId); tier != brazil.PriceTier {
				t.Fatalf("%s: the card's tier is %q, want Brazil's %q", name, tier, brazil.PriceTier)
			}
			if appStore, _ := NetworkStoreOutcomes(ctx, networkId); !reflect.DeepEqual(appStore, mexico) {
				t.Fatalf("%s: the App Store row reads as %+v, want Mexico's %+v", name, appStore, mexico)
			}
			signals := GetNetworkCountrySignals(ctx, networkId, 0)
			if signals.BillingPriceTier != brazil.PriceTier || !reflect.DeepEqual(signals.StorePriceTiers, []string{mexico.PriceTier}) {
				t.Fatalf("%s: the signals are %+v, want Brazil's tier and Mexico's", name, signals)
			}
		}
		expect("read")

		// while the release before may run, the outcomes become the
		// countries' and the countries stay; a second run has nothing to do
		if count := ReplaceKeptPurchaseCountries(ctx, true); count != 2 {
			t.Fatalf("the replacement with the countries kept changed %d rows, want 2", count)
		}
		connect.AssertEqual(t, ReplaceKeptPurchaseCountries(ctx, true), int64(0))
		billingCountry, billingTier, billingLanguage, storeCountry, storeTier, storeLanguage := columns()
		if billingCountry == nil || *billingCountry != "BR" || storeCountry == nil || *storeCountry != "MX" {
			t.Fatalf("the countries kept are %v and %v", billingCountry, storeCountry)
		}
		if billingTier == nil || *billingTier != brazil.PriceTier || billingLanguage == nil || *billingLanguage != brazil.MailLanguage {
			t.Fatalf("the card keeps tier %v and language %v, want Brazil's", billingTier, billingLanguage)
		}
		if storeTier == nil || *storeTier != mexico.PriceTier || storeLanguage == nil || *storeLanguage != mexico.MailLanguage {
			t.Fatalf("the App Store row keeps tier %v and language %v, want Mexico's", storeTier, storeLanguage)
		}
		expect("filled")

		// after: the countries go, and the outcomes are theirs
		if count := ReplaceKeptPurchaseCountries(ctx, false); count != 2 {
			t.Fatalf("the replacement changed %d rows, want 2", count)
		}
		billingCountry, billingTier, billingLanguage, storeCountry, storeTier, storeLanguage = columns()
		if billingCountry != nil || storeCountry != nil {
			t.Fatalf("the countries outlived the replacement: %v and %v", billingCountry, storeCountry)
		}
		if billingTier == nil || *billingTier != brazil.PriceTier || billingLanguage == nil || *billingLanguage != brazil.MailLanguage {
			t.Fatalf("the card keeps tier %v and language %v, want Brazil's", billingTier, billingLanguage)
		}
		if storeTier == nil || *storeTier != mexico.PriceTier || storeLanguage == nil || *storeLanguage != mexico.MailLanguage {
			t.Fatalf("the App Store row keeps tier %v and language %v, want Mexico's", storeTier, storeLanguage)
		}
		expect("replaced")
		connect.AssertEqual(t, ReplaceKeptPurchaseCountries(ctx, false), int64(0))

		// a kept value that is no country leaves the outcomes, and goes
		exec(`UPDATE stripe_customer SET billing_country = 'EU' WHERE network_id = $1`, networkId)
		connect.AssertEqual(t, NetworkStripeBillingOutcomes(ctx, networkId), brazil)
		connect.AssertEqual(t, ReplaceKeptPurchaseCountries(ctx, true), int64(0))
		connect.AssertEqual(t, ReplaceKeptPurchaseCountries(ctx, false), int64(1))
		billingCountry, billingTier, _, _, _, _ = columns()
		if billingCountry != nil || billingTier == nil || *billingTier != brazil.PriceTier {
			t.Fatalf("after a value that is no country the card keeps %v and tier %v", billingCountry, billingTier)
		}
	})
}

// When pro.yml cannot be read the purchase replacement fails, having changed
// nothing, instead of keeping every purchase's tier as the standard tier
// that an absent pro.yml reads as (owner decision 27, 2026-12-11); with
// pro.yml read again it goes on.
func TestReplaceKeptPurchaseCountriesFailsWhenProYmlCannotBeRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		usePurchaseOutcomePriceTiers(t)
		ctx := context.Background()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "purchasenopro", server.NewId())
		connect.AssertEqual(t, CreateStripeCustomerForNetwork(ctx, networkId, "cus_purchasenopro"), nil)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE stripe_customer SET billing_country = 'IN' WHERE network_id = $1`, networkId))
		})
		read := func() (country *string, noMarketing *bool, priceTier *string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT billing_country, no_marketing, price_tier FROM stripe_customer WHERE network_id = $1`,
					networkId,
				).Scan(&country, &noMarketing, &priceTier))
			})
			return
		}

		func() {
			previous, previousSoft := purchasePriceTiersReadable, purchasePriceTiersSoft
			purchasePriceTiersReadable = func() error {
				return fmt.Errorf("pro.yml is not in this environment")
			}
			purchasePriceTiersSoft = false
			defer func() {
				purchasePriceTiersReadable, purchasePriceTiersSoft = previous, previousSoft
			}()
			defer func() {
				if recover() == nil {
					t.Fatal("the replacement went on without pro.yml")
				}
			}()
			ReplaceKeptPurchaseCountries(ctx, false)
		}()
		if country, noMarketing, priceTier := read(); country == nil || *country != "IN" || noMarketing != nil || priceTier != nil {
			t.Fatalf("without pro.yml the card keeps %v, %v, %v", country, noMarketing, priceTier)
		}

		connect.AssertEqual(t, ReplaceKeptPurchaseCountries(ctx, false), int64(1))
		if country, noMarketing, priceTier := read(); country != nil || noMarketing == nil || priceTier == nil || *priceTier != PurchaseOutcomesForCountry("IN").PriceTier || *priceTier == "standard" {
			t.Fatalf("with pro.yml the card keeps %v, %v, %v", country, noMarketing, priceTier)
		}
	})
}
