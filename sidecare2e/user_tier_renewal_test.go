//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-3: a spent plan on each build of the app, which sells credits or says when they renew.

package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

const (
	userTierRenewalRefused = "the refusals at Compute Ultra"
	userTierRenewalBought  = "credits bought from the sheet"
)

// A build the person may run the app from: how it reached the device, as the app names itself to api, and the
// storefront its store reports. The app passes both with the refusal, and the core decides from them what the device
// may buy.
type userTierBuild struct {
	name         string
	distribution string
	storefront   string
	// what §48.7's list says of it, which the app is not asked
	sells bool
}

// The builds the cases' people run.
var (
	userTierDirectMac    = &userTierBuild{name: "the Mac's direct build", distribution: sdk.ClientDistributionMacDirect, sells: true}
	userTierLinux        = &userTierBuild{name: "Linux", distribution: sdk.ClientDistributionLinux, sells: true}
	userTierGithubPhone  = &userTierBuild{name: "Android from GitHub or F-Droid", distribution: sdk.ClientDistributionAndroidDirect, sells: true}
	userTierUsIphone     = &userTierBuild{name: "the App Store in the United States", distribution: sdk.ClientDistributionAppStore, storefront: "USA", sells: true}
	userTierGermanIphone = &userTierBuild{name: "the App Store in Germany", distribution: sdk.ClientDistributionAppStore, storefront: "DEU"}
	userTierPlayPhone    = &userTierBuild{name: "Google Play", distribution: sdk.ClientDistributionPlay, storefront: "US"}
	userTierWeb          = &userTierBuild{name: "ur.io", distribution: sdk.ClientDistributionWeb, sells: true}
)

// §48.7's list, whole: a build that takes Stripe and crypto for Pro today sells credits, and a store's build only
// where its store allows a link to web checkout, which is the App Store in the United States alone.
func userTierBuilds() []*userTierBuild {
	return []*userTierBuild{
		userTierDirectMac, userTierLinux, userTierGithubPhone, userTierUsIphone, userTierGermanIphone, userTierPlayPhone, userTierWeb,
		{name: "Windows", distribution: sdk.ClientDistributionWindows, sells: true},
		{name: "Linux's AppImage", distribution: sdk.ClientDistributionLinuxAppimage, sells: true},
		{name: "Linux's Flatpak", distribution: sdk.ClientDistributionLinuxFlatpak, sells: true},
		{name: "Android from the Solana dapp store", distribution: sdk.ClientDistributionSolanaDapp, sells: true},
		{name: "Android from the Ethos dapp store", distribution: sdk.ClientDistributionEthosDapp, sells: true},
	}
}

// TIER-3. Dana's Compute Ultra is spent. Where her build sells credits the refusal offers them; elsewhere it says when
// her 70 credits renew and sells nothing.
func runUserTierRenewal(t *testing.T) {
	runUserTierSheets(t, "TIER-3", []string{userTierRenewalRefused, userTierRenewalBought}, func(ctx context.Context, world *userTierSheets) {
		t := world.t
		world.publishCatalog(ctx)
		dana := world.open(ctx, "dana-tier3", "Dana's Mac", "Dana's iPhone", "Dana's Android phone")
		mac, iphone, android := dana.devices[0], dana.devices[1], dana.devices[2]
		world.endFixturePro(ctx, dana.networkId())

		// before Ultra the same builds are all offered a plan: what a build sells changes nothing below the top one
		for _, build := range userTierBuilds() {
			if sheet := openUserTierSheet(t, mac.app, sidecar.ComputeActionModel, build); sheet.Sheet != "tiers" || sheet.Plan != "pro" {
				t.Fatalf("with no plan %s shows %+v", build.name, sheet)
			}
		}

		subscriptionId := world.takePlan(ctx, mac, sidecar.ComputeTierUltra.String(), "dana-tier3", 0)
		if balance := readUserTierBalance(t, mac.app); balance.BalanceNanoUsd != 70*computeLedgerCredit || balance.AvailableNanoUsd != 70*computeLedgerCredit {
			t.Fatalf("Compute Ultra granted %+v, want 70 credits", balance)
		}
		plans := readUserTiers(t, mac.app)
		renewMs := world.stripePeriodEndMs(subscriptionId)
		if plans.Period == nil || plans.Period.Tier != "ultra" || plans.Period.Market != "stripe" || plans.Period.EndMs != renewMs {
			t.Fatalf("the plan sheet shows the period %+v, want Compute Ultra to %d", plans.Period, renewMs)
		}
		world.spendTo(ctx, mac, 0)

		// an agent's call is refused on each device, and each app is told once
		for _, device := range dana.devices {
			bot := device.openBot(ctx, t, "dana-agent-"+strings.ToLower(device.name[strings.LastIndex(device.name, " ")+1:]), directFixtureModel, nil)
			bot.prompt(ctx, t, "Summarize the synthetic inventory.")
			choice := bot.refusal(ctx, t)
			if strings.Contains(choice.Message, "compute credits each month") {
				t.Fatalf("at the top plan the refusal still offers one: %q", choice.Message)
			}
			device.requireNeeded(ctx, t, sidecar.ComputeActionModel)
			bot.answer(ctx, t, choice, "")
			if reason, _ := bot.settled(ctx, t); reason != sidecar.HarnessStopError {
				t.Fatalf("closing the choice on %s ended the run %q", device.name, reason)
			}
		}
		if calls := len(world.broker.provider.Calls()); calls != 0 {
			t.Fatalf("%d refused calls reached the provider", calls)
		}

		// the build and its storefront decide, on one network with one empty balance
		on := map[*userTierBuild]*userTierDevice{
			userTierUsIphone: iphone, userTierGermanIphone: iphone, userTierPlayPhone: android, userTierGithubPhone: android,
		}
		for _, build := range userTierBuilds() {
			device := on[build]
			if device == nil {
				device = mac
			}
			for _, action := range []string{sidecar.ComputeActionModel, sidecar.ComputeActionEnclave, sidecar.ComputeActionSearch} {
				sheet := openUserTierSheet(t, device.app, action, build)
				if build.sells {
					if sheet.Sheet != "credits" || sheet.Plan != "credits" || sheet.RenewMs != 0 {
						t.Fatalf("%s shows %+v for %s, want the credits sheet", build.name, sheet, action)
					}
					continue
				}
				// "Your 70 compute credits renew Jan 14", Not now, and nothing to buy
				if sheet.Sheet != "renewal" || sheet.ComputeCredits != 70 || sheet.RenewMs != renewMs {
					t.Fatalf("%s shows %+v for %s, want the renewal of 70 credits at %d", build.name, sheet, action, renewMs)
				}
			}
			world.requireStoreProducts(device)
		}
		world.checkpoint(ctx, userTierRenewalRefused, dana)

		// the smallest purchase is the one chosen, on the Mac and from the iPhone's link: the same page of ours, once each
		sessions := world.stripe.RequestCount(userTierCheckoutRoute)
		for index, device := range []*userTierDevice{mac, iphone} {
			checkout := userTierCheckoutOf(t, device.app, 5)
			world.checkCharge(payUserTierCheckout(ctx, world.computeLedgerStripeFixture, checkout, "dana-tier3"), 5*computeLedgerCredit, 0)
			want := int64(index+1) * 5 * computeLedgerCredit
			for _, reader := range dana.devices {
				if balance := readUserTierBalance(t, reader.app); balance.BalanceNanoUsd != want {
					t.Fatalf("%s shows %+v after %s bought $5", reader.name, balance, device.name)
				}
			}
		}
		if opened := world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 2 {
			t.Fatalf("two purchases opened %d checkouts", opened)
		}
		// credits leave the plan and its renewal as they were
		if after := readUserTiers(t, android.app); after.Period == nil || *after.Period != *plans.Period {
			t.Fatalf("buying credits moved the plan from %+v to %+v", plans.Period, after.Period)
		}
		// the agent goes on from them
		world.broker.provider.Script(directFixtureTurn())
		bot := mac.openBot(ctx, t, "dana-agent-again", directFixtureModel, nil)
		bot.prompt(ctx, t, "Summarize the synthetic inventory.")
		if reason, message := bot.settled(ctx, t); reason != sidecar.HarnessStopEnded {
			t.Fatalf("with credits the agent's run ended %q: %s", reason, message)
		}
		call := world.broker.keptDirectCall(mac.caller, 1)
		world.broker.settleReceipt(ctx, call)
		world.broker.checkDirectSettlement(ctx, mac.caller, call, directFixtureCharge, 0, 1)
		world.checkpoint(ctx, userTierRenewalBought, dana)
	})
}

// The end of the paid period as Stripe holds it.
func (self *userTierSheets) stripePeriodEndMs(subscriptionId string) int64 {
	self.t.Helper()
	_, endMs := self.stripePeriodMs(subscriptionId)
	return endMs
}

// The start and end of the month Stripe holds for subscriptionId, in Unix milliseconds.
func (self *userTierSheets) stripePeriodMs(subscriptionId string) (startMs int64, endMs int64) {
	self.t.Helper()
	items, _ := self.stripe.Subscription(subscriptionId)["items"].(map[string]any)
	data, _ := items["data"].([]any)
	if len(data) != 1 {
		self.t.Fatalf("Stripe holds no subscription %s", subscriptionId)
	}
	item, _ := data[0].(map[string]any)
	start, _ := item["current_period_start"].(int64)
	end, _ := item["current_period_end"].(int64)
	if start <= 0 || end <= start {
		self.t.Fatalf("Stripe's subscription has the period %v to %v", item["current_period_start"], item["current_period_end"])
	}
	return start * 1000, end * 1000
}

// What a store build is given to sell: three monthly subscriptions, each a plan, and no product for credits, a year or
// a coin. The server credits those ids alone, whatever a store reports.
func (self *userTierSheets) requireStoreProducts(device *userTierDevice) {
	t := self.t
	t.Helper()
	listed := map[string][]string{}
	for _, plan := range readUserTiers(t, device.app).Plans {
		for store, productId := range map[string]string{"App Store": plan.AppStoreProductId, "Google Play": plan.PlayProductId} {
			if productId == "" {
				continue
			}
			if plan.Tier == "" || plan.YearNanoUsd != 0 || plan.MonthNanoUsd <= 0 {
				t.Fatalf("%s sells %s for %+v", store, productId, plan)
			}
			listed[store] = append(listed[store], productId)
		}
	}
	sold := []string{}
	for _, product := range sidecar.ComputeStoreProducts(nil) {
		if !product.Monthly || !product.IncludesPro {
			t.Fatalf("the server credits the product %+v", product)
		}
		sold = append(sold, product.ProductId)
	}
	for _, store := range []string{"App Store", "Google Play"} {
		if len(sold) != 3 || !slices.Equal(listed[store], sold) {
			t.Fatalf("%s is given %v to sell, and the server credits %v", store, listed[store], sold)
		}
	}
}
