//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Compute plans, pay as you go, a Team's usage billing, hosted storage's charge
// and the price list, as a person meets them (INTEGRATION.md, family TIER).
package sidecare2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const (
	tierBlock      = 5 * computeLedgerCredit
	tierDefaultCap = 200 * computeLedgerCredit
	tierBillAt     = 50 * computeLedgerCredit
	// Compute Mini's month: the cpu-1 enclave's part and 5 compute credits.
	// Compute Pro's has 15.
	tierMiniGrant = tierEnclaveMonthNanoUsd + 5*computeLedgerCredit
	tierProGrant  = tierEnclaveMonthNanoUsd + 15*computeLedgerCredit

	tierCent = computeLedgerCredit / 100
)

// TIER-16. Dana turns pay as you go on at ur.io. Her agents spend the plan's
// grant first, then $5 blocks up to the $50 a new payer may owe. A $40 cap stops
// the blocks, and a final failure of the first invoice reverses all of them.
func TestE2eUserTier16(t *testing.T) {
	runTierMoney(t, "TIER-16", nil, func(ctx context.Context, world *tierMoneyWorld) {
		t := world.t
		const meterRoute = "POST /v1/billing/meter_events"
		dana := world.addNetwork(ctx, "dana", 4, world.configureStripeBuyer)
		networkId := sidecar.Id(dana.NetworkId)
		computeledger.RegisterComputeSpendableService("tier-16", computeLedgerStripeBuyer{networkId: networkId})
		controller.InstallComputeAutoRenew()
		world.publishCatalog(ctx, 1)
		world.dropFixturePlan(ctx, dana.NetworkId)
		laptop := world.openLaptop(ctx, dana.Owner())
		phone := openUserSdkPhone(ctx, t, world.space, dana.NetworkId, dana.OwnerUserId)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, dana.Owner(), phone.app)
		world.awaitApiProjection(ctx, dana.Owner())
		web := tierWebBearer(dana.NetworkId, dana.OwnerUserId, dana.Name)

		// She takes Compute Mini in the desktop app and pays on the processor's page.
		word, err := laptop.compute.Tiers()
		sheet := tierDecode[sidecar.ComputeTiers](t, "the plan sheet", word, err)
		if !sheet.MayBuy || !sheet.SalesOpen || sheet.Period != nil {
			t.Fatalf("Dana's plan sheet before her purchase: %+v", sheet)
		}
		checkoutUrl, err := laptop.compute.Subscribe("mini")
		if err != nil {
			t.Fatalf("subscribe to Compute Mini: %v", err)
		}
		world.payPlan(ctx, checkoutUrl, "dana-card")

		readPaygo := func(state string, limit int64, blocks int64, firstPaid bool) {
			t.Helper()
			for label, read := range map[string]func() (string, error){
				"the phone's pay as you go": phone.app.Compute().Paygo,
				"the laptop's":              laptop.compute.Paygo,
				"ur compute paygo":          func() (string, error) { return laptop.ur(ctx, "compute", "paygo", "--json") },
			} {
				word, err := read()
				row := tierDecode[sidecar.ComputePaygo](t, label, word, err)
				if row.State != state || row.ThresholdNanoUsd != tierBlock || row.BlockNanoUsd != tierBlock || row.BillAtNanoUsd != tierBillAt ||
					row.CapNanoUsd != limit || row.PeriodBlocksNanoUsd != blocks*tierBlock || row.FirstPaid != firstPaid {
					t.Fatalf("%s reads %+v, want %s with %d blocks of a cap of %d", label, row, state, blocks, limit)
				}
			}
			if _, _, _, count := world.stripe.PaygoUsage(); int64(count) != blocks {
				t.Fatalf("the processor holds %d metered blocks, want %d", count, blocks)
			}
		}
		readBalance := func(want int64, state sidecar.ComputeAccountState) {
			t.Helper()
			for label, read := range map[string]func() (string, error){
				"the phone's balance": phone.app.Compute().Balance, "the laptop's balance": laptop.compute.Balance,
			} {
				word, err := read()
				row := tierDecode[sidecar.ComputeBalance](t, label, word, err)
				if row.BalanceNanoUsd != want || row.HeldNanoUsd != 0 || row.State != state {
					t.Fatalf("%s reads %+v, want %d and %s", label, row, want, state)
				}
			}
		}
		readUpsell := func(canLink bool) *sidecar.ComputeUpsell {
			t.Helper()
			action := `{"action":"enclave","reason":"balance","can_link":false}`
			if canLink {
				action = `{"action":"enclave","reason":"balance","can_link":true}`
			}
			word, err := phone.app.Compute().Upsell(action)
			return tierDecode[sidecar.ComputeUpsell](t, "the upsell sheet", word, err)
		}

		readBalance(tierMiniGrant, sidecar.ComputeAccountStateActive)
		word, err = laptop.compute.Paygo()
		if off := tierDecode[sidecar.ComputePaygo](t, "pay as you go before setup", word, err); off.State != "off" || off.CapNanoUsd != tierDefaultCap {
			t.Fatalf("pay as you go before setup: %+v", off)
		}
		// Off, the balance's refusal offers the next plan and no cap to raise.
		if sheet := readUpsell(true); sheet.Sheet != "upgrade" || sheet.Plan != "pro" || sheet.RaiseCap {
			t.Fatalf("the sheet before setup: %+v", sheet)
		}
		text, err := laptop.ur(ctx, "compute", "paygo")
		if err != nil || !strings.Contains(text, "Pay as you go  off") || !strings.Contains(text, "Manage on the web  https://ur.io/app/account/compute") {
			t.Fatalf("ur compute paygo printed %q, %v", text, err)
		}

		// No app and no command sets it: ur's grammar has no such word, the SDK's
		// checkout takes no renewal, and the route answers ur.io's session alone.
		for _, args := range [][]string{{"compute", "paygo", "on"}, {"compute", "paygo", "--cap=40"}, {"compute", "auto-renew", "threshold", "--below=5", "--pack=10"}} {
			if output, err := laptop.ur(ctx, args...); err == nil {
				t.Fatalf("ur %s took a pay as you go setting: %q", strings.Join(args, " "), output)
			}
		}
		requirePay3LegacyRefused(ctx, world.computeLedgerStripeFixture, world.client(dana.Owner()), 10, tierBlock)
		on := map[string]any{"on": true}
		for label, caller := range map[string]struct{ bearer, origin string }{
			"the app's own device":         {dana.Owner().Bearer(), tierWebOrigin()},
			"a session from another place": {web, ""},
		} {
			if status, page := world.webPaygo(ctx, caller.bearer, caller.origin, on); status != http.StatusForbidden || page.CheckoutUrl != "" {
				t.Fatalf("%s set pay as you go: HTTP %d, %+v", label, status, page)
			}
		}

		// ur.io's page, with the defaults.
		rail, ok := computeledger.ComputeRegisteredPaygoStripe().(*controller.ComputeServerStripe)
		if !ok || rail == nil {
			t.Fatal("the API installed no pay as you go processor")
		}
		customer, err := rail.ComputeStripeCustomer(ctx, dana.NetworkId, dana.OwnerUserId)
		if err != nil {
			t.Fatal(err)
		}
		world.stripe.OpenPaygo(customer, "", 0)
		setLimits := func(change map[string]any) {
			t.Helper()
			status, page := world.webPaygo(ctx, web, tierWebOrigin(), change)
			if status != http.StatusOK || page.CheckoutUrl == "" {
				t.Fatalf("ur.io's form with %v answered HTTP %d, %+v", change, status, page)
			}
			if err := world.stripe.CompletePaygo(); err != nil {
				t.Fatal(err)
			}
			deliverComputeStripeEvent(t, ctx, world.stripe, "checkout.session.completed")
		}
		setLimits(on)
		readPaygo("on", tierDefaultCap, 0, false)

		// Her agents run on four machines, each inside its own day's budget.
		spent, booked := int64(0), int64(0)
		spend := func(amount int64) {
			t.Helper()
			world.settleInference(ctx, dana.Clients[booked%4], amount)
			world.book(ctx, networkId, 1)
			spent += amount
			booked++
		}
		sweep := func(outcome string) {
			t.Helper()
			runPayMockTopupWorker(ctx, world.computeLedgerStripeFixture, outcome)
		}
		// All of it is spent within a day, so a balance below what is spent holds
		// less than a day of it and reads low, as one below $5 does.
		requireSpent := func(blocks int64) {
			t.Helper()
			balance, state := tierMiniGrant+blocks*tierBlock-spent, sidecar.ComputeAccountStateActive
			if balance < spent || balance < tierBlock {
				state = sidecar.ComputeAccountStateLow
			}
			runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
			readBalance(balance, state)
		}
		// Down to exactly $5 no block comes: the grant is spent first.
		spend(tierMiniGrant - tierBlock)
		sweep("above")
		readPaygo("on", tierDefaultCap, 0, false)
		requireSpent(0)

		for block := int64(1); block <= 10; block++ {
			amount := int64(tierBlock)
			if block == 1 {
				amount = tierCent
			}
			spend(amount)
			if block == 1 && world.qualification.chaos {
				// The processor drops the block's meter event after the block is
				// committed. The next pass sends that same event, not a second block.
				lost := errors.New("the processor's connection dropped")
				refuse := func(request *http.Request) error {
					if request.Method+" "+request.URL.Path == meterRoute {
						return lost
					}
					return nil
				}
				world.route.beforeForward.Store(&refuse)
				if _, err := computeledger.ComputeAutoRenewRun(world.env, ctx, world.settings, nil); err == nil {
					t.Fatal("a dropped meter event read as sent")
				}
				world.route.beforeForward.Store(nil)
				if _, _, _, count := world.stripe.PaygoUsage(); count != 0 {
					t.Fatalf("the dropped event left %d metered blocks", count)
				}
				world.qualification.faults++
			}
			sweep("charged")
			readPaygo("on", tierDefaultCap, block, false)
			requireSpent(block)
			// A second pass finds the balance at or above $5 and adds nothing.
			if block < 10 {
				sweep("above")
				readPaygo("on", tierDefaultCap, block, false)
			}
		}

		// At $50 the processor invoices early. Until that first invoice is paid
		// no block follows, so work that would pass $60 is refused.
		if _, _, billAt, _ := world.stripe.PaygoUsage(); billAt != 10 {
			t.Fatalf("the processor invoices at %d blocks, want 10", billAt)
		}
		spend(tierBlock)
		sweep("limited")
		readPaygo("on", tierDefaultCap, 10, false)
		requireSpent(10)
		refused, err := world.holdInference(ctx, dana.Clients[1], 60*computeLedgerCredit-spent)
		if err != nil || refused == nil || refused.Admitted || refused.Refusal == nil || refused.Refusal.Reason != computeledger.ComputeRefusalBalance {
			t.Fatalf("work past $60 on a $9.38 grant and $50 of blocks: %+v, %v", refused, err)
		}
		requireSpent(10)
		// Within the cap the sheet stays away.
		if sheet := readUpsell(true); sheet.Sheet != "" {
			t.Fatalf("a sheet opened under the cap: %+v", sheet)
		}

		// She sets a $40 cap: the month's blocks stay as they are, none is added,
		// and the sheet offers the next plan or her cap on the web.
		setLimits(map[string]any{"on": true, "cap_nano_usd": 40 * computeLedgerCredit})
		readPaygo("on", 40*computeLedgerCredit, 10, false)
		sweep("limited")
		readPaygo("on", 40*computeLedgerCredit, 10, false)
		if sheet := readUpsell(true); sheet.Sheet != "upgrade" || sheet.Plan != "pro" || !sheet.RaiseCap {
			t.Fatalf("the sheet past the cap: %+v", sheet)
		}
		if sheet := readUpsell(false); sheet.Sheet != "upgrade" || sheet.RaiseCap {
			t.Fatalf("the sheet where the store allows no link: %+v", sheet)
		}

		// The first invoice fails. Its retries run with pay as you go suspended,
		// and nothing is reversed until the failure is final.
		world.advance(time.Second)
		if err := world.stripe.InvoicePaygo("in_tier16_first", "invoice.payment_failed", 10); err != nil {
			t.Fatal(err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.payment_failed")
		readPaygo("suspended", 40*computeLedgerCredit, 10, false)
		requireSpent(10)
		if status, page := world.webPaygo(ctx, web, tierWebOrigin(), on); status == http.StatusOK || page.CheckoutUrl != "" {
			t.Fatalf("a suspended payer opened a new setup: HTTP %d, %+v", status, page)
		}
		if err := world.stripe.InvoicePaygo("in_tier16_first", "invoice.marked_uncollectible", 10); err != nil {
			t.Fatal(err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.marked_uncollectible")
		readPaygo("suspended", 40*computeLedgerCredit, 10, false)
		readBalance(tierMiniGrant-spent, sidecar.ComputeAccountStateSuspended)
		runPay3NativeWalletJob(ctx, t, work.ComputeJobAutoRenew)
		runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
		readPaygo("suspended", 40*computeLedgerCredit, 10, false)
		readBalance(tierMiniGrant-spent, sidecar.ComputeAccountStateSuspended)

		// Her statement holds one plan grant and ten blocks, each reversed once,
		// and the charges she made, summing to what she owes.
		statement, err := world.client(dana.Owner()).Statement(ctx, world.clock.Now().UTC().Format("2006-01"))
		if err != nil {
			t.Fatal(err)
		}
		grants, blocks := 0, 0
		for _, lot := range statement.Lots {
			switch lot.Kind {
			case sidecar.ComputeLotKindSubscription:
				grants++
				if lot.AmountNanoUsd != tierMiniGrant {
					t.Fatalf("Compute Mini granted %d, want %d", lot.AmountNanoUsd, int64(tierMiniGrant))
				}
			case sidecar.ComputeLotKindPaygoBlock:
				blocks++
				if lot.AmountNanoUsd != tierBlock || lot.ReversedTime == nil {
					t.Fatalf("a block of the failed invoice still stands: %+v", lot)
				}
			default:
				t.Fatalf("an unexpected lot: %+v", lot)
			}
		}
		if grants != 1 || blocks != 10 {
			t.Fatalf("the statement holds %d grants and %d blocks, want 1 and 10", grants, blocks)
		}
	})
}

// TIER-17. acme's Billing admin turns on Bill compute by usage at ur.io. The
// month's blocks come on the invoice that carries the Team's seats. With
// Compute Pro taken as well, the plan's grant is spent before any new block.
func TestE2eUserTier17(t *testing.T) {
	runTierMoney(t, "TIER-17", nil, func(ctx context.Context, world *tierMoneyWorld) {
		t := world.t
		const teamCap = 300 * computeLedgerCredit
		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount = "acme", 3
		settings.SidecarLimits["config_bases_per_min"] = 6000
		defer worldInstallTeamLimits(settings.SidecarLimits)()
		defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{
			BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats,
		})()
		team := buyUserPay6Team(ctx, world.computeLedgerStripeFixture, settings)
		defer worldRunConfigLogEffects(world.T3().Context())()
		networkId := sidecar.Id(team.NetworkId)
		computeledger.RegisterComputeSpendableService("tier-17", computeLedgerStripeBuyer{networkId: networkId})
		controller.InstallComputeAutoRenew()
		world.publishCatalog(ctx, 1)
		ben := addUserPay6Member(ctx, t, team, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		cleo := addUserPay6Member(ctx, t, team, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		dee := addUserPay6Member(ctx, t, team, "dee", bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 0)
		if err := team.AwaitServerRole(ctx, dee, model.NetworkMemberRoleBillingAdmin); err != nil {
			t.Fatal(err)
		}
		deeDevices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: dee.Root, MemberId: dee.MemberId, Count: 1, Settings: world.configureStripeBuyer})
		if err != nil {
			t.Fatal(err)
		}
		if err := team.AdmitMemberDevices(ctx, dee, nil, deeDevices); err != nil {
			t.Fatal(err)
		}
		workers := slices.Concat(team.Owner.Devices(), ben.Devices(), cleo.Devices())
		for _, device := range slices.Concat(workers, deeDevices) {
			world.awaitApiProjection(ctx, device)
		}
		deeLaptop, cleoLaptop := world.openLaptop(ctx, deeDevices[0]), world.openLaptop(ctx, cleo.Devices()[0])

		// The three people at work hold the Team's seats, a Billing admin none.
		// The processor bills the count the server's daily meter reports.
		now := server.NowUtc()
		requireUserPay6SeatMeter(ctx, t, team.NetworkId, time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC), userPay6IncludedSeats)
		subscription := model.GetLiveTeamSubscription(ctx, team.NetworkId)
		if subscription == nil {
			t.Fatal("acme's paid Team left no subscription")
		}
		world.stripe.OpenTeamPaygo(&computetest.FakeStripeTeam{
			SubscriptionId: subscription.SubscriptionId, CustomerId: subscription.CustomerId, NetworkId: team.NetworkId.String(), Anchor: subscription.AnchorTime,
			BasePriceId: userPay6BasePrice, SeatPriceId: userPay6SeatPrice, BaseCents: userPay6MonthlyCents, SeatCents: userPay6MonthlyCents,
			IncludedSeats: userPay6IncludedSeats, Seats: userPay6IncludedSeats,
		})
		door := world.openStripeDoor()
		// The month's first block follows the payment that opened the month.
		world.advance(max(0, now.Sub(world.clock.Now())))

		readPaygo := func(state string, limit int64, blocks int64, firstPaid bool) {
			t.Helper()
			check := func(label string, row *sidecar.ComputePaygo) {
				t.Helper()
				if row.State != state || row.ThresholdNanoUsd != tierBlock || row.BlockNanoUsd != tierBlock || row.BillAtNanoUsd != tierBillAt ||
					row.CapNanoUsd != limit || row.PeriodBlocksNanoUsd != blocks*tierBlock || row.FirstPaid != firstPaid {
					t.Fatalf("%s reads %+v, want %s with %d blocks of a cap of %d", label, row, state, blocks, limit)
				}
			}
			for label, read := range map[string]func() (string, error){
				"Dee's laptop": deeLaptop.compute.Paygo, "Cleo's laptop": cleoLaptop.compute.Paygo,
				"Dee's ur": func() (string, error) { return deeLaptop.ur(ctx, "compute", "paygo", "--json") },
			} {
				word, err := read()
				check(label, tierDecode[sidecar.ComputePaygo](t, label, word, err))
			}
			for label, person := range map[string]struct {
				bearer string
				may    bool
			}{"Dee's ur.io": {dee.Root, true}, "Ana's ur.io": {team.Owner.Root, true}, "Cleo's ur.io": {cleo.Root, false}} {
				status, page := world.webPaygo(ctx, person.bearer, tierWebOrigin(), nil)
				if status != http.StatusOK || page.MayManage != person.may {
					t.Fatalf("%s page: HTTP %d, %+v, want may_manage %t", label, status, page, person.may)
				}
				check(label, &page.ComputePaygo)
			}
		}
		readBalance := func(want int64) {
			t.Helper()
			for label, laptop := range map[string]*tierLaptop{"Dee's laptop": deeLaptop, "Cleo's laptop": cleoLaptop} {
				word, err := laptop.compute.Balance()
				row := tierDecode[sidecar.ComputeBalance](t, label, word, err)
				if row.BalanceNanoUsd != want || row.HeldNanoUsd != 0 || row.State == sidecar.ComputeAccountStateSuspended {
					t.Fatalf("%s reads a balance of %+v, want %d", label, row, want)
				}
			}
		}
		refuseChange := func(label string, bearer string, code string, change map[string]any) {
			t.Helper()
			status, page := world.webPaygo(ctx, bearer, tierWebOrigin(), change)
			if status != http.StatusForbidden || page.CheckoutUrl != "" || code != "" && page.Code != code {
				t.Fatalf("%s set Bill compute by usage with %v: HTTP %d, %+v", label, change, status, page)
			}
		}

		// Dee turns on Bill compute by usage with a $300 cap. Cleo may not, and
		// neither may a device, Dee's own included.
		terms := map[string]any{"on": true, "cap_nano_usd": int64(teamCap)}
		refuseChange("Cleo", cleo.Root, "role_required", terms)
		refuseChange("Dee's device", deeDevices[0].Bearer(), "", terms)
		readPaygo("off", tierDefaultCap, 0, false)
		status, page := world.webPaygo(ctx, dee.Root, tierWebOrigin(), terms)
		if status != http.StatusOK || page.CheckoutUrl == "" {
			t.Fatalf("Dee's form answered HTTP %d, %+v", status, page)
		}
		if err := world.stripe.CompletePaygo(); err != nil {
			t.Fatal(err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "checkout.session.completed")
		readPaygo("on", teamCap, 0, false)
		if id, seats, billAt, _ := world.stripe.PaygoUsage(); id != subscription.SubscriptionId || seats != userPay6IncludedSeats || billAt != 10 {
			t.Fatalf("the compute item is on %s with %d seats, billed at %d blocks, want the Team's own %s", id, seats, billAt, subscription.SubscriptionId)
		}

		booked := 0
		spend := func(amount int64) {
			t.Helper()
			world.settleInference(ctx, workers[booked%len(workers)], amount)
			world.book(ctx, networkId, 1)
			booked++
		}
		sweep := func(outcome string) {
			t.Helper()
			runPayMockTopupWorker(ctx, world.computeLedgerStripeFixture, outcome)
		}
		statement := func(month string) (grantLeft int64, blocksLeft int64) {
			t.Helper()
			page, err := world.client(team.Owner.Devices()[0]).Statement(ctx, month)
			if err != nil {
				t.Fatal(err)
			}
			for _, lot := range page.Lots {
				switch {
				case lot.ReversedTime != nil:
					t.Fatalf("a lot was reversed: %+v", lot)
				case lot.Kind == sidecar.ComputeLotKindSubscription:
					grantLeft += lot.RemainingNanoUsd
				case lot.Kind == sidecar.ComputeLotKindPaygoBlock:
					blocksLeft += lot.RemainingNanoUsd
				default:
					t.Fatalf("an unexpected lot: %+v", lot)
				}
			}
			return grantLeft, blocksLeft
		}

		// The members share one balance. Nine $5 blocks come this month, each as
		// it falls below $5, the first as it stands at nothing.
		firstMonth := world.clock.Now().UTC().Format("2006-01")
		sweep("charged")
		for range 8 {
			spend(tierBlock)
			sweep("charged")
		}
		sweep("above")
		readPaygo("on", teamCap, 9, false)
		readBalance(tierBlock)

		// On the month's last day acme takes Compute Pro, bought by Dee, and the
		// members use the last $5 of the month's $45. The plan's grant pays it,
		// and the ninth block stays whole.
		word, err := cleoLaptop.compute.Tiers()
		if sheet := tierDecode[sidecar.ComputeTiers](t, "Cleo's plan sheet", word, err); sheet.MayBuy || sheet.NetworkPlan != "team" || sheet.Period != nil {
			t.Fatalf("Cleo's plan sheet: %+v", sheet)
		}
		if checkoutUrl, err := cleoLaptop.compute.Subscribe("pro"); err == nil {
			t.Fatalf("Cleo opened a checkout for the Team: %q", checkoutUrl)
		}
		word, err = deeLaptop.compute.Tiers()
		if sheet := tierDecode[sidecar.ComputeTiers](t, "Dee's plan sheet", word, err); !sheet.MayBuy || sheet.NetworkPlan != "team" || sheet.Paygo == nil || sheet.Paygo.State != "on" {
			t.Fatalf("Dee's plan sheet: %+v", sheet)
		}
		checkoutUrl, err := deeLaptop.compute.Subscribe("pro")
		if err != nil {
			t.Fatalf("subscribe acme to Compute Pro: %v", err)
		}
		world.payPlan(ctx, checkoutUrl, "acme-card")
		readBalance(tierProGrant + tierBlock)
		spend(tierBlock)
		sweep("above")
		readPaygo("on", teamCap, 9, false)
		readBalance(tierProGrant)
		if grantLeft, blocksLeft := statement(firstMonth); grantLeft != tierProGrant-tierBlock || blocksLeft != tierBlock {
			t.Fatalf("the grant holds %d and the blocks %d, want the grant drawn first", grantLeft, blocksLeft)
		}
		word, err = cleoLaptop.compute.Tiers()
		if sheet := tierDecode[sidecar.ComputeTiers](t, "the Team's plan sheet", word, err); sheet.Period == nil || sheet.Period.Tier != "pro" || sheet.NetworkPlan != "team" {
			t.Fatalf("the Team's plan sheet after Compute Pro: %+v", sheet)
		}

		// The period ends: one invoice carries the seats and the nine blocks. The
		// Team's renewal books its own lines, and the blocks count as paid.
		settle := func(invoiceId string, start time.Time, blocks int64, fault bool) time.Time {
			t.Helper()
			end := subscription.AnchorTime
			if !start.Before(end) {
				end = start.AddDate(0, 1, 0)
			}
			world.advance(end.Sub(world.clock.Now()))
			bill, err := world.stripe.InvoiceTeam(invoiceId, start, end)
			if err != nil {
				t.Fatal(err)
			}
			if bill.Seats != userPay6IncludedSeats || bill.Blocks != blocks || bill.BlockCents != blocks*500 || bill.TotalCents != userPay6MonthlyCents+blocks*500 {
				t.Fatalf("the Team's invoice bills %+v, want its %d seats and %d blocks", bill, int64(userPay6IncludedSeats), blocks)
			}
			if fault {
				// The processor drops the API's read of the invoice after its blocks
				// are settled, so the event fails and comes again.
				before := model.GetLastSubscriptionRenewal(ctx, team.NetworkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe)
				path := "GET /v1/invoices/" + invoiceId
				door.shut.Store(&path)
				push := world.stripe.Events().Last("invoice.paid")
				if status, err := world.stripe.Events().Deliver(ctx, push.Id); err == nil && status == http.StatusOK || door.dropped.Load() == 0 {
					t.Fatalf("an invoice whose read dropped was acknowledged: HTTP %d, %v, %d reads dropped", status, err, door.dropped.Load())
				}
				door.shut.Store(nil)
				after := model.GetLastSubscriptionRenewal(ctx, team.NetworkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe)
				if before == nil || after == nil || before.TransactionId != after.TransactionId {
					t.Fatalf("a dropped read renewed the Team: %+v, then %+v", before, after)
				}
				world.qualification.faults++
			}
			deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.paid")
			renewal := model.GetLastSubscriptionRenewal(ctx, team.NetworkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe)
			if renewal == nil || renewal.TransactionId != invoiceId || !renewal.StartTime.Equal(end) || !renewal.EndTime.Equal(end.AddDate(0, 1, 0)) {
				t.Fatalf("the paid invoice left the renewal %+v, want one from %s", renewal, end)
			}
			var renewals int
			var revenue model.NanoCents
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(net_revenue_nano_cents), 0)::bigint FROM subscription_renewal
					WHERE network_id = $1 AND transaction_id = $2`, team.NetworkId, invoiceId).Scan(&renewals, &revenue))
			})
			// The ledger books the blocks as compute credit sold, so the Team's
			// own revenue leaves them out.
			if renewals != 1 || revenue != userPay6MonthlyCents*7_000_000 {
				t.Fatalf("the invoice booked %d renewals and %d of Team revenue", renewals, revenue)
			}
			return end
		}
		monthEnd := settle("in_tier17_first", subscription.StartTime, 9, world.qualification.chaos)
		readPaygo("on", teamCap, 0, true)
		readBalance(tierProGrant)

		// Next month the members use $25. The $19.38 is drawn first, and three
		// blocks come, each only as the balance falls below $5.
		for _, amount := range []int64{tierBlock, tierBlock, tierProGrant - 3*tierBlock} {
			spend(amount)
			sweep("above")
		}
		readPaygo("on", teamCap, 0, true)
		readBalance(tierBlock)
		if grantLeft, blocksLeft := statement(firstMonth); grantLeft != 0 || blocksLeft != tierBlock {
			t.Fatalf("before the month's first block the grant holds %d and the earlier blocks %d", grantLeft, blocksLeft)
		}
		for block, amount := range []int64{tierCent, tierBlock, tierBlock} {
			spend(amount)
			sweep("charged")
			sweep("above")
			readPaygo("on", teamCap, int64(block)+1, true)
		}
		spend(25*computeLedgerCredit - (tierProGrant - tierBlock) - tierCent - 2*tierBlock)
		sweep("above")
		readPaygo("on", teamCap, 3, true)
		readBalance(tierProGrant + 3*tierBlock - 25*computeLedgerCredit)

		// Cleo tries to change the cap, and to turn it off. Nothing moves.
		refuseChange("Cleo", cleo.Root, "role_required", map[string]any{"on": true, "cap_nano_usd": 500 * computeLedgerCredit})
		refuseChange("Cleo", cleo.Root, "role_required", map[string]any{"on": false})
		refuseChange("Cleo's device", cleo.Devices()[0].Bearer(), "", map[string]any{"on": false})
		if output, err := cleoLaptop.ur(ctx, "compute", "paygo", "--cap=500"); err == nil {
			t.Fatalf("ur took Cleo's cap: %q", output)
		}
		readPaygo("on", teamCap, 3, true)

		// The next invoice carries the seats again and $15 of blocks.
		settle("in_tier17_second", monthEnd, 3, false)
		readPaygo("on", teamCap, 0, true)
		readBalance(tierProGrant + 3*tierBlock - 25*computeLedgerCredit)
	})
}

// TIER-20. Dana reads what a credit buys in her app and at her terminal. The
// seller raises one model's price, cuts another's and changes a context, and
// the list follows within a day. The bench measures a model's cache use and its
// blend follows, a release with another local model changes the first row, and a
// call admitted before a raise is charged the price it was shown.
func TestE2eUserTier20(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readTierQualification(t, "TIER-20", "default", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), ledger.HostsSettings().CaseTimeout)
		defer cancel()
		dana := ledger.addNetwork(ctx, "dana", 1, nil)
		laptop := openTierLaptop(ctx, t, dana.Owner())
		world := newTierPriceWorld(t, ctx, ledger)
		table := func() []*tierPriceModel {
			world.seller.stateLock.Lock()
			defer world.seller.stateLock.Unlock()
			return slices.Clone(world.seller.models)
		}
		const gemma = "E2B on phones · E4B on laptops · 12B or 26B A4B on desktops"

		// The first hour lists the design's prices of 2026-12-16.
		start := world.jobClock.Now()
		world.hour(ctx)
		first := world.read(ctx, laptop)
		before := table()
		first.requireModels(t, "the first list", before, nil)
		first.requireLocal(t, "Gemma 4", "32K–128K", gemma, false)
		first.requireRates(t)
		first.requireCard(t, "the first list", start, before)
		if devices := first.list.LocalModel.Devices; len(devices) != 3 || devices[1].DeviceClass != "laptop" || devices[1].MemoryGib != 16 ||
			devices[0].ContextWindow != 32*tierKib || devices[1].ContextWindow != 32*tierKib || devices[2].ContextWindow != 128*tierKib {
			t.Fatalf("the local row's devices are %+v", devices)
		}

		// Half an hour later the seller raises Kimi K3's output past what the list
		// asks for it, cuts Qwen4's and serves GLM-5.1 with a longer context. No hour
		// may show Kimi K3 below its new cost, so it leaves the list at the next one,
		// and within a day of the change the list shows all three.
		world.jobClock.Advance(30 * time.Minute)
		changed := world.jobClock.Now()
		world.seller.change(tierPriceKimi, func(listed *tierPriceModel) { listed.output = tierRaisedOutput })
		world.seller.change(tierPriceQwen4, func(listed *tierPriceModel) { listed.output = 105 })
		world.seller.change(tierPriceGlm51, func(listed *tierPriceModel) { listed.context = 256 * tierKib })
		shown := false
		for hour := 1; hour <= 24 && !shown; hour++ {
			world.jobClock.AdvanceTo(start.Add(time.Duration(hour) * time.Hour))
			// The seller's list drops at one hour of a fault run. The last read stands.
			drop := qualification.chaos && hour == 7
			world.seller.setDown(drop)
			world.hour(ctx)
			word, err := laptop.compute.Tiers()
			hourly := &tierPriceReading{list: tierPriceList(t, "the app's hourly price list", word, err)}
			world.seller.setDown(false)
			if drop {
				if world.seller.droppedCount() != 1 || len(hourly.list.Models) != len(before)-1 {
					t.Fatalf("a dropped read left %d models after %d drops", len(hourly.list.Models), world.seller.droppedCount())
				}
				qualification.faults++
			}
			kimi, qwen, glm := hourly.model(tierPriceKimi), hourly.model(tierPriceQwen4), hourly.model(tierPriceGlm51)
			if qwen == nil || glm == nil {
				t.Fatalf("hour %d lists neither a cheaper nor a longer model: %+v, %+v", hour, qwen, glm)
			}
			if kimi == nil {
				if qwen.OutputNanoUsd != 210*tierCent || glm.ContextWindow != 198*tierKib {
					t.Fatalf("hour %d shows a part of the day's changes: %+v, %+v", hour, *qwen, *glm)
				}
				continue
			}
			if kimi.OutputNanoUsd != tierRaisedOutput*tierCent {
				t.Fatalf("hour %d lists Kimi K3 at %d, below its raised cost", hour, kimi.OutputNanoUsd)
			}
			shown = true
		}
		if age := world.jobClock.Now().Sub(changed); !shown || 24*time.Hour < age {
			t.Fatalf("after %s the list shows the raised price: %t", age, shown)
		}
		raised, after := world.read(ctx, laptop), table()
		raised.requireModels(t, "a day later", after, nil)
		raised.requireCard(t, "a day later", world.jobClock.Now(), after)

		// The bench measures half of Qwen3.8 27B's input as cached, and the blend
		// and the model's place on the list follow it.
		world.signPolicy(2, map[string][]sidecar.InferBenchCache{tierPriceQwen38: {
			{TaskType: "code", Strength: "strong", InputTokens: 3000, CachedTokens: 1200}, {TaskType: "research", Strength: "weak", InputTokens: 1000, CachedTokens: 800},
		}})
		measured := []*tierPriceModel{}
		for _, listed := range after {
			if listed.id != tierPriceQwen38 {
				measured = append(measured, listed)
				continue
			}
			blended := *listed
			blended.blended = 46
			measured = append(measured, &blended)
		}
		slices.SortStableFunc(measured, func(a *tierPriceModel, b *tierPriceModel) int { return cmp.Compare(a.blended, b.blended) })
		world.read(ctx, laptop).requireModels(t, "a measured cache use", measured, map[string]int64{tierPriceQwen38: 5_000})

		// A release with other local packages, and one with remote harnesses.
		restore := controller.Testing_UseComputeTierLocalRelease(t, []byte(tierOtherLocalRelease))
		world.read(ctx, laptop).requireLocal(t, "Juniper 2", "32K–96K", "S on phones · M on laptops · L on desktops", true)
		restore()
		world.read(ctx, laptop).requireLocal(t, "Gemma 4", "32K–128K", gemma, false)

		// A refreshed score that no longer supports a Good for line flags it.
		data, err := computemodel.ComputeFrontierReleaseData()
		if err != nil || data.CheckGoodFor() != nil {
			t.Fatalf("the release's scores do not support its lines: %v, %v", err, data.CheckGoodFor())
		}
		for _, private := range data.PrivateModels {
			for _, goodFor := range private.GoodFor {
				if private.Name == "Qwen4 35B A3B" && goodFor.Line == "sales_operations" {
					goodFor.Claims[0].ScoreHundredths = 5000
				}
			}
		}
		if err := data.CheckGoodFor(); err == nil || !strings.Contains(err.Error(), "Qwen4 35B A3B's sales_operations") {
			t.Fatalf("a score below its line's was not flagged: %v", err)
		}
	})

	// A call is charged the prices of the catalog version it was admitted under.
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		early := world.addCallers(ctx, "dana", 1)[0]
		world.confirmDirect(ctx, early)
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		turn := directFixtureTurn()
		turn.Stall = stall
		world.provider.Script(turn)
		pending := startDirectCall(t, ctx, early, directFixtureRequest(), stall)

		// While the answer streams, the seller's raise reaches the catalog.
		version := world.raiseTierOutput(ctx, directFixtureModelPart, 3*computeLedgerCredit)
		world.clock.Advance(world.settings.Broker.CatalogCacheMaxAge)
		stall.Release()
		if answer := finishDirectCall(t, ctx, pending); answer.err != nil || answer.text != directFixtureAnswer {
			t.Fatalf("the call admitted before the raise answered %+v", answer)
		}
		call := world.keptDirectCall(early, 1)
		if charge := world.settleTierCall(ctx, early, call); call.CatalogVersion != version-1 || charge != directFixtureCharge {
			t.Fatalf("a call of version %d was charged %d, want version %d's %d", call.CatalogVersion, charge, version-1, directFixtureCharge)
		}
		world.checkDirectSettlement(ctx, early, call, directFixtureCharge, 0, 1)

		// A device that reads the catalog after the raise pays the raised price.
		late := world.addCallers(ctx, "sam", 1)[0]
		world.confirmDirect(ctx, late)
		world.provider.Script(directFixtureTurn())
		if answer := callDirect(ctx, late, directFixtureRequest()); answer.err != nil {
			t.Fatal(answer.err)
		}
		next := world.keptDirectCall(late, 1)
		const raisedCharge = 70*1_000 + 20*3_000
		if charge := world.settleTierCall(ctx, late, next); next.CatalogVersion != version || charge != raisedCharge {
			t.Fatalf("a call of version %d was charged %d, want version %d's %d", next.CatalogVersion, charge, version, raisedCharge)
		}
		world.checkDirectSettlement(ctx, late, next, raisedCharge, 0, 1)
	})
	qualification.finish(t)
}

// TIER-18. A visitor on ur.io/products, dana in her app and dana at her
// terminal read the same six plans in one order, at one price and by one name.
// The page makes the owner's claims in the owner's words, and its stack opens
// each layer uncovered, closes on the network, and stands still for a visitor
// who asked for less motion. A fault run drops the page's first live read, and
// the plans it was built with stand in.
func TestE2eUserTier18(t *testing.T) {
	requireUserSdkFixture(t)
	requireTierSite(t)
	qualification := readTierQualification(t, "TIER-18", "node", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), tierSiteTimeout)
		defer cancel()
		dana := ledger.addNetwork(ctx, "dana", 1, nil)
		laptop := openTierLaptop(ctx, t, dana.Owner())
		world := newTierPriceWorld(t, ctx, ledger)
		world.hour(ctx)

		word, err := laptop.compute.Tiers()
		sheet := tierDecode[sidecar.ComputeTiers](t, "the app's plan sheet", word, err)
		requireTierSheet(t, "the app's plan sheet", sheet)
		encoded, err := laptop.ur(ctx, "compute", "plan", "--json")
		requireTierSheet(t, "ur compute plan --json", tierDecode[sidecar.ComputeTiers](t, "ur's plan sheet", encoded, err))
		printed, err := laptop.ur(ctx, "compute", "plan")
		if err != nil {
			t.Fatal(err)
		}
		requireTierSheetText(t, printed)
		status, feed, err := world.T3().Api().Call(ctx, http.MethodGet, tierSiteFeed, "", nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("the products page's feed answered HTTP %d, %v", status, err)
		}
		requireTierFeed(t, feed, sheet)

		site := openTierSite(t, world.apiOrigin(), world.T3().Api().Transport())
		requirePlans := func(page *tierPage) {
			plans := &tierPagePlans{}
			page.evaluate(`tierPage.plans()`, plans)
			plans.requirePlans(t)
		}
		if qualification.chaos {
			site.dropNext()
			page := site.open(1280, 900, true)
			requirePlans(page)
			page.close()
			if answered, dropped := site.feedReads(); answered != 0 || dropped != 1 {
				t.Fatalf("the page read its plans %d times after %d drops", answered, dropped)
			}
			qualification.faults++
		}

		page := site.open(1280, 900, true)
		requirePlans(page)
		page.requireStack(t)
		var tabs struct{ Tabs, Missed []string }
		page.evaluate(`tierPage.tabs()`, &tabs)
		if len(tabs.Tabs) < 3 || len(tabs.Missed) != 0 {
			t.Fatalf("of the phone's tabs %q a press misses %q", tabs.Tabs, tabs.Missed)
		}
		page.close()
		if answered, _ := site.feedReads(); answered != 1 {
			t.Fatalf("one page read its plans %d times", answered)
		}

		for _, width := range []int{1240, 1280, 1440} {
			page := site.open(width, 900, true)
			page.requireBeam(t)
			page.close()
		}
		for _, size := range [][2]int{{360, 780}, {390, 844}, {1240, 900}, {1280, 900}, {1440, 900}} {
			site.requireStill(t, size[0], size[1])
		}

		// Without reduced motion the stack is closed until the visitor scrolls,
		// opens to the network as they do, and the rings rise.
		moving := site.open(1280, 900, false)
		var scrolled struct {
			Start  string
			Rising int
		}
		moving.evaluate(`tierPage.scroll()`, &scrolled)
		if scrolled.Start != "0" || scrolled.Rising < 4 {
			t.Fatalf("the scroll opened the stack from %q with %d rings rising", scrolled.Start, scrolled.Rising)
		}
		moving.close()
	})
	qualification.finish(t)
}

// TIER-20, Also: the words only ur.io/products has. The page shows the list
// dana's app reads, live and in the owner's words, its raw prices behind a tap,
// and follows the seller's raise and the release's local model.
func TestE2eUserTier20Page(t *testing.T) {
	requireUserSdkFixture(t)
	requireTierSite(t)
	qualification := readTierQualification(t, "TIER-20", "default", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newComputeLedgerWorld(t)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), tierSiteTimeout)
		defer cancel()
		dana := ledger.addNetwork(ctx, "dana", 1, nil)
		laptop := openTierLaptop(ctx, t, dana.Owner())
		world := newTierPriceWorld(t, ctx, ledger)
		start := world.jobClock.Now()
		world.hour(ctx)
		site := openTierSite(t, world.apiOrigin(), world.T3().Api().Transport())
		if qualification.chaos {
			// A page whose live read is lost shows the build's own list, whole.
			site.dropNext()
			page := site.open(1280, 900, true)
			if kept := page.prices(t, false, ""); len(kept.Models) == 0 || kept.Local == nil || kept.Frontier == nil {
				t.Fatalf("without its live read the page lists %d models", len(kept.Models))
			}
			page.close()
			if _, dropped := site.feedReads(); dropped != 1 {
				t.Fatalf("%d of the page's reads were dropped", dropped)
			}
			qualification.faults++
		}

		const (
			gemma    = "E2B on phones · E4B on laptops · 12B or 26B A4B on desktops"
			contexts = "Context: phones and 16 GB laptops 32K · desktops up to 128K"
		)
		show := func(label string) (*tierPriceReading, *tierPage) {
			reading := world.read(ctx, laptop)
			page := site.open(1280, 900, true)
			version := fmt.Sprintf(`tierPage.until(() => tierPage.prices().models.length === %d)`, len(reading.list.Models))
			page.evaluate(version, nil)
			page.prices(t, false, "").requireModels(t, reading)
			t.Logf("TIER-20: %s", label)
			return reading, page
		}
		reading, page := show("the first list")
		shut := page.prices(t, false, "")
		shut.requireRates(t)
		shut.requireLocal(t, "Gemma 4", gemma, "32K–128K", contexts, false)
		shut.requireCard(t, reading, start)
		open := page.prices(t, true, `[data-open] thead button`)
		open.requireModels(t, reading)
		open.requireLocal(t, "Gemma 4", gemma, "32K–128K", contexts, false)
		// A tap on a price shuts them again.
		page.prices(t, false, `[data-model] button`).requireModels(t, reading)
		page.close()

		// The raise takes the model off at the next hour and brings it back at its
		// new price within the day.
		world.seller.change(tierPriceKimi, func(listed *tierPriceModel) { listed.output = tierRaisedOutput })
		world.jobClock.AdvanceTo(start.Add(time.Hour))
		world.hour(ctx)
		reading, page = show("an hour after the raise")
		page.close()
		if reading.model(tierPriceKimi) != nil {
			t.Fatal("the raised model is still listed below its cost")
		}
		world.jobClock.AdvanceTo(start.Add(24 * time.Hour))
		world.hour(ctx)
		reading, page = show("a day after the raise")
		page.close()
		if kimi := reading.model(tierPriceKimi); kimi == nil || kimi.OutputNanoUsd != tierRaisedOutput*tierCent {
			t.Fatalf("a day after the raise the list has %+v", kimi)
		}

		// Another release's local model, one with remote harnesses.
		restore := controller.Testing_UseComputeTierLocalRelease(t, []byte(tierOtherLocalRelease))
		defer restore()
		_, page = show("another local model")
		page.prices(t, true, `[data-open] thead button`).requireLocal(t, "Juniper 2", "S on phones · M on laptops · L on desktops", "32K–96K",
			"Context: phones and 16 GB laptops 32K · desktops up to 96K", true)
		page.close()
	})
	qualification.finish(t)
}
