//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-1: a person with no compute plan meets three things the balance cannot cover.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTierNoPlanRefused = "a remote model at forty cents"
	userTierNoPlanLocal   = "a local model and a search with no balance"
	userTierNoPlanBought  = "Compute Mini bought for an enclave"
	userTierNoPlanGoesOn  = "the enclave and the model call"
	userTierNoPlanRaced   = "a store's notice racing the app's report"

	// forty cents, under what one call to the fixture's model holds
	userTierNoPlanCredit = 400_000_000
	// Pro's own monthly price at Stripe, in cents
	userTierCardProCents = 500
)

// TIER-1. Dana has Pro by card, no compute plan and forty cents. A remote model, a web search and an enclave each open
// the plans with the smallest that covers it chosen; the one she buys lets both actions go on.
func runUserTierNoPlan(t *testing.T) {
	top := t
	var space *sdk.NetworkSpace
	runUserTierSheetsOn(t, "TIER-1", []string{
		userTierNoPlanRefused, userTierNoPlanLocal, userTierNoPlanBought, userTierNoPlanGoesOn, userTierNoPlanRaced,
	}, userTierStoreWorld(&space), func(ctx context.Context, world *userTierSheets) {
		t := world.t
		defer world.openProStripe()()
		executable := buildUserGatewayUr(top)
		localName := computetest.ScriptedModelDefaultName
		const message, question = "Plan the synthetic open day.", "Find the synthetic observatory's hours."
		local := newUserBotFileModel(t, append(userTierSearchTurns(localName, question),
			userBot4Turn(localName, message, "Three talks and a tour.")))
		sidecar.UseInferReleaseManifestForTest(t, local.Manifest())
		search := world.startSearch(ctx)
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			policy.Search = search.policyLine()
			// a launch on Cathedral needs the disclosure's second version
			for index, disclosure := range policy.Disclosures {
				if disclosure.Id == userTierEnclaveDisclosure {
					policy.Disclosures[index] = world.broker.fakePolicy.Disclosure(disclosure.Id, 2, world.broker.clock.Now())
				}
			}
		})
		world.publishCatalog(ctx)

		dana := world.open(ctx, "dana-tier1", "Dana's Mac", "Dana's iPhone")
		mac, iphone := dana.devices[0], dana.devices[1]
		search.install(ctx, mac)
		enclaves := world.openEnclaves(ctx, dana)
		if err := mac.core.SetInferLocalEngine(local); err != nil {
			t.Fatal(err)
		}
		// the card's Pro is her only one
		world.endFixturePro(ctx, dana.networkId())
		world.requirePlans(mac, "community")
		cardPro := world.addCardPro(ctx, dana.networkId(), "dana-tier1")
		world.paidLot(ctx, dana.networkId(), userTierNoPlanCredit)
		for _, device := range dana.devices {
			world.requirePlans(device, "network_pro")
		}
		terminal := newUserPay2Cli(t, ctx, executable, mac.core)
		requireUserTierRows(ctx, t, terminal, 1)

		// on the phone, a remote model costs more than she has
		bot := iphone.openBot(ctx, t, "dana-bot", directFixtureModel, nil)
		bot.prompt(ctx, t, message)
		choice := bot.refusal(ctx, t)
		if !strings.Contains(choice.Message, userTierProLine) {
			t.Fatalf("the refusal's line is %q", choice.Message)
		}
		iphone.requireNeeded(ctx, t, sidecar.ComputeActionModel)
		if sheet := openUserTierSheet(t, iphone.app, sidecar.ComputeActionModel, userTierUsIphone); sheet.Sheet != "tiers" || sheet.Plan != "pro" {
			t.Fatalf("Dana's phone shows %+v, want the plans with Compute Pro chosen", sheet)
		}
		// she closes it, and the same day the same question is refused with the line alone, which she leaves open
		if err := iphone.app.Compute().NotNow(sidecar.ComputeActionModel); err != nil {
			t.Fatalf("Not now: %v", err)
		}
		bot.dismiss(ctx, t, choice)
		bot.prompt(ctx, t, message)
		choice = bot.refusal(ctx, t)
		if !strings.Contains(choice.Message, userTierProLine) {
			t.Fatalf("within the day the refusal's line is %q", choice.Message)
		}
		iphone.requireNotNeeded(ctx, t, sidecar.ComputeActionSearch)
		// the phone's purchase is its store's: the plans alone, by the month
		world.requireStoreProducts(iphone)
		mac.requireNoPlanForAgents(ctx, t)
		world.checkpoint(ctx, userTierNoPlanRefused, dana)

		// the forty cents go too, and a local model answers the same question
		world.spendTo(ctx, mac, 0)
		chat := mac.openBot(ctx, t, "dana-local", localName, nil, sidecar.WebSearchToolName)
		chat.answered(ctx, t, message)
		mac.requireNotNeeded(ctx, t, sidecar.ComputeActionSearch)
		// it asks for a web search, which is not free
		chat.answered(ctx, t, question)
		asked := local.Calls()
		seen, err := json.Marshal(asked[len(asked)-1].Request)
		if err != nil {
			t.Fatal(err)
		}
		if len(asked) != 3 || !strings.Contains(string(seen), string(sidecar.WebSearchCodeInsufficientQuota)) {
			t.Fatalf("after %d local calls the model was given %s", len(asked), seen)
		}
		mac.requireNeeded(ctx, t, sidecar.ComputeActionSearch)
		if sheet := openUserTierSheet(t, mac.app, sidecar.ComputeActionSearch, userTierDirectMac); sheet.Sheet != "tiers" || sheet.Plan != "mini" {
			t.Fatalf("after the search Dana's Mac shows %+v, want the plans with Compute Mini chosen", sheet)
		}
		requireNoPlanText(t, "the model whose search was refused", string(seen))
		search.requireUnpaid()
		if balance := readUserTierBalance(t, mac.app); balance.BalanceNanoUsd != 0 || balance.HeldNanoUsd != 0 {
			t.Fatalf("a local answer and a refused search left %+v", balance)
		}
		if calls := len(world.broker.provider.Calls()); calls != 0 {
			t.Fatalf("the refused calls reached the provider %d times", calls)
		}
		world.checkpoint(ctx, userTierNoPlanLocal, dana)

		// on the Mac she starts an enclave, its first month set aside
		enclaves.acknowledge(ctx)
		if err := enclaves.start("dana-workbench"); err == nil || !strings.Contains(err.Error(), string(sidecar.InferErrorInsufficientQuota)) {
			t.Fatalf("an enclave with no balance answered %v", err)
		}
		mac.requireNeeded(ctx, t, sidecar.ComputeActionEnclave)
		if sheet := openUserTierSheet(t, mac.app, sidecar.ComputeActionEnclave, userTierDirectMac); sheet.Sheet != "tiers" || sheet.Plan != "mini" {
			t.Fatalf("Dana's Mac shows %+v, want the plans with Compute Mini chosen", sheet)
		}
		enclaves.requireMachines(ctx, 0)
		before := world.stripe.RequestCount(userTierCheckoutRoute)
		mini := world.takePlan(ctx, mac, sidecar.ComputeTierMini.String(), "dana-tier1", 0)
		if opened := world.stripe.RequestCount(userTierCheckoutRoute) - before; opened != 1 {
			t.Fatalf("taking Compute Mini opened %d checkouts", opened)
		}
		world.requireReplacedPro(ctx, dana, cardPro)
		grant := int64(0)
		for _, device := range dana.devices {
			plans := world.requirePlans(device, "mini")
			if plans.Period == nil || plans.Period.Market != "stripe" || plans.Period.State != "active" || plans.Period.EndMs != world.stripePeriodEndMs(mini) {
				t.Fatalf("%s shows the period %+v", device.name, plans.Period)
			}
			grant = plans.Plans[2].GrantNanoUsd
			if balance := readUserTierBalance(t, device.app); grant < 5*computeLedgerCredit || balance.BalanceNanoUsd != grant {
				t.Fatalf("%s shows %+v after one grant of %d", device.name, balance, grant)
			}
		}
		requireUserTierRows(ctx, t, terminal, 2)
		world.checkpoint(ctx, userTierNoPlanBought, dana)

		// the enclave starts, and the call the phone's Bot still asks about goes on, both from the grant
		if err := enclaves.start("dana-workbench"); err != nil {
			t.Fatalf("start the enclave on Compute Mini: %v", err)
		}
		enclaves.running(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS)
		enclaves.requireMachines(ctx, 1)
		reserved := readUserTierBalance(t, mac.app)
		// the month leaves the balance for the enclave's own reserve, so nothing else can spend it
		if reserved.BalanceNanoUsd != grant-userTierEnclaveMonth || reserved.HeldNanoUsd != userTierEnclaveInterval || len(reserved.Reserves) != 1 {
			t.Fatalf("the enclave's month leaves %+v of %d", reserved, grant)
		}
		if month := reserved.Reserves[0]; month.EnclaveId != enclaves.created || month.AmountNanoUsd != userTierEnclaveMonth || !month.Open || !month.Renew {
			t.Fatalf("the enclave's month is %+v", month)
		}
		world.broker.provider.Script(directFixtureTurn())
		bot.goesOn(ctx, t, choice)
		calls, _ := iphone.caller.keeps.snapshot()
		if len(calls) != 1 {
			t.Fatalf("the phone's call kept %d records", len(calls))
		}
		for range 2 {
			world.broker.settleReceipt(ctx, calls[0])
		}
		world.book(ctx, dana.networkId(), 1)
		if after := readUserTierBalance(t, iphone.app); after.BalanceNanoUsd != reserved.BalanceNanoUsd-directFixtureCharge || after.HeldNanoUsd != reserved.HeldNanoUsd {
			t.Fatalf("the call moved %+v to %+v", reserved, after)
		}
		iphone.requireNotNeeded(ctx, t, sidecar.ComputeActionSearch)
		if calls := len(world.broker.provider.Calls()); calls != 1 {
			t.Fatalf("one admitted call made %d provider calls", calls)
		}
		world.checkpoint(ctx, userTierNoPlanGoesOn, dana)

		// Sam takes the same plan on his iPhone, and its report meets the store's own notice at the API
		store := world.openStore(space)
		sam := world.open(ctx, "sam-tier1", "Sam's iPhone")
		phone := sam.devices[0]
		world.endFixturePro(ctx, sam.networkId())
		world.requirePlans(phone, "community")
		bought := store.subscribe(sam, sidecar.ComputeTierMini, 0)
		store.race(ctx, sam, phone, bought, userTierStoreSubscribed)
		if plans := world.requirePlans(phone, "mini"); plans.Period == nil || plans.Period.Market != "app_store" || plans.Period.EndMs != bought.ExpiresDate.UnixMilli() {
			t.Fatalf("Sam's iPhone shows the period %+v", plans.Period)
		}
		world.requireGrants(ctx, phone, sidecar.ComputeMarketAppStore, grant)
		if balance := readUserTierBalance(t, phone.app); balance.BalanceNanoUsd != grant {
			t.Fatalf("Sam's iPhone shows %+v after one purchase of %d", balance, grant)
		}
		world.requirePlanPro(ctx, t, sam)
		world.checkpoint(ctx, userTierNoPlanRaced, sam)
	})
}

// Closes a refusal's choice, which ends the run where it was.
func (self *userTierBot) dismiss(ctx context.Context, t testing.TB, choice *sidecar.HarnessUiRequest) {
	t.Helper()
	self.answer(ctx, t, choice, "")
	if reason, message := self.settled(ctx, t); reason != sidecar.HarnessStopError {
		t.Fatalf("closing the choice ended the run %q: %s", reason, message)
	}
}

// The sheet's six plans in their order, the network's own marked, each compute plan by the month with what it adds.
func (self *userTierSheets) requirePlans(device *userTierDevice, current string) *sidecar.ComputeTiers {
	t := self.t
	t.Helper()
	plans := readUserTiers(t, device.app)
	order := []string{}
	for _, plan := range plans.Plans {
		order = append(order, plan.Plan)
	}
	if !slices.Equal(order, []string{"community", "network_pro", "mini", "pro", "ultra", "team"}) {
		t.Fatalf("%s lists the plans %v", device.name, order)
	}
	for index, want := range []struct{ month, credits int64 }{{14_990_000_000, 5}, {29_990_000_000, 15}, {99_990_000_000, 70}} {
		plan := plans.Plans[index+2]
		if plan.Tier != plan.Plan || plan.MonthNanoUsd != want.month || plan.YearNanoUsd != 0 || plan.ComputeCredits != want.credits {
			t.Fatalf("%s sells %+v, want %d credits at %d a month", device.name, plan, want.credits, want.month)
		}
	}
	marked := plans.NetworkPlan
	if plans.Period != nil {
		marked = plans.Period.Tier
	}
	if marked != current {
		t.Fatalf("%s marks the plan %q, want %q", device.name, marked, current)
	}
	return plans
}

// What ur compute plan prints: the six plans in their order, the one in force marked and every other row starting with
// the two spaces of its place, each compute plan with its price and what it adds.
func requireUserTierRows(ctx context.Context, t testing.TB, terminal *userGatewayCli, current int) {
	t.Helper()
	output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "compute", "plan"))
	if err != nil {
		t.Fatalf("ur compute plan: %v\n%s", err, output)
	}
	// each compute plan includes Pro and so its storage with URnetwork (owner decisions 1341 and 1365; DESIGN-COMPUTE.md 48.4)
	storage := model.Pro().ProStorageByteCount()
	if storage <= 0 {
		t.Fatal("the world's Pro includes no storage with URnetwork, which the plans' lines name")
	}
	includes := fmt.Sprintf(", %s GB of storage with URnetwork", strconv.FormatFloat(math.Round(float64(storage)/1e8)/10, 'f', -1, 64))
	rows := strings.Split(strings.TrimRight(string(output), "\n"), "\n")
	for index, want := range []struct{ name, price, adds string }{
		{name: "Community"}, {name: "Pro"},
		{name: "Compute Mini", price: "$14.99 a month", adds: "Includes Pro, a mail enclave and 5 compute credits a month" + includes},
		{name: "Compute Pro", price: "$29.99 a month", adds: "Includes Pro, a mail enclave and 15 compute credits a month" + includes},
		{name: "Compute Ultra", price: "$99.99 a month", adds: "Includes Pro, a mail enclave and 70 compute credits a month" + includes},
		{name: "Team"},
	} {
		marker := "  "
		if index == current {
			marker = "* "
		}
		if len(rows) <= index || !strings.HasPrefix(rows[index], marker+want.name+" ") || !strings.Contains(rows[index], want.price) ||
			!strings.HasSuffix(rows[index], want.adds) || want.price != "" && strings.Contains(rows[index], "a year") {
			t.Fatalf("ur compute plan printed\n%s\nwant row %d to be %q with %+v", output, index, marker, want)
		}
	}
}

// Dana's Pro by card from Pro's own checkout, renewed about ten days ago, whose paid invoice Pro's own webhook credits.
// It names no payer, so Compute Mini opens a Checkout of its own instead of moving it.
func (self *userTierSheets) addCardPro(ctx context.Context, networkId sidecar.Id, card string) string {
	t := self.t
	t.Helper()
	form := url.Values{"metadata[network_id]": {networkId.String()}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.stripe.Url()+"/v1/customers", strings.NewReader(form.Encode()))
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
	if err := json.NewDecoder(response.Body).Decode(&customer); err != nil || response.StatusCode != http.StatusOK || customer.Id == "" {
		t.Fatalf("make Dana's Stripe customer: HTTP %d, %v", response.StatusCode, err)
	}
	const first, used = 30 * 24 * time.Hour, 10 * 24 * time.Hour
	self.storeClock.Advance(-first - used)
	subscriptionId, err := self.stripe.AddSubscription(customer.Id, "prod_pro", userTierCardProCents,
		map[string]string{"network_id": networkId.String()}, &computetest.FakeStripeCard{Label: card})
	self.storeClock.Advance(first)
	if err != nil {
		t.Fatal(err)
	}
	invoiceId, err := self.stripe.RenewSubscription(subscriptionId)
	self.storeClock.Advance(used)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.deliverStripeObject(ctx, userTierPaidEvent, invoiceId); err != nil {
		t.Fatalf("tell Pro of its paid month: %v", err)
	}
	return subscriptionId
}

// The compute plan took the card Pro's place: canceled at Stripe with its unused part given back and never billed
// again, and the network on Pro from the plan alone.
func (self *userTierSheets) requireReplacedPro(ctx context.Context, person *userTierPerson, subscriptionId string) {
	t := self.t
	t.Helper()
	credit, prorated, invoiced, canceled := self.stripe.SubscriptionCancelCredit(subscriptionId)
	if !canceled || !prorated || !invoiced || credit <= userTierCardProCents/2 || userTierCardProCents <= credit {
		t.Fatalf("Dana's card Pro: canceled %t, prorated %t, invoiced %t, %d cents back", canceled, prorated, invoiced, credit)
	}
	if invoices := self.stripe.SubscriptionInvoices(subscriptionId); len(invoices) != 1 {
		t.Fatalf("Dana's card Pro was billed %v beside Compute Mini", invoices)
	}
	self.requirePlanPro(ctx, t, person)
}
