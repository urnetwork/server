//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How the TIER cases read a plan sheet, a balance and the credits on sale: through the SDK, as the person's app does.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTierCheckoutRoute = "POST /v1/checkout/sessions"
	userTierCaptureRoute  = "POST /v1/payment_intents/{id}/capture"

	userTierCreditsBought  = "the $5, $35 and $10 purchases"
	userTierCreditsRefused = "the amounts credits are not sold in"
	userTierCreditsLimited = "a new payer's limits"
	userTierCreditsCapped  = "the balance cap"
)

// The SDK the person's app runs, over the enrolled device's own core.
func newUserTierApp(ctx context.Context, t testing.TB, device *sidecart3.T3Device) *sdk.Sidecar {
	t.Helper()
	return net6SdkApp(t, ctx, device.Sidecar(), slices.Concat(sidecar.DaemonComputeMethods(nil), sidecar.DaemonInferMethods(nil)))
}

// The plan sheet's data as the app reads it.
func readUserTiers(t testing.TB, app *sdk.Sidecar) *sidecar.ComputeTiers {
	t.Helper()
	text, err := app.Compute().Tiers()
	if err != nil {
		t.Fatalf("read the plans: %v", err)
	}
	tiers := &sidecar.ComputeTiers{}
	if err := json.Unmarshal([]byte(text), tiers); err != nil || len(tiers.Plans) == 0 {
		t.Fatalf("read the plans from %q: %v", text, err)
	}
	return tiers
}

// The balance line as the app reads it.
func readUserTierBalance(t testing.TB, app *sdk.Sidecar) *sidecar.ComputeBalance {
	t.Helper()
	text, err := app.Compute().Balance()
	if err != nil {
		t.Fatalf("read the balance: %v", err)
	}
	balance := &sidecar.ComputeBalance{}
	if err := json.Unmarshal([]byte(text), balance); err != nil || balance.State == "" {
		t.Fatalf("read the balance from %q: %v", text, err)
	}
	return balance
}

// The sheet the app opens for a refused action. The app says which build it is and its store's storefront, from which
// the core decides whether the device can buy credits and may link to web checkout (§48.7); everything else is the
// network's.
func openUserTierSheet(t testing.TB, app *sdk.Sidecar, action string, build *userTierBuild) *sidecar.ComputeUpsell {
	t.Helper()
	request, err := json.Marshal(&sidecar.ComputeAction{
		Action: action, Reason: "balance", Distribution: build.distribution, Storefront: build.storefront,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := app.Compute().Upsell(string(request))
	if err != nil {
		t.Fatalf("open the sheet for %s: %v", request, err)
	}
	// a refused read of the plans answers with its own word, which is no sheet
	sheet := &sidecar.ComputeUpsell{}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(sheet); err != nil || sheet.Sheet == "" {
		t.Fatalf("read the sheet for %s from %q: %v", request, text, err)
	}
	return sheet
}

// The hosted page the app opens to buy usd credits by card.
func userTierCheckoutOf(t testing.TB, app *sdk.Sidecar, usd int64) string {
	t.Helper()
	text, err := app.Compute().BuyCredits(usd, "card")
	if err != nil {
		t.Fatalf("buy $%d of credits: %v", usd, err)
	}
	checkout := &sidecar.ComputeCheckout{}
	if err := json.Unmarshal([]byte(text), checkout); err != nil || checkout.Url == "" {
		t.Fatalf("read the checkout %q: %v", text, err)
	}
	return checkout.Url
}

// The person pays on the hosted page with one card. Every signed event Stripe sends is delivered twice.
func payUserTierCheckout(ctx context.Context, world *computeLedgerStripeFixture, checkoutUrl, card string) string {
	t := world.t
	t.Helper()
	sessionId, ok := strings.CutPrefix(checkoutUrl, world.checkoutUrlBase)
	if !ok || sessionId == "" {
		t.Fatalf("%q is no page of URnetwork's own checkout", checkoutUrl)
	}
	intentId, err := world.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: card})
	if err != nil {
		t.Fatalf("pay the checkout: %v", err)
	}
	for _, event := range []struct{ kind, objectId string }{
		{"payment_intent.amount_capturable_updated", intentId}, {"payment_intent.succeeded", intentId}, {"checkout.session.completed", sessionId},
	} {
		if err := world.deliverStripeObject(ctx, event.kind, event.objectId); err != nil {
			t.Fatal(err)
		}
	}
	return intentId
}

// TIER-5. Dana buys on ur.io for acme and Sam at his laptop's terminal; the amounts credits are not sold in, a new
// payer's limits, the day's and the cap each stop a purchase before money moves, and Cleo asks her admin.
func runUserTierCredits(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserTierSheetQualification(t, "TIER-5",
		userTierCreditsBought, userTierCreditsRefused, userTierCreditsLimited, userTierCreditsCapped)
	top, closing := t, newTierClose(t, "TIER-5", true)
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, func(t testing.TB) *computeLedgerWorld {
		return newTierLedgerWorld(t, closing)
	}, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		executable := buildUserGatewayUr(top)
		publishEnclaveFixtureCatalog(ctx, world)
		team, cleoDevice := addUserTierTeam(ctx, world, "acme-tier5")
		closing.tierNote(ctx, t, team.WorldNetwork)
		danaDevice := team.Owner.Devices()[0]
		samDevice := world.buyer(ctx, "sam-tier5").Owner()
		for _, device := range []*sidecart3.T3Device{danaDevice, samDevice} {
			networkId := device.Sidecar().Identity().NetworkId
			computeledger.RegisterComputeSpendableService("tier5-"+networkId.String(), computeLedgerStripeBuyer{networkId: networkId})
		}
		dana, sam := world.client(danaDevice), world.client(samDevice)
		danaWeb, cleoApp := newUserTierApp(ctx, t, danaDevice), newUserTierApp(ctx, t, cleoDevice)
		terminal := newUserPay2Cli(t, ctx, executable, samDevice.Sidecar())
		ur := func(args ...string) (string, error) {
			output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, args...))
			return string(output), err
		}

		// Dana buys $5, then $35, on ur.io; Sam buys $10 with ur compute buy 10
		for _, usd := range []int64{5, 35} {
			world.checkCharge(payUserTierCheckout(ctx, world, userTierCheckoutOf(t, danaWeb, usd), "dana-tier5"), usd*computeLedgerCredit, 0)
		}
		output, err := ur("compute", "buy", "10")
		if err != nil {
			t.Fatalf("ur compute buy 10: %v\n%s", err, output)
		}
		samIntent := payUserTierCheckout(ctx, world, userTierPrintedCheckout(t, output), "sam-tier5")
		world.checkCharge(samIntent, 10*computeLedgerCredit, 0)
		requireUserTierLots(ctx, t, world, dana, 5, 35)
		requireUserTierLots(ctx, t, world, sam, 10)
		if balance := readUserTierBalance(t, danaWeb); balance.AvailableNanoUsd != 40*computeLedgerCredit || balance.HeldNanoUsd != 0 {
			t.Fatalf("ur.io shows %+v after $5 and $35", balance)
		}
		qualification.checkpoint(ctx, world.computeLedgerWorld, userTierCreditsBought, dana, nil)

		// $12, $0 and $505: no checkout opens, and the refusal names the steps and the most a purchase takes
		sessions := world.stripe.RequestCount(userTierCheckoutRoute)
		for _, usd := range []int64{12, 0, 505} {
			output, err := ur("compute", "buy", fmt.Sprint(usd))
			if err == nil || !strings.Contains(output, "$5 steps") || !strings.Contains(output, "$500") {
				t.Fatalf("ur compute buy %d answered %q, %v", usd, output, err)
			}
			if text, err := danaWeb.Compute().BuyCredits(usd, "card"); err == nil || text != "" {
				t.Fatalf("ur.io opened a checkout for $%d: %q", usd, text)
			}
			// a client that skips its own check is refused by the route
			status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/compute/checkout", samDevice.Bearer(), &sidecar.ComputeCheckoutArgs{Credits: usd})
			if err != nil || status != http.StatusBadRequest || bytes.Contains(body, []byte("url")) {
				t.Fatalf("the checkout route answered HTTP %d %q for $%d: %v", status, body, usd, err)
			}
		}
		if opened := world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 0 {
			t.Fatalf("%d checkouts opened for amounts credits are not sold in", opened)
		}

		// Cleo may not buy for acme: she asks, and Dana sees who asked for what
		if sheet := openUserTierSheet(t, cleoApp, sidecar.ComputeActionModel, userTierDirectMac); sheet.Sheet != "request" {
			t.Fatalf("Cleo's sheet is %+v, want Ask your admin", sheet)
		}
		text, err := cleoApp.Compute().BuyCredits(5, "card")
		if code := tierRailRefusal(t, "Cleo's purchase", text, err); code != "may_not_buy" {
			t.Fatalf("Cleo's purchase was refused as %q", code)
		}
		if _, err := world.client(cleoDevice).Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: 5}); err == nil {
			t.Fatal("the checkout route sold Cleo credits")
		} else {
			requireComputeRefusal(t, err, http.StatusForbidden, "may_not_buy")
		}
		if err := cleoApp.Compute().Request(sidecar.ComputeActionModel); err != nil {
			t.Fatalf("Cleo asks her admin: %v", err)
		}
		requests := readUserTiers(t, danaWeb).Requests
		if len(requests) != 1 || requests[0].Action != sidecar.ComputeActionModel || requests[0].MemberId != cleoDevice.MemberId.String() {
			t.Fatalf("Dana sees the requests %+v, want Cleo's one", requests)
		}
		if opened := world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 0 {
			t.Fatalf("Cleo's refusals opened %d checkouts", opened)
		}
		qualification.checkpoint(ctx, world.computeLedgerWorld, userTierCreditsRefused, dana, nil)

		// Sam's network and card are new: $100 in its first UTC day and $200 in its first 7
		buy := func(usd int64) {
			t.Helper()
			checkout, err := sam.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: usd})
			if err != nil {
				t.Fatalf("Sam buys $%d: %v", usd, err)
			}
			world.checkCharge(payUserTierCheckout(ctx, world, checkout.Url, "sam-tier5"), usd*computeLedgerCredit, 0)
		}
		says := map[string]string{"daily_limit": "This network can't add more credit today. Try again tomorrow.",
			"balance_cap": "The balance is at its limit, so no more credit can be added."}
		refuse := func(usd int64, code string) {
			t.Helper()
			sessions := world.stripe.RequestCount(userTierCheckoutRoute)
			output, err := ur("compute", "buy", fmt.Sprint(usd))
			if err == nil || !strings.Contains(output, "refused: "+says[code]) {
				t.Fatalf("ur compute buy %d answered %q, %v, want %s", usd, output, err, code)
			}
			if opened := world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 0 {
				t.Fatalf("%s left %d checkouts open", code, opened)
			}
		}
		// The card is known only on Stripe's page. One past its limits is let go there: nothing captured, nothing
		// credited, whichever network it pays for.
		refuseCard := func(usd int64) {
			t.Helper()
			captures, before := world.stripe.RequestCount(userTierCaptureRoute), readUserTierBalance(t, danaWeb)
			checkout, err := dana.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: usd})
			if err != nil {
				t.Fatalf("open acme's checkout for Sam's card: %v", err)
			}
			sessionId := strings.TrimPrefix(checkout.Url, world.checkoutUrlBase)
			intentId, err := world.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: "sam-tier5"})
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range []struct{ kind, objectId string }{
				{"payment_intent.amount_capturable_updated", intentId}, {"checkout.session.completed", sessionId},
			} {
				if err := world.deliverStripeObject(ctx, event.kind, event.objectId); err != nil {
					t.Fatal(err)
				}
			}
			if status := world.stripe.PaymentIntent(intentId)["status"]; status != "canceled" || world.stripe.RequestCount(userTierCaptureRoute) != captures {
				t.Fatalf("Stripe left the refused card's payment %v with %d captures", status, world.stripe.RequestCount(userTierCaptureRoute)-captures)
			}
			if after := readUserTierBalance(t, danaWeb); after.BalanceNanoUsd != before.BalanceNanoUsd || after.Version != before.Version {
				t.Fatalf("a refused card moved acme's balance from %+v to %+v", before, after)
			}
		}
		// each card let go on Stripe's page is told to operations, and the three below are all there are
		if err := closing.Surprises().Expect("a card past its limits is refused at capture, three times in the case", sidecartest.CaseSurpriseAlarm,
			`\{kind=purchase_refused\} rose by 3$`, 1, 1); err != nil {
			t.Fatal(err)
		}
		firstDay := world.clock.Now().UTC().Truncate(24 * time.Hour)
		dayOf := func(day int) { world.clock.AdvanceTo(firstDay.AddDate(0, 0, day).Add(time.Hour)) }
		buy(60)
		buy(30)
		// ur kept the page it opened for Sam's $10. The next purchase there first tells him that this payment is in, and buys
		// nothing, so that nobody who has just paid buys a second time unasked (owner decision 1184); it tells it once.
		sessions = world.stripe.RequestCount(userTierCheckoutRoute)
		if told, err := ur("compute", "buy", "5"); err == nil || !strings.Contains(told, "10 compute credits: the payment is in") ||
			!strings.Contains(told, "nothing more was bought: run it again to buy it as well") {
			t.Fatalf("the first ur compute buy after Sam's $10 answered %q, %v", told, err)
		}
		if opened := world.stripe.RequestCount(userTierCheckoutRoute) - sessions; opened != 0 {
			t.Fatalf("ur opened %d checkouts as it told of Sam's $10", opened)
		}
		refuse(5, "daily_limit")
		refuseCard(5)
		dayOf(1)
		buy(100)
		dayOf(2)
		refuse(5, "daily_limit")
		refuseCard(5)

		// the week over, the account and its card are held to every payer's $1,500 a UTC day alone
		dayOf(7)
		for range 3 {
			buy(500)
		}
		refuse(5, "daily_limit")
		refuseCard(5)
		qualification.checkpoint(ctx, world.computeLedgerWorld, userTierCreditsLimited, sam, nil)

		// a purchase that would pass the $10,000 cap is refused before payment, and one that reaches it is not
		for day := 8; day < 13; day += 1 {
			dayOf(day)
			for range 3 {
				buy(500)
			}
		}
		dayOf(13)
		buy(500)
		refuse(500, "balance_cap")
		buy(300)
		refuse(5, "balance_cap")
		balance, err := sam.Balance(ctx)
		if err != nil || balance.BalanceNanoUsd != 10_000*computeLedgerCredit {
			t.Fatalf("Sam's balance at the cap is %+v, %v", balance, err)
		}
		if after := readUserTierBalance(t, danaWeb); after.BalanceNanoUsd != 40*computeLedgerCredit {
			t.Fatalf("Sam's purchases moved acme's balance to %+v", after)
		}
		qualification.checkpoint(ctx, world.computeLedgerWorld, userTierCreditsCapped, sam, nil)
		closing.finish(ctx, t)
	})
	qualification.report(t, childOutput, ranChild)
}

// Dana's Team with Cleo as a Member the policy grants no compute:buy.
func addUserTierTeam(ctx context.Context, world *computeLedgerStripeFixture, name string) (*WorldTeam, *sidecart3.T3Device) {
	t := world.t
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = name
	settings.OwnerDeviceCount = 1
	settings.OwnerDeviceSettings = world.configureStripeBuyer
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()[0]
	cleo, err := world.NewPerson(ctx, "cleo-"+name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, owner, cleo.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, cleo, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddMemberDevices(ctx, member, invite, 1)
	if err != nil {
		t.Fatal(err)
	}
	world.awaitApiProjection(ctx, devices[0])
	world.awaitApiProjection(ctx, owner)
	return team, devices[0]
}

// The page ur compute buy prints for the person to open.
func userTierPrintedCheckout(t testing.TB, output string) string {
	t.Helper()
	for line := range strings.Lines(output) {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "checkout" {
			return fields[1]
		}
	}
	t.Fatalf("ur printed no checkout:\n%s", output)
	return ""
}

// The month's statement holds one Stripe lot for each purchase, a credit a dollar.
func requireUserTierLots(ctx context.Context, t testing.TB, world *computeLedgerStripeFixture, client *sidecar.ComputeClient, usds ...int64) {
	t.Helper()
	statement, err := client.Statement(ctx, world.clock.Now().UTC().Format("2006-01"))
	if err != nil {
		t.Fatalf("read the statement: %v", err)
	}
	amounts := []int64{}
	for _, lot := range statement.Lots {
		if lot.Market != sidecar.ComputeMarketStripe || lot.AmountNanoUsd != lot.RemainingNanoUsd || lot.ReversedTime != nil {
			t.Fatalf("the statement lists the lot %+v", lot)
		}
		amounts = append(amounts, lot.AmountNanoUsd/computeLedgerCredit)
	}
	slices.Sort(amounts)
	want := slices.Sorted(slices.Values(usds))
	if !slices.Equal(amounts, want) {
		t.Fatalf("the statement credits %v, want %v", amounts, want)
	}
}
