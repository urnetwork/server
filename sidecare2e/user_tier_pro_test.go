//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Pro inside every compute plan (INTEGRATION.md, TIER-8). A plan replaces a
// yearly Pro on Stripe, brings Pro to a Community network, runs beside a Pro
// term a coin paid for, and changes nothing in a Team. The Pro grants follow
// one chain of monthly cycles (server/PRO-GRANT-CYCLE.md).
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	tierProDataByteCount = 10 * 1024 * 1024 * 1024 * 1024
	tierProYearCents     = 4000
)

// Buys network a year of Pro by card in Pro's own checkout at start, and
// delivers its paid invoice. Answers the customer and the subscription.
func (self *tierDesk) buyProYear(ctx context.Context, network *WorldNetwork, card string, start time.Time) (string, string) {
	t := self.t
	t.Helper()
	target := url.URL{Scheme: self.route.fake.Scheme, Host: self.route.fake.Host, Path: "/v1/customers"}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(url.Values{}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+self.stripe.ApiKey())
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := self.route.local.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var customer struct {
		Id string `json:"id"`
	}
	if err := json.NewDecoder(response.Body).Decode(&customer); err != nil || customer.Id == "" {
		t.Fatalf("make the processor's customer: HTTP %d, %v", response.StatusCode, err)
	}
	subscriptionId, _, err := self.stripe.AddYearlySubscription(customer.Id, "prod_pro_yearly", tierProYearCents, map[string]string{
		"network_id": network.NetworkId.String(), "pro_payer_member_id": network.OwnerUserId.String(),
	}, &computetest.FakeStripeCard{Label: card}, start)
	if err != nil {
		t.Fatal(err)
	}
	deliverComputeStripeEvent(t, ctx, self.stripe, "invoice.paid")
	return customer.Id, subscriptionId
}

// Moves network's Pro rows earlier by age, exactly, and drops what the tier's
// cache holds of them. The server reads Pro on the wall clock, which a test
// cannot move, so the rows move instead.
func (self *tierDesk) ageProRows(ctx context.Context, networkId server.Id, age time.Duration) {
	server.Tx(ctx, func(tx server.PgTx) {
		interval := fmt.Sprintf("%d microseconds", age.Microseconds())
		for _, statement := range []string{
			`UPDATE subscription_renewal SET start_time = start_time - $2::interval, end_time = end_time - $2::interval, paid_end_time = paid_end_time - $2::interval WHERE network_id = $1`,
			`UPDATE transfer_balance SET start_time = start_time - $2::interval, end_time = end_time - $2::interval WHERE network_id = $1`,
			`UPDATE pro_grant_cycle SET cycle_start_time = cycle_start_time - $2::interval, cycle_end_time = cycle_end_time - $2::interval WHERE network_id = $1`,
		} {
			server.RaisePgResult(tx.Exec(ctx, statement, networkId, interval))
		}
	})
	model.Testing_ExpireNetworkTierCache(ctx, networkId)
	model.UpdateProNetwork(ctx, networkId)
}

// What a network's owner sees of Pro at one moment.
type tierProView struct {
	tier    model.NetworkTier
	limits  map[string]int64
	markets []string
	// Whether the limits say that the network's storage is with us, and by which rule where its plan alone keeps none.
	storageHosted bool
	storageRule   string
	// The data of the Pro grants the balance holds, and when each ends.
	proByteCount model.ByteCount
}

// Whether the view's caps are caps, but for where the network stores. Our
// servers hold the log of each network here, and it stays with us on any plan
// until its owner moves it home (owner decisions 1188 and 1341), so none has a
// quota. By its own plan it stays only on a compute plan (hosted), and Pro and
// Community say that it stays for the log's sake.
func (self *tierProView) keeps(caps map[string]int64, hosted bool) bool {
	const storage = "storage"
	want, rule := maps.Clone(caps), sidecar.QuotaStorageRuleStays
	want[storage] = -1
	if hosted {
		rule = ""
	}
	return maps.Equal(self.limits, want) && self.storageHosted && self.storageRule == rule
}

// Shows network as its owner's device and app read it at instant.
func (self *tierDesk) viewPro(ctx context.Context, device *sidecart3.T3Device, networkId server.Id, bearer string, instant time.Time) *tierProView {
	t := self.t
	t.Helper()
	age := instant.Sub(server.NowUtc()).Truncate(time.Microsecond)
	self.ageProRows(ctx, networkId, age)
	defer self.ageProRows(ctx, networkId, -age)
	view := &tierProView{tier: model.NetworkTierOfFresh(ctx, networkId)}
	status, body, err := self.t3.Api().Call(ctx, http.MethodGet, "/sidecar/limits", device.Bearer(), nil)
	limits := &sidecar.QuotaLimits{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil || limits.Tier != string(view.tier) {
		t.Fatalf("the device's limits at %s: HTTP %d, tier %q beside %q, %v", instant, status, limits.Tier, view.tier, err)
	}
	view.limits, view.storageRule = limits.Limits, limits.StorageRule
	view.storageHosted = limits.StorageHosted != nil && *limits.StorageHosted
	status, body, err = self.t3.Api().Call(ctx, http.MethodGet, "/subscription/balance", bearer, nil)
	balance := &controller.SubscriptionBalanceResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, balance) != nil {
		t.Fatalf("the plan and data at %s: HTTP %d, %v", instant, status, err)
	}
	for _, subscription := range balance.Subscriptions {
		view.markets = append(view.markets, subscription.Store)
	}
	slices.Sort(view.markets)
	for _, grant := range balance.ActiveTransferBalances {
		if grant.Pro {
			view.proByteCount += grant.StartBalanceByteCount
		}
	}
	return view
}

// The boundary months after start, on start's day or the month's last.
func tierProMonths(start time.Time, months int) time.Time {
	boundary := start.AddDate(0, months, 0)
	if boundary.Day() != start.Day() {
		boundary = boundary.AddDate(0, 0, -boundary.Day())
	}
	return boundary
}

// Requires network's whole chain of Pro cycles: each starting where the last
// ended, each with one full grant that runs a grace past its end.
func (self *tierDesk) requireProChain(ctx context.Context, label string, networkId server.Id, boundaries ...time.Time) {
	t := self.t
	t.Helper()
	for index, start := range boundaries[:len(boundaries)-1] {
		start, end := start.UTC(), boundaries[index+1].UTC()
		cycle := model.GetProGrantCycle(ctx, networkId, start)
		if cycle == nil {
			t.Fatalf("%s has no Pro cycle from %s", label, start)
		}
		if !cycle.CycleEndTime.Equal(end) || cycle.EndedTime != nil || !cycle.Pro || cycle.ByteCount != tierProDataByteCount ||
			!cycle.GrantStartTime.Equal(start) || !cycle.GrantEndTime.Equal(end.Add(model.ProGrantGrace)) {
			t.Fatalf("%s's Pro cycle from %s to %s is %+v", label, start, end, cycle)
		}
	}
	var count int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM pro_grant_cycle WHERE network_id = $1 AND $2 <= cycle_start_time`, networkId, boundaries[0].UTC()).Scan(&count))
	})
	if count != len(boundaries)-1 {
		t.Fatalf("%s has %d Pro cycles since %s, want %d", label, count, boundaries[0], len(boundaries)-1)
	}
}

// TIER-8. Dana's yearly Pro by card becomes Compute Mini in place, Sam gets Pro
// for as long as he pays for his, a term paid in Monero runs on beside Compute
// Pro, and acme stays a Team. A year of Pro Dana pays on a page she had left open
// is given back.
func TestE2eUserTier8(t *testing.T) {
	var rail *tierRail
	runTierDesk(t, "TIER-8", func(settings *WorldSettings) {
		rail = openTierRail(t)
	}, func(ctx context.Context, world *tierDesk) {
		t := world.t
		defer rail.close()
		defer worldInstallTeamData(tierProDataByteCount)()
		defer model.Testing_SetProPriceTiers(model.Testing_ProPriceTier(model.PriceTierStandard, 5, tierProYearCents/100))()
		defer world.openProStripe()()
		// Each look is at one instant, so the server reads where a network stores
		// then rather than what it read up to five seconds before.
		hosting := model.DefaultNetworkDowngradeGraceSettings()
		hosting.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(hosting)()
		began := world.clock.Now()
		plans := tierStoresPlans()
		mini, pro := plans[0], plans[1]
		stores := openTierStores(world, "release", tierStoresRelease(world))
		defer stores.install(tierStoresProMonthly, tierStoresProYearly, mini.productId, pro.productId, plans[2].productId)()
		world.publishCatalog(ctx, 1)
		worker := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
		defer worker.Cancel()
		sweep := func(now time.Time) {
			model.Testing_GrantDueProCycles(ctx, now)
		}

		open := func(name string, configure func(string, *sidecar.SidecarSettings)) *WorldNetwork {
			network := world.addNetwork(ctx, name, 1, configure)
			computeledger.RegisterComputeSpendableService("tier-8-"+name, computeLedgerStripeBuyer{networkId: sidecar.Id(network.NetworkId)})
			return network
		}
		dana, sam, mia := open("dana", world.configureStripeBuyer), open("sam", nil), open("mia", nil)
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "acme", 1, nil
		teamSettings.GrantPeriod = 90 * 24 * time.Hour
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		teamSettings.OwnerDeviceSettings = world.configureStripeBuyer
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		anasDevice := team.Owner.Devices()[0]
		world.awaitApiProjection(ctx, anasDevice)
		computeledger.RegisterComputeSpendableService("tier-8-acme", computeLedgerStripeBuyer{networkId: sidecar.Id(team.NetworkId)})
		phone := openUserSdkPhone(ctx, t, world.space, sam.NetworkId, sam.OwnerUserId)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, sam.Owner(), phone.app)
		world.awaitApiProjection(ctx, sam.Owner())
		danaLaptop, miaTablet, anaLaptop := world.openLaptop(ctx, dana.Owner()), world.openLaptop(ctx, mia.Owner()), world.openLaptop(ctx, anasDevice)
		note := world.closing.tierNote(ctx, t, team.WorldNetwork)
		world.leaveFixturePlan(ctx, dana, sam, mia)

		bearerOf := func(network *WorldNetwork) string {
			return tierDeskBearer(network.NetworkId, network.OwnerUserId, network.Name)
		}
		look := func(network *WorldNetwork, instant time.Time) *tierProView {
			t.Helper()
			return world.viewPro(ctx, network.Owner(), network.NetworkId, bearerOf(network), instant)
		}
		sheet := func(label string, read func() (string, error)) *sidecar.ComputeTiers {
			t.Helper()
			word, err := read()
			return tierDeskDecode[sidecar.ComputeTiers](t, label, word, err)
		}
		requirePlan := func(label string, read func() (string, error), networkPlan string, tier string, market string) {
			t.Helper()
			shown := sheet(label, read)
			if shown.NetworkPlan != networkPlan || (tier == "") != (shown.Period == nil) ||
				tier != "" && (shown.Period.Tier != tier || shown.Period.Market != market || shown.Period.State != "active") {
				t.Fatalf("%s shows %q with %+v, want %q with %s by %s", label, shown.NetworkPlan, shown.Period, networkPlan, tier, market)
			}
		}

		// Dana has paid Pro by the year for four months and twelve days. Mia paid
		// for a year in Monero, and has half of it left. A card's periods start on
		// whole seconds.
		danaStart := tierProMonths(began, -4).AddDate(0, 0, -12).Truncate(time.Second)
		danaCustomer, danaSubscription := world.buyProYear(ctx, dana, "dana-card", danaStart)
		rail.requireScan(ctx, tierRailMonero)
		term := rail.webInvoice(ctx, world, mia, &controller.CreateCryptoPaymentIntentArgs{Asset: tierRailMonero, Plan: model.SolanaPlanYearly})
		if term.Error != nil || term.Plan != model.SolanaPlanYearly {
			t.Fatalf("Mia's year in Monero: %+v %+v", term, term.Error)
		}
		rail.pay(ctx, world, tierRailMonero, term.Address, term.Memo, term.Amount)
		rail.requireScan(ctx, tierRailMonero)
		if status := rail.webStatus(ctx, world, term); status != "paid" {
			t.Fatalf("Mia's paid year is %q", status)
		}
		termOf := func() (time.Time, time.Time) {
			t.Helper()
			var start, end time.Time
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT start_time, paid_end_time FROM subscription_renewal WHERE network_id = $1 AND market = $2`,
					mia.NetworkId, model.SubscriptionMarketMonero).Scan(&start, &end))
			})
			return start, end
		}
		bought, _ := termOf()
		world.ageProRows(ctx, mia.NetworkId, bought.Sub(tierProMonths(began, -6).AddDate(0, 0, -10)))
		miaStart, miaEnd := termOf()
		sweep(server.NowUtc())
		danaCycle, miaCycle := tierProMonths(danaStart, 4), tierProMonths(miaStart, 6)
		world.requireProChain(ctx, "Dana's network", dana.NetworkId, danaCycle, tierProMonths(danaStart, 5))
		world.requireProChain(ctx, "Mia's network", mia.NetworkId, miaCycle, tierProMonths(miaStart, 7))
		requirePlan("Dana's laptop", danaLaptop.compute.Tiers, "network_pro", "", "")
		requirePlan("Mia's tablet", miaTablet.compute.Tiers, "network_pro", "", "")
		requirePlan("Sam's phone", phone.app.Compute().Tiers, "community", "", "")
		requirePlan("Ana's laptop", anaLaptop.compute.Tiers, "team", "", "")
		community, caps := look(sam, server.NowUtc()), look(dana, server.NowUtc())
		if community.tier != model.NetworkTierFree || community.proByteCount != 0 || caps.tier != model.NetworkTierPro || caps.proByteCount != tierProDataByteCount {
			t.Fatalf("before any plan Sam has %+v and Dana %+v", community, caps)
		}
		if !caps.keeps(caps.limits, false) || !community.keeps(community.limits, false) || maps.Equal(community.limits, caps.limits) {
			t.Fatalf("before any plan Pro's caps are %v, storage %q, and Community's %v, storage %q", caps.limits, caps.storageRule, community.limits, community.storageRule)
		}
		for _, network := range []*WorldNetwork{dana, sam, mia} {
			if lots := world.lots(ctx, network.Owner(), began); len(lots) != 0 {
				t.Fatalf("%s holds credits before any plan: %+v", network.Name, lots)
			}
		}

		// Dana takes Compute Mini. Her one subscription moves in place, and the
		// unused part of her year pays for it.
		if world.qualification.chaos {
			// The processor never hears of the first move. Her Pro is as it was.
			world.dropStripeCall(ctx, "POST /v1/subscriptions/"+danaSubscription, func() error {
				sheet("Dana's laptop", danaLaptop.compute.Tiers)
				_, err := danaLaptop.compute.Subscribe(mini.tier)
				return err
			})
			if row := world.stripePlan(danaSubscription); row.Status != "active" || row.Items.Data[0].Price.UnitAmount != tierProYearCents {
				t.Fatalf("a move the processor never heard of left %+v", row)
			}
			if now := look(dana, server.NowUtc()); !now.keeps(caps.limits, false) {
				t.Fatalf("a move the processor never heard of changed Dana's caps to %+v", now)
			}
		}
		moved := world.stripeClock.Now()
		sheet("Dana's laptop", danaLaptop.compute.Tiers)
		if checkoutUrl, err := danaLaptop.compute.Subscribe(mini.tier); err != nil || checkoutUrl != "" {
			t.Fatalf("Dana's move to Compute Mini opened %q, %v", checkoutUrl, err)
		}
		if between := look(dana, server.NowUtc()); between.tier != model.NetworkTierPro || !between.keeps(caps.limits, false) {
			t.Fatalf("while the processor's event is on its way Dana has %+v", between)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.paid")
		row := world.stripePlan(danaSubscription)
		price := row.Items.Data[0].Price
		if row.Status != "active" || row.Customer != danaCustomer || price.UnitAmount != mini.cents || price.Recurring.Interval != "month" ||
			row.Metadata["compute_tier"] != mini.tier || row.Metadata["pro_payer_member_id"] != "" || world.lastPaidSubscription() != danaSubscription {
			t.Fatalf("the processor bills Dana %+v, want her one subscription moved to Compute Mini", row)
		}
		yearEnd := danaStart.AddDate(1, 0, 0)
		unused := tierProUnused(tierProYearCents, danaStart, yearEnd, moved)
		requireBalance := func(label string, want int64) {
			t.Helper()
			if held, err := world.stripe.CustomerBalance(danaCustomer); err != nil || held != want {
				t.Fatalf("%s the processor holds %d cents for Dana, %v, want %d", label, held, err, want)
			}
		}
		requireBalance("after the move", mini.cents-unused)

		// Sam takes Compute Mini in the App Store.
		apple := stores.markets.AppStore
		samApp := &tierStoresApp{stores: stores, network: sam, compute: phone.app.Compute()}
		bill, err := apple.Subscribe(&computetest.FakeApplePurchase{
			ProductId: mini.productId, SubscriptionGroupId: tierStoresProGroup, Payer: "sam-app-store", AppAccountToken: sam.NetworkId.String(), Storefront: "USA",
		})
		if err != nil {
			t.Fatal(err)
		}
		chain := bill.OriginalTransactionId
		samApp.requireCredited(ctx, "Compute Mini in the App Store", sdk.SidecarComputeFinalizeFinish, func() (*tierStoresReport, error) {
			return samApp.reportApple(ctx, bill)
		})
		samPeriods := []time.Time{bill.PurchaseDate, bill.ExpiresDate}

		// Ana takes it for acme on the processor's page.
		sheet("Ana's laptop", anaLaptop.compute.Tiers)
		checkoutUrl, err := anaLaptop.compute.Subscribe(mini.tier)
		if err != nil {
			t.Fatal(err)
		}
		world.payPlan(ctx, checkoutUrl, "ana-card")
		anaSubscription := world.lastPaidSubscription()

		// Mia takes Compute Pro in Play.
		play := stores.markets.Play
		miaApp := &tierStoresApp{stores: stores, network: mia, compute: miaTablet.compute}
		token, err := play.Subscribe(&computetest.FakePlayPurchase{
			ProductId: pro.productId, BasePlanId: "monthly", ObfuscatedAccountId: mia.NetworkId.String(), Storefront: "DEU",
		})
		if err != nil {
			t.Fatal(err)
		}
		miaApp.requireCredited(ctx, "Compute Pro in Play", sdk.SidecarComputeFinalizeAcknowledge, func() (*tierStoresReport, error) {
			return miaApp.reportPlay(ctx, pro.productId, token)
		})
		planStart := world.stripeClock.Now()

		requirePlans := func() {
			t.Helper()
			requirePlan("Dana's laptop", danaLaptop.compute.Tiers, "network_pro", mini.tier, "stripe")
			requirePlan("Mia's tablet", miaTablet.compute.Tiers, "network_pro", pro.tier, "google_play")
			requirePlan("Ana's laptop", anaLaptop.compute.Tiers, "team", mini.tier, "stripe")
		}
		requirePlans()
		requirePlan("Sam's phone", phone.app.Compute().Tiers, "network_pro", mini.tier, "app_store")

		// Compute Mini's Pro starts at once for Sam, and the other two chains keep
		// the boundary they were on.
		now := server.NowUtc()
		for _, network := range []*WorldNetwork{dana, sam, mia} {
			if held := look(network, now); held.tier != model.NetworkTierPro || !held.keeps(caps.limits, true) || held.proByteCount != tierProDataByteCount {
				t.Fatalf("%s with a plan has %+v, want Pro's %+v", network.Name, held, caps)
			}
		}
		if held := look(dana, now); !slices.Equal(held.markets, []string{model.SubscriptionMarketComputeTier}) {
			t.Fatalf("Dana's Pro is paid for by %v, want her compute plan alone", held.markets)
		}
		if held := look(mia, now); !slices.Equal(held.markets, []string{model.SubscriptionMarketComputeTier, model.SubscriptionMarketMonero}) {
			t.Fatalf("Mia's Pro is paid for by %v, want her plan beside her Monero term", held.markets)
		}
		world.requireProChain(ctx, "Dana's network", dana.NetworkId, danaCycle, tierProMonths(danaStart, 5))
		world.requireProChain(ctx, "Sam's network", sam.NetworkId, samPeriods...)
		world.requireProChain(ctx, "Mia's network", mia.NetworkId, miaCycle, tierProMonths(miaStart, 7))
		requireTeam := func(label string, instant time.Time) {
			t.Helper()
			held := world.viewPro(ctx, anasDevice, team.NetworkId, team.Owner.Root, instant)
			var renewals, cycles int
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM subscription_renewal WHERE network_id = $1 AND market = $2),
					(SELECT count(*) FROM pro_grant_cycle WHERE network_id = $1)`, team.NetworkId, model.SubscriptionMarketComputeTier).Scan(&renewals, &cycles))
			})
			if held.tier != model.NetworkTierTeam || renewals != 0 || cycles != 0 {
				t.Fatalf("%s acme has %+v with %d Pro periods and %d Pro cycles", label, held, renewals, cycles)
			}
		}
		requireTeam("with the plan", now)

		// A page of Pro's own checkout Dana had left open in another tab still takes
		// her payment. Her plan includes Pro, so the year is given back whole, and
		// nothing of it runs on beside the plan.
		_, tabSubscription := world.buyProYear(ctx, dana, "dana-tab-card", world.stripeClock.Now().Truncate(time.Second))
		if row := world.stripePlan(tabSubscription); row.Status != "canceled" {
			t.Fatalf("Pro paid beside Dana's plan stays %s at the processor", row.Status)
		}
		if row := world.stripePlan(danaSubscription); row.Status != "active" || row.Items.Data[0].Price.UnitAmount != mini.cents {
			t.Fatalf("Pro paid beside Dana's plan left the plan %+v", row)
		}
		refunded := world.stripe.Events().Last("charge.refunded")
		var charge struct {
			Data struct {
				Object struct {
					Amount         int64 `json:"amount"`
					AmountRefunded int64 `json:"amount_refunded"`
				} `json:"object"`
			} `json:"data"`
		}
		if refunded == nil {
			t.Fatal("Pro paid beside Dana's plan was not refunded")
		}
		if err := json.Unmarshal(refunded.Body, &charge); err != nil || charge.Data.Object.Amount != tierProYearCents || charge.Data.Object.AmountRefunded != tierProYearCents {
			t.Fatalf("Pro paid beside Dana's plan gave back %+v, %v, want the whole %d cents", charge.Data.Object, err, tierProYearCents)
		}
		if held := look(dana, server.NowUtc()); !slices.Equal(held.markets, []string{model.SubscriptionMarketComputeTier}) || held.proByteCount != tierProDataByteCount || !held.keeps(caps.limits, true) {
			t.Fatalf("after the Pro she was given back Dana has %+v, want her compute plan alone", held)
		}
		world.requireProChain(ctx, "Dana's network", dana.NetworkId, danaCycle, tierProMonths(danaStart, 5))
		requirePlan("Dana's laptop", danaLaptop.compute.Tiers, "network_pro", mini.tier, "stripe")

		// The month passes, and each plan renews at its own period's end.
		world.advance(planStart.AddDate(0, 1, 0).Add(time.Hour).Sub(world.clock.Now()))
		invoiceId, err := world.stripe.RenewSubscription(danaSubscription)
		if err != nil {
			t.Fatal(err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.paid")
		danaMonths := []time.Time{moved.Truncate(time.Second)}
		for range 2 {
			danaMonths = append(danaMonths, danaMonths[len(danaMonths)-1].AddDate(0, 1, 0))
		}
		if paid := world.stripe.Invoice(invoiceId)["amount_paid"]; paid != max(int64(0), 2*mini.cents-unused) {
			t.Fatalf("Dana's second month charged her card %v cents with %d left of her year", paid, unused-mini.cents)
		}
		requireBalance("after the second month", min(0, 2*mini.cents-unused))
		if _, err := world.stripe.RenewSubscription(anaSubscription); err != nil {
			t.Fatal(err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.paid")
		if bill, err = apple.Renew(chain); err != nil {
			t.Fatal(err)
		}
		stores.notify(ctx, apple.Notifications(), "DID_RENEW")
		samPeriods = append(samPeriods, bill.ExpiresDate)
		renewPlay := func() {
			t.Helper()
			if _, err := play.Renew(token); err != nil {
				t.Fatal(err)
			}
			stores.notify(ctx, play.Notifications(), fmt.Sprintf("subscriptionNotification.%d", computetest.FakePlaySubscriptionRenewed))
		}
		renewPlay()
		requirePlans()

		// The hourly sweep walks each chain. Dana's next cycle starts where her
		// Pro's last one ends and joins the plan's month. Sam's are the plan's own.
		// Mia's stay on her Monero term's day, whatever day Play bills on.
		playMonth := func(months int) time.Time { return tierProAddMonths(planStart, months) }
		for _, instant := range []time.Time{tierProMonths(danaStart, 5), tierProMonths(miaStart, 7), danaMonths[1], samPeriods[1], playMonth(1)} {
			sweep(instant.Add(time.Hour))
		}
		danaChain := []time.Time{danaCycle, tierProMonths(danaStart, 5), danaMonths[1], danaMonths[2]}
		world.requireProChain(ctx, "Dana's network", dana.NetworkId, danaChain...)
		world.requireProChain(ctx, "Sam's network", sam.NetworkId, samPeriods...)
		world.requireProChain(ctx, "Mia's network", mia.NetworkId, miaCycle, tierProMonths(miaStart, 7), tierProMonths(miaStart, 8))

		// Dana's caps never drop: at the old cycle's end, either side of the
		// month's, and to the end of the month paid for.
		for _, instant := range []time.Time{
			danaChain[1].Add(-time.Minute), danaChain[1].Add(time.Minute), danaChain[2].Add(-time.Minute), danaChain[2].Add(time.Minute), danaChain[3].Add(-time.Minute),
		} {
			if held := look(dana, instant); held.tier != model.NetworkTierPro || !held.keeps(caps.limits, true) || held.proByteCount < tierProDataByteCount {
				t.Fatalf("at %s Dana has %+v, want Pro's %+v", instant, held, caps)
			}
		}
		requireTeam("a month on", danaMonths[1].Add(time.Hour))

		// Sam cancels. He keeps Pro to the end of the month he paid for, with the
		// day's grace a store's period carries, and is on Community after it.
		if err := apple.TurnOffRenewal(chain); err != nil {
			t.Fatal(err)
		}
		stores.notify(ctx, apple.Notifications(), "DID_CHANGE_RENEWAL_STATUS/AUTO_RENEW_DISABLED")
		if held := look(sam, samPeriods[2].Add(-time.Minute)); held.tier != model.NetworkTierPro || !held.keeps(caps.limits, true) || held.proByteCount != tierProDataByteCount {
			t.Fatalf("Sam cancelled, and in the month he paid for has %+v", held)
		}
		world.advance(samPeriods[2].Add(25 * time.Hour).Sub(world.clock.Now()))
		if err := apple.Expire(chain); err != nil {
			t.Fatal(err)
		}
		stores.notify(ctx, apple.Notifications(), "EXPIRED/VOLUNTARY")
		sweep(world.clock.Now())
		if held := look(sam, world.clock.Now()); held.tier != model.NetworkTierFree || !held.keeps(community.limits, false) || held.proByteCount != 0 || len(held.markets) != 0 {
			t.Fatalf("after his period Sam has %+v, want Community's %+v", held, community)
		}
		world.requireProChain(ctx, "Sam's network", sam.NetworkId, samPeriods...)
		world.ageProRows(ctx, sam.NetworkId, world.clock.Now().Sub(server.NowUtc()).Truncate(time.Microsecond))
		if shown := sheet("Sam's phone", phone.app.Compute().Tiers); shown.NetworkPlan != "community" || shown.Period != nil && shown.Period.State == "active" {
			t.Fatalf("Sam's phone still shows %q with %+v", shown.NetworkPlan, shown.Period)
		}

		// Mia's Monero term runs to the end of its year beside the plan, on its
		// own boundaries, and nothing of it is given back. Then the plan's month
		// carries the chain on.
		miaMonths := []time.Time{miaCycle}
		for month := 7; tierProMonths(miaStart, month).Before(miaEnd.Add(-model.ProCycleMinDuration)); month++ {
			miaMonths = append(miaMonths, tierProMonths(miaStart, month))
		}
		miaMonths = append(miaMonths, miaEnd)
		last := 2
		for ; !miaEnd.Before(playMonth(last)); last++ {
			world.advance(max(0, playMonth(last).Add(time.Hour).Sub(world.clock.Now())))
			renewPlay()
		}
		miaMonths = append(miaMonths, playMonth(last))
		for _, start := range miaMonths[1 : len(miaMonths)-1] {
			sweep(start.Add(time.Hour))
		}
		world.requireProChain(ctx, "Mia's network", mia.NetworkId, miaMonths...)
		for _, expected := range []struct {
			instant time.Time
			markets []string
		}{
			{instant: miaEnd.Add(-time.Minute), markets: []string{model.SubscriptionMarketComputeTier, model.SubscriptionMarketMonero}},
			// past her year, in the 30 days a term paid by hand can still be renewed in
			{instant: playMonth(last).Add(-time.Minute), markets: []string{model.SubscriptionMarketComputeTier, model.SubscriptionMarketMonero}},
		} {
			held := look(mia, expected.instant)
			if held.tier != model.NetworkTierPro || !held.keeps(caps.limits, true) {
				t.Fatalf("at %s Mia has %+v, want Pro's %+v", expected.instant, held, caps)
			}
			if !slices.Equal(held.markets, expected.markets) {
				t.Fatalf("at %s Mia's Pro is paid for by %v, want %v", expected.instant, held.markets, expected.markets)
			}
		}
		if start, end := termOf(); !start.Equal(miaStart) || !end.Equal(miaEnd) {
			t.Fatalf("Mia's Monero term moved to %s until %s", start, end)
		}
		termId, err := server.ParseId(term.IntentId)
		if err != nil {
			t.Fatal(err)
		}
		if intent := model.GetCryptoPaymentIntent(ctx, termId); intent == nil || intent.RefundedAt != nil || intent.VoidedAt != nil || rail.webStatus(ctx, world, term) != "paid" {
			t.Fatalf("Mia's Monero payment was given back: %+v", intent)
		}

		// Credits came from the compute plans alone, one grant for each month.
		requireGrants := func(label string, device *sidecart3.T3Device, market sidecar.ComputeMarket, grant int64, months int) {
			t.Helper()
			lots := world.lots(ctx, device, began)
			if len(lots) != months {
				t.Fatalf("%s holds %d grants, want %d", label, len(lots), months)
			}
			for _, lot := range lots {
				if lot.Kind != sidecar.ComputeLotKindSubscription || lot.Market != market || lot.AmountNanoUsd != grant {
					t.Fatalf("%s holds %+v, want %d by %s", label, lot, grant, market)
				}
			}
		}
		requireGrants("Dana's network", dana.Owner(), sidecar.ComputeMarketStripe, mini.grantNanoUsd, 2)
		requireGrants("Sam's network", sam.Owner(), sidecar.ComputeMarketAppStore, mini.grantNanoUsd, 2)
		requireGrants("Mia's network", mia.Owner(), sidecar.ComputeMarketGooglePlay, pro.grantNanoUsd, last)
		requireGrants("acme", anasDevice, sidecar.ComputeMarketStripe, mini.grantNanoUsd, 2)
		checkUserPayPrivacy(t, world.World, nil)
		word, err := phone.app.Compute().Tiers()
		if err != nil {
			t.Fatal(err)
		}
		world.showed("Sam's phone", "the plan sheet", word, `"network_plan":"community"`)
		// a team has its directory from the start
		acme := tierSoloNetwork(team.WorldNetwork, note)
		acme.statements = append([]string{"repo_create(directory) by laptop"}, acme.statements...)
		world.closing.expect(tierDeskBuyer(dana), tierDeskPhoneBuyer(sam, phone), tierDeskBuyer(mia), acme)
	})
}

// start plus months, one month at a time, as Play renews.
func tierProAddMonths(start time.Time, months int) time.Time {
	for range months {
		start = start.AddDate(0, 1, 0)
	}
	return start
}

// What the processor gives back of a year for the part of it unused at now, to
// the nearest cent.
func tierProUnused(cents int64, start time.Time, end time.Time, now time.Time) int64 {
	period, unused := big.NewInt(int64(end.Sub(start))), big.NewInt(int64(end.Sub(now)))
	unused.Mul(unused, big.NewInt(cents)).Add(unused, new(big.Int).Rsh(period, 1))
	return unused.Quo(unused, period).Int64()
}
