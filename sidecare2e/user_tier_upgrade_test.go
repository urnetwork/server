//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-2: a spent plan offers the next one, sold where the first was bought.

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTierUpgradeStore  = "Compute Mini to Compute Pro in the App Store"
	userTierUpgradeRetry  = "an upgrade during the store's billing retry"
	userTierUpgradeStripe = "Compute Pro to Compute Ultra on Stripe"
	userTierUpgradeBack   = "Compute Pro again at the renewal"

	// Stripe's event of a plan changed, cancelled or kept
	userTierUpdatedEvent = "customer.subscription.updated"

	// what the network's config calls the phone that bought its plan
	userTierUpgradeIphone = "danas-iphone"

	// how long ago the plans of the case were bought, and the one whose month is nearly over
	userTierUpgradeAgo      = 10 * 24 * time.Hour
	userTierUpgradeRetryAgo = 27 * 24 * time.Hour
)

// TIER-2. Dana's Compute Mini, from the App Store, and Sam's Compute Pro, from Stripe, are spent. Each refusal offers
// the next plan, sold where the plan they have was sold.
func runUserTierUpgrade(t *testing.T) {
	top := t
	var space *sdk.NetworkSpace
	runUserTierSheetsOn(t, "TIER-2", []string{
		userTierUpgradeStore, userTierUpgradeRetry, userTierUpgradeStripe, userTierUpgradeBack,
	}, userTierStoreWorld(&space), func(ctx context.Context, world *userTierSheets) {
		t := world.t
		executable := buildUserGatewayUr(top)
		localName := computetest.ScriptedModelDefaultName
		const message, question = "Draft the synthetic newsletter.", "Find the synthetic garden's hours."
		local := newUserBotFileModel(t, userTierSearchTurns(localName, question))
		sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
		search := world.startSearch(ctx)
		world.publishPolicy(func(policy *sidecar.ComputePolicy) { policy.Search = search.policyLine() })
		world.publishCatalog(ctx)
		store := world.openStore(space)

		// Dana took Compute Mini on her iPhone ten days ago, and its credits are spent
		dana := world.open(ctx, "dana-tier2", "Dana's iPhone", "Dana's Android phone")
		iphone, android := dana.devices[0], dana.devices[1]
		world.endFixturePro(ctx, dana.networkId())
		dana.nameDevices(ctx, t, userTierUpgradeIphone, "danas-android")
		mini := store.subscribe(dana, sidecar.ComputeTierMini, userTierUpgradeAgo)
		store.reportTwice(dana, iphone, mini, "credited")
		// the network's own credential names no device: her Android phone can say only which store
		if line := readUserTiers(t, android.app).Period.StoreChangeLine(); line != "Change Compute Mini in the App Store" {
			t.Fatalf("before the iPhone's own report the Android phone says %q", line)
		}
		store.reportFrom(iphone, mini)
		plans := world.requireStorePeriod(iphone, sidecar.ComputeTierMini, "active", mini)
		miniGrant := userTierGrant(plans, sidecar.ComputeTierMini)
		if balance := readUserTierBalance(t, iphone.app); miniGrant < 5*computeLedgerCredit || balance.BalanceNanoUsd != miniGrant {
			t.Fatalf("Compute Mini granted %+v, want %d", balance, miniGrant)
		}
		world.requirePlanPro(ctx, t, dana)
		world.spendTo(ctx, iphone, 0)

		// a remote call is refused on both phones, with the next plan and what it adds
		bots, choices := []*userTierBot{}, []*sidecar.HarnessUiRequest{}
		builds := [][]*userTierBuild{{userTierUsIphone, userTierGermanIphone}, {userTierPlayPhone, userTierGithubPhone}}
		for index, device := range dana.devices {
			bot := device.openBot(ctx, t, "dana-bot-"+strconv.Itoa(index+1), directFixtureModel, nil)
			bot.prompt(ctx, t, message)
			choice := bot.refusal(ctx, t)
			if !strings.Contains(choice.Message, userTierProLine) {
				t.Fatalf("%s's refusal says %q", device.name, choice.Message)
			}
			device.requireNeeded(ctx, t, sidecar.ComputeActionModel)
			// on neither phone does the build change the answer: it is the next plan, never credits
			for _, build := range builds[index] {
				sheet := openUserTierSheet(t, device.app, sidecar.ComputeActionModel, build)
				if sheet.Sheet != "upgrade" || sheet.Plan != "pro" {
					t.Fatalf("%s from %s shows %+v, want the move to Compute Pro", device.name, build.name, sheet)
				}
			}
			bots, choices = append(bots, bot), append(choices, choice)
		}
		bots[1].dismiss(ctx, t, choices[1])
		if plans.Plans[2].ComputeCredits != 5 || plans.Plans[3].ComputeCredits != 15 {
			t.Fatalf("the sheet compares %+v with %+v", plans.Plans[2], plans.Plans[3])
		}
		// the plan is the App Store's on the iPhone that bought it, and the Android phone says so
		world.requireStorePeriod(android, sidecar.ComputeTierMini, "active", mini)
		const where = "Change Compute Mini in the App Store on " + userTierUpgradeIphone
		if line := readUserTiers(t, android.app).Period.StoreChangeLine(); line != where {
			t.Fatalf("the Android phone says %q, want %q", line, where)
		}
		// paying is taken where the person is (§48.6): the phone's core, which knows no store, opens Stripe's page for a
		// plan of its own beside the App Store's, as our own Android build does. Google Play's build never asks for that
		// page (sdk TestSidecarComputeStoreBuysBesideAnotherStore). Opened and left, it changes nothing
		sessions := world.stripe.RequestCount(userTierCheckoutRoute)
		if url, err := android.app.Compute().Subscribe(sidecar.ComputeTierPro.String()); err != nil || !strings.HasPrefix(url, world.checkoutUrlBase) {
			t.Fatalf("the Android phone was offered Compute Pro at %q, %v", url, err)
		}
		if opened := world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 1 {
			t.Fatalf("the Android phone's one page opened %d Stripe checkouts", opened)
		}
		world.requireStorePeriod(android, sidecar.ComputeTierMini, "active", mini)
		// `ur` sends the change to the store
		sessions = world.stripe.RequestCount(userTierCheckoutRoute)
		terminal := newUserPay2Cli(t, ctx, executable, android.core)
		output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "compute", "plan", "pro"))
		if err != nil || !strings.Contains(string(output), where+".") {
			t.Fatalf("ur compute plan pro on an App Store plan: %v\n%s", err, output)
		}
		if opened := world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 0 {
			t.Fatalf("ur opened %d Stripe checkouts for a plan from the App Store", opened)
		}

		// she moves up on the iPhone: its report and the store's notice, each twice, credit it once
		pro := store.upgrade(mini, sidecar.ComputeTierPro)
		store.reportTwice(dana, iphone, pro, "credited")
		store.notify(ctx, userTierStoreUpgraded)
		upgraded := userTierUpgradeGrant(plans, sidecar.ComputeTierMini, sidecar.ComputeTierPro,
			mini.PurchaseDate.UnixMilli(), mini.ExpiresDate.UnixMilli(), pro.PurchaseDate.UnixMilli())
		for _, device := range dana.devices {
			if plans := world.requireStorePeriod(device, sidecar.ComputeTierPro, "active", pro); plans.Period.StoreDevice != userTierUpgradeIphone {
				t.Fatalf("%s says the upgraded plan is changed on %q", device.name, plans.Period.StoreDevice)
			}
			if balance := readUserTierBalance(t, device.app); balance.BalanceNanoUsd != upgraded {
				t.Fatalf("%s shows %+v after the upgrade, want %d", device.name, balance, upgraded)
			}
		}
		world.requireGrants(ctx, iphone, sidecar.ComputeMarketAppStore, miniGrant, upgraded)
		world.requirePlanPro(ctx, t, dana)
		// and the call goes on, the one the iPhone's Bot still asks about
		world.broker.provider.Script(directFixtureTurn())
		bots[0].goesOn(ctx, t, choices[0])
		call := world.broker.keptDirectCall(iphone.caller, 1)
		world.broker.settleReceipt(ctx, call)
		world.book(ctx, dana.networkId(), 1)
		if balance := readUserTierBalance(t, android.app); balance.BalanceNanoUsd != upgraded-directFixtureCharge {
			t.Fatalf("the call left %+v of %d", balance, upgraded)
		}
		world.checkpoint(ctx, userTierUpgradeStore, dana)

		// Ivo's renewal of Compute Mini fails to bill, and he moves up while the store retries it
		ivo := world.open(ctx, "ivo-tier2", "Ivo's iPhone")
		phone := ivo.devices[0]
		world.endFixturePro(ctx, ivo.networkId())
		old := store.subscribe(ivo, sidecar.ComputeTierMini, userTierUpgradeRetryAgo)
		store.reportTwice(ivo, phone, old, "credited")
		world.spendTo(ctx, phone, 0)
		if err := store.apple.FailRenewal(old.OriginalTransactionId); err != nil {
			t.Fatal(err)
		}
		store.notify(ctx, userTierStoreFailed)
		world.requireStorePeriod(phone, sidecar.ComputeTierMini, "retry", old)
		if sheet := openUserTierSheet(t, phone.app, sidecar.ComputeActionModel, userTierUsIphone); sheet.Sheet != "upgrade" || sheet.Plan != "pro" {
			t.Fatalf("during the billing retry Ivo's phone shows %+v", sheet)
		}
		moved := store.upgrade(old, sidecar.ComputeTierPro)
		// this time the store's notice comes before the app's report, and its retry notice comes again after both
		store.notify(ctx, userTierStoreUpgraded)
		store.reportTwice(ivo, phone, moved, "already_credited")
		store.notify(ctx, userTierStoreFailed)
		world.requireStorePeriod(phone, sidecar.ComputeTierPro, "active", moved)
		world.requireGrants(ctx, phone, sidecar.ComputeMarketAppStore, miniGrant, userTierUpgradeGrant(plans, sidecar.ComputeTierMini, sidecar.ComputeTierPro,
			old.PurchaseDate.UnixMilli(), old.ExpiresDate.UnixMilli(), moved.PurchaseDate.UnixMilli()))
		world.requirePlanPro(ctx, t, ivo)
		world.checkpoint(ctx, userTierUpgradeRetry, ivo)

		// Sam took Compute Pro on Stripe ten days ago, and it is spent
		sam := world.open(ctx, "sam-tier2", "Sam's laptop")
		laptop := sam.devices[0]
		world.endFixturePro(ctx, sam.networkId())
		search.install(ctx, laptop)
		if err := laptop.core.SetInferLocalEngine(local); err != nil {
			t.Fatal(err)
		}
		subscriptionId := world.takePlan(ctx, laptop, sidecar.ComputeTierPro.String(), "sam-tier2", userTierUpgradeAgo)
		proGrant := userTierGrant(plans, sidecar.ComputeTierPro)
		world.spendTo(ctx, laptop, 0)
		samBot := laptop.openBot(ctx, t, "sam-bot", localName, nil, sidecar.WebSearchToolName)
		samBot.answered(ctx, t, question)
		asked := local.Calls()
		if seen, err := json.Marshal(asked[len(asked)-1].Request); err != nil || !strings.Contains(string(seen), string(sidecar.WebSearchCodeInsufficientQuota)) {
			t.Fatalf("the model whose search was refused was given %s, %v", seen, err)
		}
		laptop.requireNeeded(ctx, t, sidecar.ComputeActionSearch)
		if sheet := openUserTierSheet(t, laptop.app, sidecar.ComputeActionSearch, userTierLinux); sheet.Sheet != "upgrade" || sheet.Plan != "ultra" {
			t.Fatalf("after the search Sam's laptop shows %+v, want the move to Compute Ultra", sheet)
		}
		search.requireUnpaid()
		if plans.Plans[4].ComputeCredits != 70 {
			t.Fatalf("Compute Ultra adds %d credits a month", plans.Plans[4].ComputeCredits)
		}

		// he moves up: one invoice for the rest of the month, on the subscription he has
		sessions = world.stripe.RequestCount(userTierCheckoutRoute)
		readUserTiers(t, laptop.app)
		if url, err := laptop.app.Compute().Subscribe(sidecar.ComputeTierUltra.String()); err != nil || url != "" {
			t.Fatalf("moving up on Stripe opened %q, %v", url, err)
		}
		invoices := world.stripe.SubscriptionInvoices(subscriptionId)
		if len(invoices) != 2 {
			t.Fatalf("Stripe has the invoices %v", invoices)
		}
		if err := world.deliverStripeObject(ctx, userTierPaidEvent, invoices[1]); err != nil {
			t.Fatal(err)
		}
		if opened := world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 0 {
			t.Fatalf("moving up opened %d checkouts, a second subscription", opened)
		}
		if charged, whole := world.stripeInvoicePaid(invoices[1]), int64(9_999-2_999); charged <= whole/2 || whole <= charged {
			t.Fatalf("moving up ten days into the month charged %d cents of %d", charged, whole)
		}
		startMs, endMs := world.stripePeriodMs(subscriptionId)
		end := time.UnixMilli(endMs).UTC()
		movedUp := userTierRestOfMonthGrant(plans, sidecar.ComputeTierPro, sidecar.ComputeTierUltra, startMs, endMs, world.stripeTierChangeMs(subscriptionId))
		world.requireGrants(ctx, laptop, sidecar.ComputeMarketStripe, proGrant, movedUp)
		requirePeriod := func(tier sidecar.ComputeTier, endMs int64) {
			t.Helper()
			if period := readUserTiers(t, laptop.app).Period; period == nil || period.Tier != tier.String() || period.State != "active" ||
				period.Market != "stripe" || period.EndMs != endMs {
				t.Fatalf("Sam's laptop shows the period %+v, want %s to %d", period, tier.Name(), endMs)
			}
		}
		requirePeriod(sidecar.ComputeTierUltra, endMs)
		if balance := readUserTierBalance(t, laptop.app); balance.BalanceNanoUsd != movedUp {
			t.Fatalf("Sam's balance after moving up is %+v, want %d", balance, movedUp)
		}
		world.requirePlanPro(ctx, t, sam)
		world.checkpoint(ctx, userTierUpgradeStripe, sam)

		// back down: the review says when it starts, and nothing changes until then
		shell := newUserPay2Cli(t, ctx, executable, laptop.core)
		down := "Compute Pro starts when Compute Ultra renews on " + end.Format("Jan 2, 2006") + "; nothing is charged today."
		shell.confirm(t, ctx, down, "compute", "plan", "pro")
		renewsAt := func(cents int64) {
			t.Helper()
			item := world.stripe.Subscription(subscriptionId)["items"].(map[string]any)["data"].([]any)[0].(map[string]any)
			if price := item["price"].(map[string]any)["unit_amount"]; price != cents {
				t.Fatalf("Stripe renews Sam's plan at %v cents, want %d", price, cents)
			}
		}
		renewsAt(2_999)

		// he thinks again: the month is paid at Compute Ultra already, so keeping it charges nothing and credits nothing
		shell.confirm(t, ctx, "Compute Ultra renews on "+end.Format("Jan 2, 2006")+"; nothing is charged today.", "compute", "plan", "ultra")
		renewsAt(9_999)
		if after := world.stripe.SubscriptionInvoices(subscriptionId); len(after) != 2 {
			t.Fatalf("undoing the move down billed the invoices %v", after)
		}
		requirePeriod(sidecar.ComputeTierUltra, endMs)
		world.requireGrants(ctx, laptop, sidecar.ComputeMarketStripe, proGrant, movedUp)

		// he cancels on Stripe's page, and every screen says the plan is ending; keeping it after all renews it again,
		// says so before he answers, and charges and credits nothing
		stripeSays := func(ends bool) {
			t.Helper()
			event := world.stripe.Events().Last(userTierUpdatedEvent)
			for range 2 {
				if status, err := world.stripe.Events().Deliver(ctx, event.Id); err != nil || status != http.StatusOK {
					t.Fatalf("deliver Stripe's %s: HTTP %d, %v", userTierUpdatedEvent, status, err)
				}
			}
			if set := world.stripe.Subscription(subscriptionId)["cancel_at_period_end"]; set != ends {
				t.Fatalf("Stripe ends Sam's plan with its month: %v, want %t", set, ends)
			}
		}
		if err := world.stripe.EndSubscriptionAtPeriodEnd(subscriptionId, true); err != nil {
			t.Fatal(err)
		}
		stripeSays(true)
		if period := readUserTiers(t, laptop.app).Period; period == nil || period.Tier != sidecar.ComputeTierUltra.String() || period.State != "ending" || period.EndMs != endMs {
			t.Fatalf("Sam's laptop shows the cancelled plan as %+v", period)
		}
		shell.confirm(t, ctx, "Compute Ultra was cancelled and renews again on "+end.Format("Jan 2, 2006")+"; nothing is charged today.", "compute", "plan", "ultra")
		requirePeriod(sidecar.ComputeTierUltra, endMs)
		stripeSays(false)
		requirePeriod(sidecar.ComputeTierUltra, endMs)
		renewsAt(9_999)
		if after := world.stripe.SubscriptionInvoices(subscriptionId); len(after) != 2 {
			t.Fatalf("keeping the cancelled plan billed the invoices %v", after)
		}
		world.requireGrants(ctx, laptop, sidecar.ComputeMarketStripe, proGrant, movedUp)

		// and down for good
		shell.confirm(t, ctx, down, "compute", "plan", "pro")
		renewsAt(2_999)
		if after := world.stripe.SubscriptionInvoices(subscriptionId); len(after) != 2 {
			t.Fatalf("moving down billed the invoices %v", after)
		}
		requirePeriod(sidecar.ComputeTierUltra, endMs)
		world.requireGrants(ctx, laptop, sidecar.ComputeMarketStripe, proGrant, movedUp)

		// at the renewal the month is Compute Pro's, billed and granted as such
		world.storeClock.Advance(end.Sub(world.storeClock.Now()) + time.Second)
		world.clock.AdvanceTo(end.Add(time.Second))
		renewed, err := world.stripe.RenewSubscription(subscriptionId)
		if err != nil {
			t.Fatal(err)
		}
		if err := world.deliverStripeObject(ctx, userTierPaidEvent, renewed); err != nil {
			t.Fatal(err)
		}
		if charged := world.stripeInvoicePaid(renewed); charged != 2_999 {
			t.Fatalf("the renewal charged %d cents", charged)
		}
		requirePeriod(sidecar.ComputeTierPro, world.stripePeriodEndMs(subscriptionId))
		world.requireGrants(ctx, laptop, sidecar.ComputeMarketStripe, proGrant, movedUp, proGrant)
		world.requirePlanPro(ctx, t, sam)
		if opened := world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 0 {
			t.Fatalf("Sam's changes of plan opened %d checkouts", opened)
		}
		world.checkpoint(ctx, userTierUpgradeBack, sam)
	})
}

// The app reports a purchase it already reported, now with its own device's credential, as an app whose device runs does.
func (self *userTierStore) reportFrom(device *userTierDevice, transaction *computetest.FakeAppleTransaction) {
	t := self.world.t
	t.Helper()
	network, api := device.person.network, self.space.GetApi()
	previous := api.GetByJwt()
	defer api.SetByJwt(previous)
	// the app's own client, which its sidecar's client may be a child of
	boundId := server.Id(device.core.Identity().ClientId)
	var clientId server.Id
	var deviceId *server.Id
	server.Db(t.Context(), func(conn server.PgConn) {
		result, err := conn.Query(t.Context(), `
			SELECT app.client_id, app.device_id FROM network_client bound
			INNER JOIN network_client app ON app.client_id = coalesce(bound.source_client_id, bound.client_id)
			WHERE bound.client_id = $1 AND app.network_id = $2 AND app.active
		`, boundId, network.NetworkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&clientId, &deviceId))
			}
		})
	})
	if deviceId == nil {
		t.Fatalf("%s's client %s has no device in its network", device.name, boundId)
	}
	owner := session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false)
	api.SetByJwt(owner.Client(*deviceId, clientId).Testing_Sign())
	report, err := self.report(device, transaction)
	if err != nil || report.Status != controller.VerifyPurchaseStatusAlreadyCredited || report.Finalize != sdk.SidecarComputeFinalizeFinish {
		t.Fatalf("%s's own report was answered %+v, %v", device.name, report, err)
	}
}

// The person names the network's devices, in their order, in the config each of them follows.
func (self *userTierPerson) nameDevices(ctx context.Context, t testing.TB, names ...string) {
	t.Helper()
	table := &protocol.ConfigNameTable{}
	for index, device := range self.devices {
		table.Names = append(table.Names, &protocol.ConfigName{SidecarId: device.core.Identity().SidecarId.Bytes(), Name: names[index]})
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := saveWorldBase(ctx, DefaultWorldSettings().RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		return self.network.Owner().Follower().Client().ConfirmedWriter().SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, encoded)
		})
	})
	if err != nil {
		t.Fatalf("name the devices: %v", err)
	}
	for _, device := range self.devices {
		if _, err := device.device.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			t.Fatalf("%s's config names: %v", device.name, err)
		}
	}
}

// The app's plan is the App Store's, for the transaction's own period.
func (self *userTierSheets) requireStorePeriod(device *userTierDevice, tier sidecar.ComputeTier, state string, transaction *computetest.FakeAppleTransaction) *sidecar.ComputeTiers {
	t := self.t
	t.Helper()
	plans := readUserTiers(t, device.app)
	if period := plans.Period; period == nil || period.Tier != tier.String() || period.State != state || period.Market != "app_store" ||
		period.EndMs != transaction.ExpiresDate.UnixMilli() {
		t.Fatalf("%s shows the period %+v, want %s, %s, to %d", device.name, plans.Period, tier.Name(), state, transaction.ExpiresDate.UnixMilli())
	}
	return plans
}

// What an invoice was paid, in cents.
func (self *userTierSheets) stripeInvoicePaid(invoiceId string) int64 {
	t := self.t
	t.Helper()
	encoded, err := json.Marshal(self.stripe.Invoice(invoiceId))
	if err != nil {
		t.Fatal(err)
	}
	invoice := struct {
		Status     string `json:"status"`
		AmountPaid int64  `json:"amount_paid"`
	}{}
	if err := json.Unmarshal(encoded, &invoice); err != nil || invoice.Status != "paid" {
		t.Fatalf("Stripe holds the invoice %s, %v", encoded, err)
	}
	return invoice.AmountPaid
}

// When the server moved the subscription, as it told Stripe.
func (self *userTierSheets) stripeTierChangeMs(subscriptionId string) int64 {
	t := self.t
	t.Helper()
	encoded, err := json.Marshal(self.stripe.Subscription(subscriptionId)["metadata"])
	if err != nil {
		t.Fatal(err)
	}
	metadata := map[string]string{}
	if err := json.Unmarshal(encoded, &metadata); err != nil {
		t.Fatalf("read the subscription's metadata %s: %v", encoded, err)
	}
	changedMs, err := strconv.ParseInt(metadata["compute_tier_change_ms"], 10, 64)
	if err != nil {
		t.Fatalf("the subscription records no change in %v", metadata)
	}
	return changedMs
}
