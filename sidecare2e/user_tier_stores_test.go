//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The stores' side of the compute plans (INTEGRATION.md, TIER-7 and TIER-8).
// The App Store and Play list the release's subscriptions by storefront, a
// person buys on the store's own sheet, and the app's SDK reports the purchase
// through the API's stock verify routes.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tierStoresProGroup   = "urnetwork_pro"
	tierStoresProMonthly = "supporter_monthly_26"
	tierStoresProYearly  = "supporter_yearly_26"

	// 10 GB, by owner decision 1341
	tierStoresStorageByteCount = 10_000_000_000
)

// One compute plan as every store and Stripe sells it (§48.5).
type tierStoresPlan struct {
	tier      string
	name      string
	productId string
	cents     int64
	credits   int64
	// The mail enclave's month on the seeded cpu-1 and the plan's credits.
	grantNanoUsd int64
	// The storefronts' matching price points, in milliunits of their currency.
	prices map[string]int64
}

// What each plan costs in the stores.
func tierStoresPlans() []tierStoresPlan {
	return []tierStoresPlan{
		{tier: "mini", name: "Compute Mini", productId: "compute.mini.monthly", cents: 1499, credits: 5,
			grantNanoUsd: 9_380_000_000, prices: map[string]int64{"USA": 14_990, "DEU": 14_990, "JPN": 2_300_000}},
		{tier: "pro", name: "Compute Pro", productId: "compute.pro.monthly", cents: 2999, credits: 15,
			grantNanoUsd: 19_380_000_000, prices: map[string]int64{"USA": 29_990, "DEU": 29_990, "JPN": 4_500_000}},
		{tier: "ultra", name: "Compute Ultra", productId: "compute.ultra.monthly", cents: 9999, credits: 70,
			grantNanoUsd: 74_380_000_000, prices: map[string]int64{"USA": 99_990, "DEU": 99_990, "JPN": 15_000_000}},
	}
}

// The release's subscriptions: URnetwork Pro by the month and the year, then
// each compute product the server's settings sell, at the id, the level of
// Pro's group and the American price they give it. Only the price points of the
// other storefronts are the stores' own.
func tierStoresRelease(world *tierDesk) []*computetest.FakeStoreProduct {
	t := world.t
	t.Helper()
	products := []*computetest.FakeStoreProduct{
		{ProductId: tierStoresProMonthly, SubscriptionGroupId: tierStoresProGroup, PeriodMonths: 1,
			Prices: map[string]int64{"USA": 4_990, "DEU": 4_990, "JPN": 800_000}},
		{ProductId: tierStoresProYearly, SubscriptionGroupId: tierStoresProGroup, PeriodMonths: 12,
			Prices: map[string]int64{"USA": 39_990, "DEU": 39_990, "JPN": 6_000_000}},
	}
	plans := tierStoresPlans()
	for _, sold := range sidecar.ComputeStoreProducts(computeledger.ComputeTierProductSettings(world.settings)) {
		index := slices.IndexFunc(plans, func(plan tierStoresPlan) bool { return plan.tier == sold.Tier.String() })
		if index < 0 || !sold.Monthly || !sold.IncludesPro {
			t.Fatalf("the release sells %+v, which is no plan of the price list", sold)
		}
		prices := maps.Clone(plans[index].prices)
		prices["USA"] = sold.PriceNanoUsd / (computeLedgerCredit / 1000)
		products = append(products, &computetest.FakeStoreProduct{
			ProductId: sold.ProductId, SubscriptionGroupId: tierStoresProGroup, GroupLevel: sold.GroupLevel, PeriodMonths: 1, Prices: prices,
		})
	}
	return products
}

// The two app stores on the processor's clock.
type tierStores struct {
	world    *tierDesk
	settings *computetest.FakeStoresSettings
	markets  *computetest.FakeStores
}

// Opens both stores listing products. A store with no list sells whatever a
// purchase names, which is how a product the release never listed is sold.
func openTierStores(world *tierDesk, label string, products []*computetest.FakeStoreProduct) *tierStores {
	t := world.t
	t.Helper()
	settings := computetest.DefaultFakeStoresSettings()
	settings.AppStore.Products, settings.Play.Products = products, products
	markets, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{
		Settings: settings, Seed: t.Name() + "-" + label, Clock: world.stripeClock, SignatureClock: sidecar.RealClock{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		requests := append(markets.AppStore.NotBuiltRequests(), markets.Play.NotBuiltRequests()...)
		markets.Close()
		if len(requests) != 0 {
			t.Errorf("store calls missing from FakeStores: %v", requests)
		}
	})
	return &tierStores{world: world, settings: settings, markets: markets}
}

// Points the API's stock store clients at these stores until the answered
// function runs: the App Store's trust anchor and Server API key, and Play's
// publisher API and push identity.
func (self *tierStores) install(productIds ...string) func() {
	t := self.world.t
	t.Helper()
	apple, play := self.markets.AppStore, self.markets.Play
	app, android := self.settings.AppStore, self.settings.Play
	key, err := apple.ApiKeyPem()
	if err != nil {
		t.Fatal(err)
	}
	appleYaml, err := yaml.Marshal(map[string]any{
		"app_store_server_api_key_id": apple.ApiKeyId(), "issuer_id": apple.IssuerId(), "private_key": string(key),
		"app_store_notifications": map[string]any{
			"bundle_id": app.BundleId, "app_apple_id": app.AppAppleId, "product_ids": productIds, "environments": []string{app.Environment},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	restores := []func(){
		server.Vault.PushSimpleResource("apple.yml", appleYaml),
		server.Vault.PushSimpleResource("google.yml", fmt.Appendf(nil,
			"webhook:\n  publisher_email: %q\n  audience: %q\n", android.PublisherEmail, android.Audience)),
		handlers.Testing_InstallAppleComputeVerifierAt(self.world.stripeClock.Now, apple.RootCertificate(), app.BundleId, app.AppAppleId, app.Environment, productIds...),
		controller.Testing_UseAppleServerApi(t, apple.Url()),
		controller.Testing_UseComputePlayFixture(t, play.Url(), play.TokenInfoUrl(), android.PackageName, play.AccessToken()),
	}
	apple.Notifications().SetEndpoint(self.world.apiOrigin()+"/apple/notification", self.world.apiClient())
	play.Notifications().SetEndpoint(self.world.apiOrigin()+"/pay/play", self.world.apiClient())
	return func() {
		for _, restore := range slices.Backward(restores) {
			restore()
		}
	}
}

// Delivers the store's last notification of kind twice, as a store that
// retries does.
func (self *tierStores) notify(ctx context.Context, notices *computetest.FakeStoreNotifications, kind string) {
	t := self.world.t
	t.Helper()
	notice := notices.Last(kind)
	if notice == nil {
		t.Fatalf("the store sent no %s", kind)
	}
	for range 2 {
		if status, err := notices.Deliver(ctx, notice.Id); err != nil || status != http.StatusOK {
			t.Fatalf("deliver %s: HTTP %d, %v", kind, status, err)
		}
	}
}

// What the SDK tells the app about a reported purchase.
type tierStoresReport struct {
	Market   string `json:"market"`
	Status   string `json:"status"`
	Terminal bool   `json:"terminal"`
	Finalize string `json:"finalize"`
}

// A person's app on the network's own API session, as a store build holds it.
type tierStoresApp struct {
	stores  *tierStores
	network *WorldNetwork
	compute *sdk.SidecarCompute
}

// Reports one purchase through the app's SDK and answers what it was told.
func (self *tierStoresApp) report(ctx context.Context, market string, proof any) (*tierStoresReport, error) {
	t := self.stores.world.t
	t.Helper()
	encoded, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	api := self.stores.world.space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(session.NewByJwt(self.network.NetworkId, self.network.OwnerUserId, self.network.Name, false, false).Testing_Sign())
	defer api.SetByJwt(previous)
	word, err := self.compute.StorePurchase(api, market, string(encoded))
	if err != nil {
		return nil, err
	}
	return tierDeskDecode[tierStoresReport](t, "the purchase's report", word, nil), nil
}

// Reports a purchase as the app does once Apple has answered.
func (self *tierStoresApp) reportApple(ctx context.Context, transaction *computetest.FakeAppleTransaction) (*tierStoresReport, error) {
	signed, err := self.stores.markets.AppStore.SignedTransaction(transaction.TransactionId)
	if err != nil {
		return nil, err
	}
	return self.report(ctx, "app_store", &controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
}

// Reports a purchase as the app does once Google has answered.
func (self *tierStoresApp) reportPlay(ctx context.Context, productId string, purchaseToken string) (*tierStoresReport, error) {
	return self.report(ctx, "google_play", &controller.VerifyPlayPurchaseArgs{
		PackageName: self.stores.settings.Play.PackageName, ProductId: productId, PurchaseToken: purchaseToken,
	})
}

// Requires a report's credit, then that the same proof again credits nothing.
func (self *tierStoresApp) requireCredited(ctx context.Context, label string, finalize string, report func() (*tierStoresReport, error)) {
	t := self.stores.world.t
	t.Helper()
	for _, status := range []string{controller.VerifyPurchaseStatusCredited, controller.VerifyPurchaseStatusAlreadyCredited} {
		answer, err := report()
		if err != nil || answer.Status != status || !answer.Terminal || answer.Finalize != finalize {
			t.Fatalf("%s: %+v, %v, want %s", label, answer, err, status)
		}
	}
}

// Every credit lot of the network since the case began, oldest first.
func (self *tierDesk) lots(ctx context.Context, device *sidecart3.T3Device, since time.Time) []*sidecar.ComputeLotRow {
	t := self.t
	t.Helper()
	lots := []*sidecar.ComputeLotRow{}
	now := self.clock.Now().UTC()
	for month := time.Date(since.UTC().Year(), since.UTC().Month(), 1, 0, 0, 0, 0, time.UTC); !now.Before(month); month = month.AddDate(0, 1, 0) {
		statement, err := self.client(device).Statement(ctx, month.Format("2006-01"))
		if err != nil {
			t.Fatalf("the statement of %s: %v", month.Format("2006-01"), err)
		}
		lots = append(lots, statement.Lots...)
	}
	slices.SortStableFunc(lots, func(a, b *sidecar.ComputeLotRow) int { return a.CreateTime.Compare(b.CreateTime) })
	return lots
}

// What an upgrade that keeps the month adds, on Stripe and in Play: the two
// plans' difference for the part of the month it is charged for.
func tierStoresRest(grant int64, oldGrant int64, period time.Duration, unused time.Duration) int64 {
	rest := new(big.Int).Mul(big.NewInt(grant-oldGrant), big.NewInt(int64(unused)))
	return rest.Quo(rest, big.NewInt(int64(period))).Int64()
}

// What an upgrade that begins a new month adds, in the App Store: the new
// plan's grant less the old one's for the part of its month still unused.
func tierStoresUpgrade(grant int64, oldGrant int64, period time.Duration, unused time.Duration) int64 {
	back := new(big.Int).Mul(big.NewInt(oldGrant), big.NewInt(int64(unused)))
	return grant - back.Quo(back, big.NewInt(int64(period))).Int64()
}

// A Stripe subscription as its dashboard shows it.
type tierStripePlan struct {
	Status   string            `json:"status"`
	Customer string            `json:"customer"`
	Metadata map[string]string `json:"metadata"`
	Items    struct {
		Data []struct {
			CurrentPeriodStart int64 `json:"current_period_start"`
			CurrentPeriodEnd   int64 `json:"current_period_end"`
			Price              struct {
				Product    string `json:"product"`
				Currency   string `json:"currency"`
				UnitAmount int64  `json:"unit_amount"`
				Recurring  struct {
					Interval      string `json:"interval"`
					IntervalCount int64  `json:"interval_count"`
				} `json:"recurring"`
			} `json:"price"`
		} `json:"data"`
	} `json:"items"`
}

// The subscription as Stripe has it.
func (self *tierDesk) stripePlan(subscriptionId string) *tierStripePlan {
	t := self.t
	t.Helper()
	encoded, err := json.Marshal(self.stripe.Subscription(subscriptionId))
	if err != nil {
		t.Fatal(err)
	}
	plan := &tierStripePlan{}
	if err := json.Unmarshal(encoded, plan); err != nil || len(plan.Items.Data) != 1 {
		t.Fatalf("Stripe holds no single-item subscription %s: %s, %v", subscriptionId, encoded, err)
	}
	return plan
}

// The subscription the processor's last invoice of it was paid for.
func (self *tierDesk) lastPaidSubscription() string {
	t := self.t
	t.Helper()
	event := self.stripe.Events().Last("invoice.paid")
	if event == nil {
		t.Fatal("the processor paid no invoice")
	}
	var body struct {
		Data struct {
			Object struct {
				Parent struct {
					SubscriptionDetails struct {
						Subscription string `json:"subscription"`
					} `json:"subscription_details"`
				} `json:"parent"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(event.Body, &body); err != nil || body.Data.Object.Parent.SubscriptionDetails.Subscription == "" {
		t.Fatalf("the processor's paid invoice names no subscription: %s, %v", event.Body, err)
	}
	return body.Data.Object.Parent.SubscriptionDetails.Subscription
}

// What pro.yml sells Pro and a Team for, and the storage that a paid plan and each seat include, as decided (owner
// decisions 922 and 1341), until the returned function runs. The test's stack has no pro.yml, and the sheet's prices are
// those that a checkout charges.
func tierStoresSellPlans() func() {
	restorePro := model.Testing_SetProPriceTiers(model.Testing_ProPriceTier(model.PriceTierStandard, 5, 40))
	restoreTeam := model.Testing_SetTeamPrices(model.Testing_TeamPrices{
		BaseUsd: 10, BaseYearUsd: 80, SeatUsd: 10, SeatYearUsd: 80, IncludedSeats: 3, TransferTibUsd: 3,
		SeatQuotas: []string{"storage"}, StorageByteCount: tierStoresStorageByteCount,
	})
	return func() {
		restoreTeam()
		restorePro()
	}
}

// The six plans every surface answers, in the plan sheet's order (§48.4). Pro keeps its storage on its own devices.
func tierStoresSheet() []*sidecar.ComputePlan {
	sheet := []*sidecar.ComputePlan{
		{Plan: "community", Name: "Community"},
		{Plan: "network_pro", Name: "Pro", MonthNanoUsd: 5 * computeLedgerCredit, YearNanoUsd: 40 * computeLedgerCredit},
	}
	for _, plan := range tierStoresPlans() {
		sheet = append(sheet, &sidecar.ComputePlan{
			Plan: plan.tier, Name: plan.name, MonthNanoUsd: plan.cents * computeLedgerCredit / 100, Tier: plan.tier,
			ComputeCredits: plan.credits, GrantNanoUsd: plan.grantNanoUsd, AppStoreProductId: plan.productId, PlayProductId: plan.productId,
			StorageByteCount: tierStoresStorageByteCount,
		})
	}
	return append(sheet, &sidecar.ComputePlan{
		Plan: "team", Name: "Team", MonthNanoUsd: 10 * computeLedgerCredit, YearNanoUsd: 80 * computeLedgerCredit, IncludedSeats: 3,
		SeatMonthNanoUsd: 10 * computeLedgerCredit, SeatYearNanoUsd: 80 * computeLedgerCredit, TransferTibNanoUsd: 3 * computeLedgerCredit,
		StorageByteCount: tierStoresStorageByteCount,
	})
}

// Holds the plans to the sheet the stores sell by.
func requireTierStoresSheet(t testing.TB, label string, plans []*sidecar.ComputePlan) {
	t.Helper()
	if want := tierStoresSheet(); !reflect.DeepEqual(plans, want) {
		got, _ := json.Marshal(plans)
		wanted, _ := json.Marshal(want)
		t.Fatalf("%s shows %s, want %s", label, got, wanted)
	}
}

// TIER-7. The App Store, Play and Stripe sell Compute Mini, Compute Pro and
// Compute Ultra by the month at one price, above Pro in its group. Each buyer
// climbs the whole group in a different storefront and is granted the same.
func TestE2eUserTier7(t *testing.T) {
	runTierDesk(t, "TIER-7", nil, func(ctx context.Context, world *tierDesk) {
		t := world.t
		began := world.clock.Now()
		plans := tierStoresPlans()
		release := tierStoresRelease(world)
		if len(release) != 2+len(plans) {
			t.Fatalf("the release sells %d compute products, want %d", len(release)-2, len(plans))
		}
		stores := openTierStores(world, "release", release)
		sold := []string{tierStoresProMonthly, tierStoresProYearly}
		for _, plan := range plans {
			sold = append(sold, plan.productId)
		}
		defer stores.install(sold...)()
		defer tierStoresSellPlans()()
		world.publishCatalog(ctx, 1)

		// Sam's iPhone is in Germany, Ivo's phone in Japan and Dana pays on the web.
		open := func(name string, configure func(string, *sidecar.SidecarSettings)) *WorldNetwork {
			network := world.addNetwork(ctx, name, 1, configure)
			computeledger.RegisterComputeSpendableService("tier-7-"+name, computeLedgerStripeBuyer{networkId: sidecar.Id(network.NetworkId)})
			return network
		}
		dana, sam, ivo := open("dana", world.configureStripeBuyer), open("sam", nil), open("ivo", nil)
		phone := openUserSdkPhone(ctx, t, world.space, sam.NetworkId, sam.OwnerUserId)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, sam.Owner(), phone.app)
		world.awaitApiProjection(ctx, sam.Owner())
		laptop, tablet := world.openLaptop(ctx, dana.Owner()), world.openLaptop(ctx, ivo.Owner())
		note := world.closing.tierNote(ctx, t, dana)
		// From here a plan is only what a store sold.
		world.leaveFixturePlan(ctx, dana, sam, ivo)

		readSheet := func(label string, read func() (string, error)) *sidecar.ComputeTiers {
			t.Helper()
			word, err := read()
			sheet := tierDeskDecode[sidecar.ComputeTiers](t, label, word, err)
			requireTierStoresSheet(t, label, sheet.Plans)
			return sheet
		}
		// Every surface shows the same six plans, whoever asks and from where.
		readSurfaces := func() {
			t.Helper()
			for label, read := range map[string]func() (string, error){
				"Sam's phone": phone.app.Compute().Tiers, "Ivo's tablet": tablet.compute.Tiers, "Dana's laptop": laptop.compute.Tiers,
				"ur compute plan":       func() (string, error) { return laptop.ur(ctx, "compute", "plan", "--json") },
				"the public price list": func() (string, error) { return world.publicTiers(ctx) },
			} {
				readSheet(label, read)
			}
		}
		readSurfaces()
		text, err := laptop.ur(ctx, "compute", "plan")
		if err != nil {
			t.Fatal(err)
		}
		prices := []string{}
		for _, plan := range plans {
			price := fmt.Sprintf("$%d.%02d a month", plan.cents/100, plan.cents%100)
			prices = append(prices, plan.name, price)
			if row := tierStoresRow(text, plan.name); !strings.Contains(row, price) || strings.Contains(row, "a year") {
				t.Fatalf("ur compute plan prints %q for %s, want %s alone", row, plan.name, price)
			}
		}

		world.showed("laptop", "ur compute plan", text, prices...)

		// What each sheet asks its store for is what the plan rows name: three
		// ids in both stores, none of them Pro's or Team's.
		sheet := readSheet("Sam's phone", phone.app.Compute().Tiers)
		appIds, playIds := []string{}, []string{}
		for _, plan := range sheet.Plans {
			if plan.AppStoreProductId != "" || plan.PlayProductId != "" {
				appIds, playIds = append(appIds, plan.AppStoreProductId), append(playIds, plan.PlayProductId)
			}
		}
		for _, storefront := range []string{"USA", "DEU", "JPN"} {
			for store, offers := range map[string]func(string, ...string) ([]*computetest.FakeStoreOffer, error){
				"the App Store": stores.markets.AppStore.Offers, "Play": stores.markets.Play.Offers,
			} {
				ids := appIds
				if store == "Play" {
					ids = playIds
				}
				listed, err := offers(storefront, ids...)
				if err != nil || len(listed) != len(plans) {
					t.Fatalf("%s in %s sells %d of the sheet's plans, %v", store, storefront, len(listed), err)
				}
				for index, offer := range listed {
					plan := plans[index]
					if offer.ProductId != plan.productId || offer.PeriodMonths != 1 || offer.GroupLevel != index+1 || offer.Price != plan.prices[storefront] {
						t.Fatalf("%s in %s sells %+v, want %s at %d a month", store, storefront, offer, plan.name, plan.prices[storefront])
					}
				}
			}
		}
		// The client's packs agree: the stores sell the plans alone, and Stripe
		// the plans and one-time credits.
		for _, market := range []sidecar.ComputeMarket{sidecar.ComputeMarketAppStore, sidecar.ComputeMarketGooglePlay, sidecar.ComputeMarketStripe} {
			packs, err := world.client(sam.Owner()).Packs(market)
			if err != nil {
				t.Fatal(err)
			}
			monthly := []string{}
			for _, pack := range packs {
				if pack.Monthly {
					index := len(monthly)
					if len(plans) <= index || pack.ProductId != plans[index].productId || pack.PriceNanoUsd != plans[index].cents*computeLedgerCredit/100 || !pack.IncludesPro {
						t.Fatalf("%s sells %+v, want the plans %+v", market, pack, plans)
					}
					monthly = append(monthly, pack.Tier.String())
				} else if market != sidecar.ComputeMarketStripe || pack.ProductId != "" {
					t.Fatalf("%s sells credits as a product: %+v", market, pack)
				}
			}
			if !slices.Equal(monthly, []string{"mini", "pro", "ultra"}) {
				t.Fatalf("%s sells the plans %v", market, monthly)
			}
		}

		requirePeriod := func(label string, read func() (string, error), tier string, state string, market string) {
			t.Helper()
			if period := readSheet(label, read).Period; period == nil || period.Tier != tier || period.State != state || period.Market != market {
				t.Fatalf("%s shows the period %+v, want %s, %s by %s", label, period, tier, state, market)
			}
		}
		// Each step of a climb buys the next plan after a minute of the last.
		const step = time.Minute
		wantLots := map[*WorldNetwork][]int64{}

		// Sam subscribes to Pro in the App Store, then climbs its group.
		apple := stores.markets.AppStore
		samApp := &tierStoresApp{stores: stores, network: sam, compute: phone.app.Compute()}
		transaction, err := apple.Subscribe(&computetest.FakeApplePurchase{
			ProductId: tierStoresProMonthly, SubscriptionGroupId: tierStoresProGroup, Payer: "sam-app-store",
			AppAccountToken: sam.NetworkId.String(), Storefront: "DEU",
		})
		if err != nil {
			t.Fatal(err)
		}
		chain := transaction.OriginalTransactionId
		samApp.requireCredited(ctx, "Pro in the App Store", sdk.SidecarComputeFinalizeFinish, func() (*tierStoresReport, error) {
			return samApp.reportApple(ctx, transaction)
		})
		if lots := world.lots(ctx, sam.Owner(), began); len(lots) != 0 {
			t.Fatalf("a Pro subscription granted credits: %+v", lots)
		}
		if sheet := readSheet("Sam's phone", phone.app.Compute().Tiers); sheet.NetworkPlan != "network_pro" || sheet.Period != nil {
			t.Fatalf("Sam's plan after buying Pro: %q, %+v", sheet.NetworkPlan, sheet.Period)
		}
		previous := transaction
		for index, plan := range plans {
			world.advance(step)
			if transaction, err = apple.Upgrade(chain, plan.productId, 0); err != nil {
				t.Fatalf("the App Store refused the move up to %s: %v", plan.name, err)
			}
			if transaction.Price != plan.prices["DEU"] || transaction.ExpiresDate != transaction.PurchaseDate.AddDate(0, 1, 0) {
				t.Fatalf("%s billed %+v", plan.name, transaction)
			}
			samApp.requireCredited(ctx, plan.name+" in the App Store", sdk.SidecarComputeFinalizeFinish, func() (*tierStoresReport, error) {
				return samApp.reportApple(ctx, transaction)
			})
			stores.notify(ctx, apple.Notifications(), "DID_CHANGE_RENEWAL_PREF/UPGRADE")
			grant := plan.grantNanoUsd
			if 0 < index {
				grant = tierStoresUpgrade(grant, plans[index-1].grantNanoUsd, previous.ExpiresDate.Sub(previous.PurchaseDate), previous.ExpiresDate.Sub(transaction.PurchaseDate))
			}
			wantLots[sam] = append(wantLots[sam], grant)
			previous = transaction
			requirePeriod("Sam's phone", phone.app.Compute().Tiers, plan.tier, "active", "app_store")
		}
		// Down the group there is no immediate change, and nothing to credit.
		if _, err := apple.Upgrade(chain, plans[0].productId, 0); !errors.Is(err, computetest.ErrFakeStoreState) {
			t.Fatalf("Compute Mini is an upgrade from Compute Ultra: %v", err)
		}
		if err := apple.Downgrade(chain, plans[0].productId); err != nil {
			t.Fatal(err)
		}
		stores.notify(ctx, apple.Notifications(), "DID_CHANGE_RENEWAL_PREF/DOWNGRADE")
		requirePeriod("Sam's phone", phone.app.Compute().Tiers, "ultra", "active", "app_store")

		// Ivo climbs the same three in Play, in the app's mode between two tiers: the billing date stays, and he is
		// charged and credited the difference up to it.
		play := stores.markets.Play
		ivoApp := &tierStoresApp{stores: stores, network: ivo, compute: tablet.compute}
		purchaseToken, bought := "", time.Time{}
		for index, plan := range plans {
			world.advance(step)
			purchase := &computetest.FakePlayPurchase{
				ProductId: plan.productId, BasePlanId: "monthly", ObfuscatedAccountId: ivo.NetworkId.String(), Storefront: "JPN",
			}
			if index == 0 {
				purchaseToken, err = play.Subscribe(purchase)
			} else {
				purchase.KeepsBillingDate = true
				purchaseToken, err = play.Replace(purchaseToken, purchase)
			}
			if err != nil {
				t.Fatalf("Play refused %s: %v", plan.name, err)
			}
			ivoApp.requireCredited(ctx, plan.name+" in Play", sdk.SidecarComputeFinalizeAcknowledge, func() (*tierStoresReport, error) {
				return ivoApp.reportPlay(ctx, plan.productId, purchaseToken)
			})
			stores.notify(ctx, play.Notifications(), fmt.Sprintf("subscriptionNotification.%d", computetest.FakePlaySubscriptionPurchased))
			grant, now := plan.grantNanoUsd, world.stripeClock.Now()
			if index == 0 {
				bought = now
			} else {
				end := bought.AddDate(0, 1, 0)
				grant = tierStoresRest(grant, plans[index-1].grantNanoUsd, end.Sub(end.AddDate(0, -1, 0)), end.Sub(now))
			}
			wantLots[ivo] = append(wantLots[ivo], grant)
			requirePeriod("Ivo's tablet", tablet.compute.Tiers, plan.tier, "active", "google_play")
		}

		// Dana takes Compute Mini on Stripe's page, then moves the same one
		// subscription up in place, a plan a day: a new account's card pays at
		// most $100 of them in one.
		subscriptionId := ""
		for index, plan := range plans {
			world.nextDay()
			if index == 0 && world.qualification.chaos {
				// The processor's answer to the first checkout is lost. Dana tries
				// again, and it is still one subscription and one grant.
				world.dropStripeCall(ctx, "POST /v1/checkout/sessions", func() error {
					readSheet("Dana's laptop", laptop.compute.Tiers)
					_, err := laptop.compute.Subscribe(plan.tier)
					return err
				})
			}
			readSheet("Dana's laptop", laptop.compute.Tiers)
			checkoutUrl, err := laptop.compute.Subscribe(plan.tier)
			if err != nil {
				t.Fatalf("subscribe to %s on Stripe: %v", plan.name, err)
			}
			grant := plan.grantNanoUsd
			if index == 0 {
				world.payPlan(ctx, checkoutUrl, "dana-card")
				subscriptionId = world.lastPaidSubscription()
			} else {
				if checkoutUrl != "" {
					t.Fatalf("a move up opened a second checkout: %s", checkoutUrl)
				}
				deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.paid")
			}
			row := world.stripePlan(subscriptionId)
			item := row.Items.Data[0]
			if row.Status != "active" || item.Price.UnitAmount != plan.cents || item.Price.Currency != "usd" ||
				item.Price.Recurring.Interval != "month" || item.Price.Recurring.IntervalCount != 1 || row.Metadata["compute_tier"] != plan.tier {
				t.Fatalf("Stripe bills %s as %+v", plan.name, row)
			}
			if 0 < index {
				changedMs, err := strconv.ParseInt(row.Metadata["compute_tier_change_ms"], 10, 64)
				if err != nil {
					t.Fatalf("the move to %s records no time: %v", plan.name, err)
				}
				// Stripe keeps the month and charges the difference for the rest of it, and that is what is credited
				start, end := time.Unix(item.CurrentPeriodStart, 0), time.Unix(item.CurrentPeriodEnd, 0)
				grant = tierStoresRest(grant, plans[index-1].grantNanoUsd, end.Sub(start), end.Sub(time.UnixMilli(changedMs)))
			}
			wantLots[dana] = append(wantLots[dana], grant)
			requirePeriod("Dana's laptop", laptop.compute.Tiers, plan.tier, "active", "stripe")
		}
		if sessions := world.stripe.RequestCount("POST /v1/checkout/sessions"); sessions != 1 {
			t.Fatalf("three plans took %d checkouts, want one subscription", sessions)
		}

		// One price and one grant, whatever the storefront or the market.
		requireLots := func(network *WorldNetwork, market sidecar.ComputeMarket) {
			t.Helper()
			lots, sum := world.lots(ctx, network.Owner(), began), int64(0)
			if len(lots) != len(wantLots[network]) {
				t.Fatalf("%s's statement lists %d grants, want %d", network.Name, len(lots), len(wantLots[network]))
			}
			for index, lot := range lots {
				if lot.Kind != sidecar.ComputeLotKindSubscription || lot.Market != market || lot.AmountNanoUsd != wantLots[network][index] {
					t.Fatalf("%s's grant %d is %+v, want %d by %s", network.Name, index, lot, wantLots[network][index], market)
				}
				sum += lot.AmountNanoUsd
			}
			balance, err := world.client(network.Owner()).Balance(ctx)
			if err != nil || balance.BalanceNanoUsd != sum {
				t.Fatalf("%s's balance: %+v, %v, want %d", network.Name, balance, err, sum)
			}
		}
		requireLots(sam, sidecar.ComputeMarketAppStore)
		requireLots(ivo, sidecar.ComputeMarketGooglePlay)
		requireLots(dana, sidecar.ComputeMarketStripe)
		readSurfaces()

		// A yearly plan and a pack of credits, were a store ever to sell one, are
		// no compute product: the API credits neither and grants no Pro.
		lena := open("lena", nil)
		world.leaveFixturePlan(ctx, lena)
		desk := world.openLaptop(ctx, lena.Owner())
		rogue := openTierStores(world, "rogue", nil)
		func() {
			defer rogue.install("compute.mini.yearly", "compute.credits_10")()
			lenaApp := &tierStoresApp{stores: rogue, network: lena, compute: desk.compute}
			yearly, err := rogue.markets.AppStore.Subscribe(&computetest.FakeApplePurchase{
				ProductId: "compute.mini.yearly", SubscriptionGroupId: tierStoresProGroup, Payer: "lena-app-store", AppAccountToken: lena.NetworkId.String(), Price: 149_900,
			})
			if err != nil {
				t.Fatal(err)
			}
			pack, err := rogue.markets.AppStore.BuyConsumable(&computetest.FakeApplePurchase{
				ProductId: "compute.credits_10", Payer: "lena-app-store", AppAccountToken: lena.NetworkId.String(), Price: 9_990,
			})
			if err != nil {
				t.Fatal(err)
			}
			token, err := rogue.markets.Play.Subscribe(&computetest.FakePlayPurchase{
				ProductId: "compute.mini.yearly", BasePlanId: "yearly", ObfuscatedAccountId: lena.NetworkId.String(),
			})
			if err != nil {
				t.Fatal(err)
			}
			for label, report := range map[string]func() (*tierStoresReport, error){
				"a yearly plan in the App Store": func() (*tierStoresReport, error) { return lenaApp.reportApple(ctx, yearly) },
				"credits in the App Store":       func() (*tierStoresReport, error) { return lenaApp.reportApple(ctx, pack) },
				"a yearly plan in Play":          func() (*tierStoresReport, error) { return lenaApp.reportPlay(ctx, "compute.mini.yearly", token) },
			} {
				if answer, err := report(); err != nil || answer.Status != controller.VerifyPurchaseStatusInvalid {
					t.Fatalf("%s: %+v, %v", label, answer, err)
				}
			}
		}()
		if lots := world.lots(ctx, lena.Owner(), began); len(lots) != 0 {
			t.Fatalf("products no release lists granted %+v", lots)
		}
		if sheet := readSheet("Lena's laptop", desk.compute.Tiers); sheet.NetworkPlan != "community" || sheet.Period != nil {
			t.Fatalf("products no release lists gave Lena %q, %+v", sheet.NetworkPlan, sheet.Period)
		}
		checkUserPayPrivacy(t, world.World, nil)
		world.closing.expect(tierSoloNetwork(dana, note), tierDeskPhoneBuyer(sam, phone), tierDeskBuyer(ivo), tierDeskBuyer(lena))
	})
}

// The line of ur's plan table that starts with a plan's name.
func tierStoresRow(text string, name string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, "* "), name) {
			return line
		}
	}
	return ""
}

// The price list as ur.io's visitors read it, with no session.
func (self *tierDesk) publicTiers(ctx context.Context) (string, error) {
	status, body, err := self.t3.Api().Call(ctx, http.MethodGet, "/compute/tiers", "", nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("the public price list answered HTTP %d", status)
	}
	return string(body), nil
}

// Loses one call to the processor on its way, requires that the person's step
// fails for it, and counts the fault.
func (self *tierDesk) dropStripeCall(ctx context.Context, route string, step func() error) {
	t := self.t
	t.Helper()
	lost := errors.New("the processor's connection dropped")
	dropped := 0
	refuse := func(request *http.Request) error {
		if request.Method+" "+request.URL.Path == route {
			dropped++
			return lost
		}
		return nil
	}
	self.route.beforeForward.Store(&refuse)
	err := step()
	self.route.beforeForward.Store(nil)
	if err == nil || dropped == 0 {
		t.Fatalf("%d lost calls of %s ended as %v", dropped, route, err)
	}
	self.qualification.faults++
}
