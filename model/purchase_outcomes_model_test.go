package model

// What a purchase keeps of its country (purchase_outcomes_model.go): the
// outcomes it resolves to, read back by the price and mail readers, and the
// replacement of the countries the release before kept. The database tests
// need the test database (server.DefaultTestEnv).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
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
