//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAY-1 on Dana's laptop: the desktop app, ur, an MCP client and her Bot on the stock daemon.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Gives TestE2eUserPay1 its laptop, which only a build with these tags has.
func init() {
	newUserPay1Front = func(t *testing.T) *userPay1Front {
		if os.Getenv(nativePublicTlsBinaryEnv) == "" {
			return nil
		}
		binary, clientSettings, domain := userPayNativeHosts(t, "PAY-1's laptop")
		stores := computetest.DefaultFakeStoresSettings()
		// The released client opens Stripe's own Checkout page alone. Nothing dials it.
		stores.Stripe.CheckoutUrlBase = "https://" + sidecar.DefaultComputeClientSettings().CheckoutHosts[0] + "/c/pay/"
		var model *computetest.ScriptedModel
		newWorld := newUserPayDoorsWorld(clientSettings, domain)
		return &userPay1Front{
			stores: stores,
			newWorld: func(t testing.TB) *computeLedgerWorld {
				model = newUserPayBotModel(t)
				return newWorld(t)
			},
			open: func(ctx context.Context, world *computeLedgerStripeFixture, team *WorldTeam) userPay1Doors {
				// the plan sheet shows prices beside the plans
				world.publishTierCatalog(ctx)
				return &userPay1Laptop{
					userPayDoors: newUserPayDoors(ctx, world, binary, clientSettings, team.WorldNetwork, team.Owner.Root),
					world:        world, team: team, model: model,
				}
			},
		}
	}
}

// Dana's laptop: the desktop app, ur and an MCP client on the stock daemon, and Dana's Bot.
type userPay1Laptop struct {
	*userPayDoors
	world *computeLedgerStripeFixture
	team  *WorldTeam
	model *computetest.ScriptedModel
}

// Dana reads the tiers in the desktop app, then buys credits by card there.
func (self *userPay1Laptop) payByCard(ctx context.Context, credits int64) (string, error) {
	self.t.Helper()
	compute := self.app.Compute()
	answer, err := compute.Tiers()
	tiers := &sidecar.ComputeTiers{}
	self.appAnswer(answer, err, tiers)
	if !tiers.MayBuy || !tiers.SalesOpen || tiers.Review(sidecar.ComputeTierMini) == nil {
		self.t.Fatalf("the desktop app did not offer Dana Compute Mini and credits: %s", answer)
	}
	if answer, err := compute.BuyCredits(credits+1, "card"); err == nil {
		self.t.Fatalf("the desktop app sold credits off the $5 steps: %s", answer)
	}
	answer, err = compute.BuyCredits(credits, "card")
	checkout := &sidecar.ComputeCheckout{}
	self.appAnswer(answer, err, checkout)
	return self.world.payCheckoutUrl(ctx, checkout.Url, "integration-card")
}

// The desktop app's invoice in Monero, and the same open invoice printed by ur.
func (self *userPay1Laptop) coinInvoice(ctx context.Context, credits int64) *sidecar.ComputeInvoice {
	self.t.Helper()
	compute := self.app.Compute()
	if answer, err := compute.BuyCredits(credits+1, "crypto:xmr"); err == nil {
		self.t.Fatalf("the desktop app invoiced credits off the $5 steps: %s", answer)
	}
	answer, err := compute.BuyCredits(credits, "crypto:xmr")
	invoice := &sidecar.ComputeInvoice{}
	self.appAnswer(answer, err, invoice)
	printed := self.compute(ctx, "buy", strconv.FormatInt(credits, 10), "--crypto=xmr")
	for _, want := range []string{
		fmt.Sprintf("%d compute credits\n", credits),
		fmt.Sprintf("Send %s %s on %s to %s\n", invoice.Amount, invoice.Asset, invoice.Network, invoice.Address),
		invoice.NetworkWarning + "\n", invoice.Uri + "\n",
	} {
		if !strings.Contains(printed, want) {
			self.t.Fatalf("ur compute buy --crypto=xmr does not print the open invoice's %q:\n%s", want, printed)
		}
	}
	return invoice
}

// Every front door shows the balance, the spend, the charges and the statements that Dana's own device reads.
func (self *userPay1Laptop) checkWhereItWent(ctx context.Context, dana *sidecar.ComputeClient, months []string) {
	t := self.t
	t.Helper()
	balance, err := dana.Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	appBalance, cliBalance := &sidecar.ComputeBalance{}, &sidecar.ComputeBalance{}
	answer, err := self.app.Compute().Balance()
	self.appAnswer(answer, err, appBalance)
	self.computeJson(ctx, cliBalance, "status")
	for door, shown := range map[string]*sidecar.ComputeBalance{"the desktop app": appBalance, "ur compute status": cliBalance} {
		if shown.BalanceNanoUsd != balance.BalanceNanoUsd || shown.AvailableNanoUsd != balance.AvailableNanoUsd ||
			shown.HeldNanoUsd != balance.HeldNanoUsd || shown.State != balance.State || shown.Version != balance.Version {
			t.Fatalf("%s shows %+v, and Dana's device reads %+v", door, shown, balance)
		}
	}
	if printed, want := self.compute(ctx, "status"), "balance    "+sidecar.ComputeMoneyText(balance.BalanceNanoUsd)+", holds left out"; !strings.Contains(printed, want) {
		t.Fatalf("ur compute status does not print %q:\n%s", want, printed)
	}

	for _, by := range []sidecar.ComputeSpendBy{sidecar.ComputeSpendByNone, sidecar.ComputeSpendByMember} {
		spend := self.recentSpend(ctx, dana, by)
		request, args, mcpArgs := "", []string{"spend"}, map[string]any{}
		if by != sidecar.ComputeSpendByNone {
			request, args, mcpArgs = `{"by":"`+string(by)+`"}`, append(args, "--by="+string(by)), map[string]any{"by": string(by)}
		}
		appSpend, cliSpend := &sidecar.ComputeSpendView{}, &sidecar.ComputeSpendView{}
		answer, err := self.app.Compute().Spend(request)
		self.appAnswer(answer, err, appSpend)
		self.computeJson(ctx, cliSpend, args...)
		mcpSpend := &struct {
			Text string                    `json:"text"`
			View *sidecar.ComputeSpendView `json:"view"`
		}{}
		self.mcp(ctx, "compute_spend", mcpArgs, mcpSpend)
		self.sameJson("the desktop app's spend", appSpend, spend)
		self.sameJson("ur compute spend", cliSpend, spend)
		self.sameJson("MCP compute_spend", mcpSpend.View, spend)
		printed := self.compute(ctx, args...)
		for _, line := range spend.Lines {
			amount := sidecar.ComputeMoneyText(line.Total.AmountNanoUsd)
			if want := string(line.Service) + " ("; !strings.Contains(printed, want) || !strings.Contains(printed, amount+" in all") {
				t.Fatalf("ur compute spend does not print %s's %s:\n%s", line.Service, amount, printed)
			}
			if !strings.Contains(mcpSpend.Text, "total "+amount) {
				t.Fatalf("MCP compute_spend's text leaves out %s's %s:\n%s", line.Service, amount, mcpSpend.Text)
			}
		}
	}

	self.checkPlanBesideTheStores()

	charges, err := dana.Charges(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	cliCharges := &sidecar.ComputeChargesView{}
	self.computeJson(ctx, cliCharges, "charges")
	self.sameJson("ur compute charges", cliCharges, charges)
	for _, month := range months {
		statement, err := dana.Statement(ctx, month)
		if err != nil {
			t.Fatal(err)
		}
		cliStatement := &sidecar.ComputeStatementView{}
		self.computeJson(ctx, cliStatement, "statement", "--month="+month)
		self.sameJson("ur compute statement --month="+month, cliStatement, statement)
		printed := self.compute(ctx, "statement", "--month="+month)
		for _, lot := range statement.Lots {
			if want := "lot " + lot.LotId.String() + "  "; !strings.Contains(printed, want) {
				t.Fatalf("ur compute statement leaves out lot %s:\n%s", lot.LotId, printed)
			}
		}
		for _, month := range statement.Reserves {
			if want := sidecar.ComputeMoneyText(month.Reserve.ReturnedNanoUsd) + " returned"; !strings.Contains(printed, "month reserved ") || !strings.Contains(printed, want) {
				t.Fatalf("ur compute statement leaves out the reserved month's %s:\n%s", want, printed)
			}
		}
	}

	// An MCP client reads its own budget and whether the network can pay, never the balance.
	mcpBalance := map[string]json.RawMessage{}
	self.mcp(ctx, "compute_balance", map[string]any{}, &mcpBalance)
	figures := &sidecar.ComputeBalanceToolAnswer{}
	if err := json.Unmarshal(mcpBalance["balance"], figures); err != nil || figures.State != balance.State || !figures.CanPay {
		t.Fatalf("MCP compute_balance answered %s: %v", mcpBalance["balance"], err)
	}
	if text := string(mcpBalance["balance"]) + string(mcpBalance["text"]); strings.Contains(text, sidecar.ComputeMoneyText(balance.BalanceNanoUsd)) {
		t.Fatalf("MCP compute_balance told an agent the network's balance: %s", text)
	}
	self.askBot(ctx, dana)
}

// Dana's plan renews in a phone's store, and the desktop app sells her one all the same (DESIGN-COMPUTE 48.6, across
// markets): it opens one page to pay, the same one when she asks again, and until she pays, which she doesn't here, the
// store's plan stays the network's as it was, and so does the one her other phone's store sold beside it.
func (self *userPay1Laptop) checkPlanBesideTheStores() {
	t := self.t
	t.Helper()
	compute := self.app.Compute()
	read := func() *sidecar.ComputeTiers {
		answer, err := compute.Tiers()
		tiers := &sidecar.ComputeTiers{}
		self.appAnswer(answer, err, tiers)
		return tiers
	}
	before := read()
	if before.Period == nil || before.Period.Market != "app_store" && before.Period.Market != "google_play" {
		t.Fatalf("the desktop app does not show the plan a phone's store sold: %+v", before.Period)
	}
	sessions := self.world.stripe.RequestCount(userTierCheckoutRoute)
	page, err := compute.Subscribe("mini")
	if err != nil || !strings.HasPrefix(page, self.world.checkoutUrlBase) {
		t.Fatalf("the desktop app opened no page to pay for a plan beside the store's: %q, %v", page, err)
	}
	if opened := self.world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 1 {
		t.Fatalf("the desktop app's one page opened %d Stripe checkouts", opened)
	}
	after := read()
	if !reflect.DeepEqual(before.Period, after.Period) || !reflect.DeepEqual(before.OtherPlan, after.OtherPlan) {
		t.Fatalf("a page nobody paid changed the plan: before %+v beside %+v, after %+v beside %+v",
			before.Period, before.OtherPlan, after.Period, after.OtherPlan)
	}
	if again, err := compute.Subscribe("mini"); err != nil || again != page {
		t.Fatalf("the desktop app opened a second page to pay for one plan: %q after %q, %v", again, page, err)
	}
}

// The 30 UTC days that every screen and tool shows, as Dana's device reads them: the days that the charges were checked
// against, since the device asks for 30 of them everywhere (DESIGN-COMPUTE 9.13, Q-UI-13).
func (self *userPay1Laptop) recentSpend(ctx context.Context, dana *sidecar.ComputeClient, by sidecar.ComputeSpendBy) *sidecar.ComputeSpendView {
	t := self.t
	t.Helper()
	const dayCount = 30
	checked, err := dana.Spend(ctx, by)
	if err != nil {
		t.Fatal(err)
	}
	recent := &sidecar.ComputeSpendView{}
	answer, err := dana.SpendRecentJSON(ctx, by)
	if err != nil {
		t.Fatalf("the 30 days Dana's device reads: %v", err)
	}
	if err := json.Unmarshal([]byte(answer), recent); err != nil {
		t.Fatalf("Dana's device read %s: %v", answer, err)
	}
	if len(checked.Days) != dayCount || len(recent.Days) != dayCount {
		t.Fatalf("Dana's device reads %d days, and %d of those that the charges were checked against", len(recent.Days), len(checked.Days))
	}
	requireDays := func(figures []*sidecar.ComputeSpendFigures) {
		t.Helper()
		if len(figures) != dayCount {
			t.Fatalf("%d of %d days have figures", len(figures), dayCount)
		}
	}
	requireDays(recent.AllDays)
	for _, line := range recent.Lines {
		requireDays(line.Days)
		for _, view := range line.Rows {
			requireDays(view.Row.Days)
		}
	}
	self.sameJson("the 30 days", recent, checked)
	return recent
}

// Dana asks the Bot where the credits went. Its model gets the view Dana's screen shows.
func (self *userPay1Laptop) askBot(ctx context.Context, dana *sidecar.ComputeClient) {
	t := self.t
	t.Helper()
	bot := newUserPayBot(ctx, t, self.team.WorldNetwork, self.model)
	agent := bot.agent(ctx, "dana-bot", "compute_spend")
	defer agent.Close()
	spend := self.recentSpend(ctx, dana, sidecar.ComputeSpendByMember)
	got := bot.ask(ctx, agent, "where did my credits go?", "pay1-spend", "compute_spend", `{"by":"member"}`, "Most of it went to models.")
	if want := sidecar.ComputeSpendViewModelText(spend); got != want {
		t.Fatalf("the Bot's model was told:\n%s\nand Dana's screen shows:\n%s", got, want)
	}
	checkUserPayPrivacy(t, self.world.World, nil, "where did my credits go?", "Most of it went to models.")
}

// Fails unless got and want are one JSON value.
func (self *userPay1Laptop) sameJson(door string, got, want any) {
	self.t.Helper()
	values := []any{}
	for _, value := range []any{got, want} {
		encoded, err := json.Marshal(value)
		if err != nil {
			self.t.Fatal(err)
		}
		var decoded any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			self.t.Fatal(err)
		}
		values = append(values, decoded)
	}
	if !reflect.DeepEqual(values[0], values[1]) {
		gotJson, _ := json.Marshal(values[0])
		wantJson, _ := json.Marshal(values[1])
		self.t.Fatalf("%s differs from what Dana's device reads:\n%s\n%s", door, gotJson, wantJson)
	}
}
