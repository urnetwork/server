//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Compute plans, pay as you go, a Team's usage billing, hosted storage's charge
// and reserve, hosted transfer and the price list, as a person meets them
// (INTEGRATION.md section 7.10, family TIER).
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/evsservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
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

	// What ur says where a command waits for the person's own sign-in and no terminal is there to ask for it.
	tierSignInAtTerminal = "this needs a terminal: ur reads a pass or a confirmation only from /dev/tty"
)

// What the close holds a network of one laptop to: the note, and no statement but its repo's.
func tierSoloNetwork(network *WorldNetwork, note *caseRepoFile) *caseNetwork {
	return &caseNetwork{
		network: network.T3Network, client: network.Owner().Follower().Client(), files: []*caseRepoFile{note},
		deviceNames: tierDeviceNames(network.Owner(), nil),
		statements:  []string{"repo_create by laptop", "repo_grant by laptop"},
	}
}

// TIER-16. Dana turns pay as you go on at ur.io. Her agents spend the plan's
// grant first, then $5 blocks up to the $50 a new payer may owe. A $40 cap stops
// the blocks, and a final failure of the first invoice reverses all of them.
func TestE2eUserTier16(t *testing.T) {
	runTierMoney(t, "TIER-16", nil, func(ctx context.Context, world *tierMoneyWorld) {
		t := world.t
		const meterRoute = "POST /v1/billing/meter_events"
		dana := world.addNetwork(ctx, "dana", 4, world.configureStripeBuyer)
		note := world.closing.tierNote(ctx, t, dana)
		networkId := sidecar.Id(dana.NetworkId)
		computeledger.RegisterComputeSpendableService("tier-16", computeLedgerStripeBuyer{networkId: networkId})
		controller.InstallComputeAutoRenew()
		world.publishCatalog(ctx, 1)
		// The phone joins under the fixture's plan, as Dana's other devices did: the network's store is api's hosted one,
		// and a phone that hears of no plan first takes the store for one at home, which nothing in this world serves.
		phone := openUserSdkPhone(ctx, t, world.space, dana.NetworkId, dana.OwnerUserId)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, dana.Owner(), phone.app)
		awaitPassiveVaultT3(t, ctx, "api's word to the phone on where the network's store is", func(context.Context) (bool, error) {
			_, known := phone.app.Core().StorageLimits()
			return known, nil
		})
		if mode := phone.app.Core().StorageMode(); mode != sidecar.StorageModeHosted {
			t.Fatalf("the phone joined a network whose store it takes for %q", mode)
		}
		world.awaitApiProjection(ctx, dana.Owner())
		world.dropFixturePlan(ctx, dana.NetworkId)
		laptop := world.openLaptop(ctx, dana.Owner())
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

		// The processor's account of her metered blocks, from her setup on.
		var customer string
		meter := func() *computetest.FakeStripePaygo { return world.stripe.Paygo(customer) }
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
			if _, _, count, _ := meter().Usage(); count != blocks {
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

		// Only the person's own full sign-in sets it, on ur.io's page or in an app or ur, which name no site (owner
		// decision 1478): ur sets nothing before that sign-in, the SDK's checkout takes no renewal, and the route takes
		// neither a device's sign-in nor a word from another site's page.
		for _, refused := range []struct {
			says string
			args []string
		}{
			// it asks the person for their sign-in at a terminal, and takes none from the device it runs on
			{tierSignInAtTerminal, []string{"compute", "paygo", "on"}},
			{tierSignInAtTerminal, []string{"compute", "paygo", "on", "--cap=40"}},
			// no command of ur's sets a limit by itself, nor the renewal that there was
			{"Usage:", []string{"compute", "paygo", "--cap=40"}},
			{"Usage:", []string{"compute", "auto-renew", "threshold", "--below=5", "--pack=10"}},
		} {
			if output, err := laptop.ur(ctx, refused.args...); err == nil || output != "" || !strings.Contains(err.Error(), refused.says) {
				t.Fatalf("ur %s says %q, %v, want %q", strings.Join(refused.args, " "), output, err, refused.says)
			}
		}
		requirePay3LegacyRefused(ctx, world.computeLedgerStripeFixture, world.client(dana.Owner()), 10, tierBlock)
		on := map[string]any{"on": true}
		limited := session.NewByJwt(dana.NetworkId, dana.OwnerUserId, dana.Name, false, false)
		limited.Limited = true
		for label, caller := range map[string]struct{ bearer, origin string }{
			"a limited sign-in, naming no site":    {"Bearer " + limited.Testing_Sign(), ""},
			"the app's own device":                 {dana.Owner().Bearer(), tierWebOrigin()},
			"the app's own device, naming no site": {dana.Owner().Bearer(), ""},
			"another site's page":                  {web, "https://elsewhere.example"},
			"a page that hides its site":           {web, "null"},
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
		customer, err = rail.ComputeStripeCustomer(ctx, dana.NetworkId, dana.OwnerUserId)
		if err != nil {
			t.Fatal(err)
		}
		// Her card is good for the setup, and declines its first invoice.
		world.stripe.EnablePaygo(&computetest.FakeStripeCard{Label: "dana-meter-card", Behavior: computetest.FakeStripeCardDeclines})
		setLimits := func(change map[string]any) {
			t.Helper()
			status, page := world.webPaygo(ctx, web, tierWebOrigin(), change)
			if status != http.StatusOK || page.CheckoutUrl == "" {
				t.Fatalf("ur.io's form with %v answered HTTP %d, %+v", change, status, page)
			}
			if err := meter().CompleteSetup(); err != nil {
				t.Fatal(err)
			}
			deliverComputeStripeEvent(t, ctx, world.stripe, "checkout.session.completed")
		}
		setLimits(on)
		readPaygo("on", tierDefaultCap, 0, false)
		// The processor charges an invoice about an hour after it makes it. Until
		// then only the product's own limits stop a block.
		meter().KeepDrafts()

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
		// less than a day of it and reads low, as one below $1 does.
		requireSpent := func(blocks int64) {
			t.Helper()
			balance, state := tierMiniGrant+blocks*tierBlock-spent, sidecar.ComputeAccountStateActive
			if balance < spent || balance < computeLedgerCredit {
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
			if block == 1 {
				// A cent under $5 the account is still active. The block comes all the
				// same, since pay as you go doesn't wait for the account to read low.
				requireSpent(0)
			}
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
				if _, err := world.billingPass(ctx, nil); err == nil {
					t.Fatal("a dropped meter event read as sent")
				}
				world.route.beforeForward.Store(nil)
				if _, _, count, _ := meter().Usage(); count != 0 {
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

		// At $50 the processor invoices early. Until that first invoice is paid no
		// block follows, so work that would pass $60 is refused, before the card is
		// charged as after it.
		early := meter().Invoices()
		if _, billAt, _, uninvoiced := meter().Usage(); billAt != 10 || uninvoiced != 0 || len(early) != 1 || early[0].Reason != "subscription_threshold" ||
			early[0].Blocks != 10 || early[0].Amount != 5000 || early[0].Status != "draft" {
			t.Fatalf("the processor invoices at %d blocks and left %d uninvoiced: %+v", billAt, uninvoiced, early)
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

		// She sets a $40 cap and spends on: the month's blocks stay as they are,
		// none is added, and the sheet offers the next plan or her cap on the web.
		setLimits(map[string]any{"on": true, "cap_nano_usd": 40 * computeLedgerCredit})
		readPaygo("on", 40*computeLedgerCredit, 10, false)
		spend(computeLedgerCredit)
		sweep("limited")
		requireSpent(10)
		readPaygo("on", 40*computeLedgerCredit, 10, false)
		if sheet := readUpsell(true); sheet.Sheet != "upgrade" || sheet.Plan != "pro" || !sheet.RaiseCap {
			t.Fatalf("the sheet past the cap: %+v", sheet)
		}
		if sheet := readUpsell(false); sheet.Sheet != "upgrade" || sheet.RaiseCap {
			t.Fatalf("the sheet where the store allows no link: %+v", sheet)
		}

		// The invoice is charged and her card declines. No block comes, already
		// before the processor's word of it.
		if paid, err := meter().Finalize(early[0].Id); err != nil || paid {
			t.Fatalf("the first charge of a declining card: paid %t, %v", paid, err)
		}
		sweep("skipped")
		readPaygo("on", 40*computeLedgerCredit, 10, false)

		// The failure arrives. Its retries run with pay as you go suspended, and
		// nothing is reversed until the failure is final.
		world.advance(time.Second)
		deliverComputeStripeEvent(t, ctx, world.stripe, "invoice.payment_failed")
		readPaygo("suspended", 40*computeLedgerCredit, 10, false)
		requireSpent(10)
		if status, page := world.webPaygo(ctx, web, tierWebOrigin(), on); status == http.StatusOK || page.CheckoutUrl != "" {
			t.Fatalf("a suspended payer opened a new setup: HTTP %d, %+v", status, page)
		}
		if paid, err := meter().Retry(early[0].Id); err != nil || paid {
			t.Fatalf("the retry of a declined invoice: paid %t, %v", paid, err)
		}
		if err := meter().Uncollectible(early[0].Id); err != nil {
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

		// Her log holds her devices and her repo: no plan, block, cap or failed invoice signs anything there.
		world.closing.expect(&caseNetwork{
			network: dana.T3Network, client: dana.Owner().Follower().Client(), files: []*caseRepoFile{note},
			deviceNames: tierDeviceNames(dana.Owner(), map[string]*sidecar.Sidecar{
				"second machine": dana.Clients[1].Sidecar(), "third machine": dana.Clients[2].Sidecar(), "fourth machine": dana.Clients[3].Sidecar(),
				"phone": phone.app.Core(),
			}),
			statements: []string{
				"sidecar_admit by laptop", "sidecar_admit by laptop", "sidecar_admit by laptop", "repo_create by laptop", "repo_grant by laptop",
				"sidecar_admit by laptop",
			},
		})
		world.closing.tierUrSays("laptop", laptop, []string{"compute", "paygo"}, "Pay as you go  suspended",
			"This month  10 blocks of $5.00, $50.00 of $40.00", "Manage on the web  https://ur.io/app/account/compute")
		// the phone closes before the case's close reads it
		word, err = phone.app.Compute().Paygo()
		if err != nil {
			t.Fatal(err)
		}
		world.closing.Screens().Showed("phone", "pay as you go", word)
		world.closing.Screens().Says("phone", "pay as you go", `"state":"suspended"`)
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
			BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats, SeatQuotas: []string{"data"},
		})()
		// room for the six devices of acme's four people, which the purchase reads as the Team's limit
		defer model.Testing_SetEnforceConcurrentClients(true)()
		defer model.Testing_SetConcurrentClientsLimit(userPay6FreeDevices, userPay6TeamDevices)()
		team := buyUserPay6Team(ctx, world.computeLedgerStripeFixture, settings)
		defer worldRunConfigLogEffects(world.T3().Context())()
		note := world.closing.tierNote(ctx, t, team.WorldNetwork)
		networkId := sidecar.Id(team.NetworkId)
		computeledger.RegisterComputeSpendableService("tier-17", computeLedgerStripeBuyer{networkId: networkId})
		controller.InstallComputeAutoRenew()
		world.publishCatalog(ctx, 1)
		ben := addUserPay6Member(ctx, t, team, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		cleo := addUserPay6Member(ctx, t, team, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		dee, deeInvite := addUserPay6InvitedMember(ctx, t, team, "dee", bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 0)
		if err := team.AwaitServerRole(ctx, dee, model.NetworkMemberRoleBillingAdmin); err != nil {
			t.Fatal(err)
		}
		deeDevices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: dee.Root, MemberId: dee.MemberId, Count: 1, Settings: world.configureStripeBuyer})
		if err != nil {
			t.Fatal(err)
		}
		if err := team.AdmitMemberDevices(ctx, dee, deeInvite, deeDevices); err != nil {
			t.Fatal(err)
		}
		workers := slices.Concat(team.Owner.Devices(), ben.Devices(), cleo.Devices())
		for _, device := range slices.Concat(workers, deeDevices) {
			world.awaitApiProjection(ctx, device)
		}
		deeLaptop, cleoLaptop := world.openLaptop(ctx, deeDevices[0]), world.openLaptop(ctx, cleo.Devices()[0])

		// The three people at work hold the Team's seats, a Billing admin none.
		// The processor bills the seats that were bought, whoever holds them.
		now := server.NowUtc()
		requireUserPay6SeatMeter(ctx, t, team.NetworkId, time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC), userPay6IncludedSeats)
		subscription := model.GetLiveTeamSubscription(ctx, team.NetworkId)
		if subscription == nil {
			t.Fatal("acme's paid Team left no subscription")
		}
		meter, err := world.stripe.OpenPaygoAccount(&computetest.FakeStripePaygoArgs{
			CustomerId: subscription.CustomerId, TeamNetworkId: team.NetworkId.String(), Seats: userPay6IncludedSeats,
			TeamSubscriptionId: subscription.SubscriptionId, TeamPeriodEnd: subscription.AnchorTime,
		})
		if err != nil {
			t.Fatal(err)
		}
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
		refuseChange := func(label string, bearer string, reason string, change map[string]any) {
			t.Helper()
			status, page := world.webPaygo(ctx, bearer, tierWebOrigin(), change)
			if status != http.StatusForbidden || page.CheckoutUrl != "" || !strings.Contains(page.refusal, reason) {
				t.Fatalf("%s set Bill compute by usage with %v: HTTP %d, %+v", label, change, status, page)
			}
		}

		// Dee turns on Bill compute by usage with a $300 cap. Cleo may not, and
		// neither may a device, Dee's own included.
		terms := map[string]any{"on": true, "cap_nano_usd": int64(teamCap)}
		refuseChange("Cleo", cleo.Root, router.RolePermissionRefusedMessage, terms)
		refuseChange("Dee's device", deeDevices[0].Bearer(), "", terms)
		readPaygo("off", tierDefaultCap, 0, false)
		status, page := world.webPaygo(ctx, dee.Root, tierWebOrigin(), terms)
		if status != http.StatusOK || page.CheckoutUrl == "" {
			t.Fatalf("Dee's form answered HTTP %d, %+v", status, page)
		}
		if err := meter.CompleteSetup(); err != nil {
			t.Fatal(err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "checkout.session.completed")
		readPaygo("on", teamCap, 0, false)
		if seats, billAt, _, _ := meter.Usage(); meter.Subscription() != subscription.SubscriptionId || seats != userPay6IncludedSeats || billAt != 10 {
			t.Fatalf("the compute item is on %s with %d seats, billed at %d blocks, want the Team's own %s", meter.Subscription(), seats, billAt, subscription.SubscriptionId)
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
		settle := func(months int, blocks int64, fault bool) {
			t.Helper()
			end := meter.PeriodEnd()
			world.advance(end.Sub(world.clock.Now()))
			invoiceId, err := meter.Renew()
			if err != nil {
				t.Fatal(err)
			}
			bills := meter.Invoices()
			bill := bills[len(bills)-1]
			if len(bills) != months || bill.Id != invoiceId || bill.Reason != "subscription_cycle" || bill.Status != "paid" ||
				bill.Seats != userPay6IncludedSeats || bill.Blocks != blocks || bill.BlocksAmount != blocks*500 || bill.Amount != userPay6MonthlyCents+blocks*500 {
				t.Fatalf("after %d months the Team has %d invoices, the last %+v, want its %d seats and %d blocks on it", months, len(bills), bill, int64(userPay6IncludedSeats), blocks)
			}
			if fault {
				if err := world.closing.Surprises().Expect("the fault drops the API's one read of the invoice, which it logs", sidecartest.CaseSurpriseError,
					`Failed to fetch invoice details: Get .*: EOF`, 1, 1); err != nil {
					t.Fatal(err)
				}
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
		}
		settle(1, 9, world.qualification.chaos)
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
		refuseChange("Cleo", cleo.Root, router.RolePermissionRefusedMessage, map[string]any{"on": true, "cap_nano_usd": 500 * computeLedgerCredit})
		refuseChange("Cleo", cleo.Root, router.RolePermissionRefusedMessage, map[string]any{"on": false})
		refuseChange("Cleo's device", cleo.Devices()[0].Bearer(), "", map[string]any{"on": false})
		if output, err := cleoLaptop.ur(ctx, "compute", "paygo", "on", "--cap=500"); err == nil || output != "" || !strings.Contains(err.Error(), tierSignInAtTerminal) {
			t.Fatalf("ur says of Cleo's cap %q, %v, want %q", output, err, tierSignInAtTerminal)
		}
		readPaygo("on", teamCap, 3, true)

		// The next invoice carries the seats again and $15 of blocks.
		settle(2, 3, false)
		readPaygo("on", teamCap, 0, true)
		readBalance(tierProGrant + 3*tierBlock - 25*computeLedgerCredit)

		// The Owner may change the cap as the Billing admin may. The blocks stay an item of the Team's own subscription.
		const ownerCap = 400 * computeLedgerCredit
		status, page = world.webPaygo(ctx, team.Owner.Root, tierWebOrigin(), map[string]any{"on": true, "cap_nano_usd": int64(ownerCap)})
		if status != http.StatusOK || page.CheckoutUrl == "" {
			t.Fatalf("Ana's form answered HTTP %d, %+v", status, page)
		}
		if err := meter.CompleteSetup(); err != nil {
			t.Fatal(err)
		}
		deliverComputeStripeEvent(t, ctx, world.stripe, "checkout.session.completed")
		readPaygo("on", ownerCap, 0, true)
		seats, _, blocks, uninvoiced := meter.Usage()
		if meter.Subscription() != subscription.SubscriptionId || seats != userPay6IncludedSeats || blocks != 12 || uninvoiced != 0 {
			t.Fatalf("after Ana's change the compute item is on %s with %d seats, %d blocks and %d uninvoiced", meter.Subscription(), seats, blocks, uninvoiced)
		}

		// acme's log holds its people, their devices, its own repos and the one it made, and nothing of its bill.
		world.closing.expect(&caseNetwork{
			network: team.T3Network, client: team.Owner.Devices()[0].Follower().Client(), files: []*caseRepoFile{note},
			deviceNames: tierDeviceNames(team.Owner.Devices()[0], map[string]*sidecar.Sidecar{
				"Ana's second machine": team.Owner.Devices()[1].Sidecar(), "Ana's third machine": team.Owner.Devices()[2].Sidecar(),
				"Ben's laptop": ben.Devices()[0].Sidecar(), "Cleo's laptop": cleo.Devices()[0].Sidecar(), "Dee's laptop": deeDevices[0].Sidecar(),
			}),
			statements: []string{
				"repo_create(directory) by laptop", "sidecar_admit by laptop", "sidecar_admit by laptop", "repo_create by laptop",
				"repo_grant by laptop", "member_admit by laptop", "sidecar_admit by laptop", "member_admit by laptop",
				"sidecar_admit by laptop", "member_admit by laptop", "sidecar_admit by laptop",
			},
		})
		for name, laptop := range map[string]*tierLaptop{"Dee's laptop": deeLaptop, "Cleo's laptop": cleoLaptop} {
			world.closing.tierUrSays(name, laptop, []string{"compute", "paygo"}, "Pay as you go  on", "This month  0 blocks of $5.00, $0.00 of $400.00")
		}
	})
}

// TIER-20. Dana reads what a credit buys in her app and at her terminal. The
// seller raises one model's price, cuts another's and changes a context, and
// the list follows within a day. The bench measures a model's cache use and its
// blend follows, a release with another local model changes the first row, and a
// call admitted before a raise is charged the price it was shown.
func TestE2eUserTier20(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newTierWholeClose(t, "TIER-20", false)
	qualification := readTierQualification(t, "TIER-20", "default", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newTierLedgerWorld(t, closing)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), ledger.HostsSettings().CaseTimeout)
		defer cancel()
		dana := ledger.addNetwork(ctx, "dana", 1, nil)
		note := closing.tierNote(ctx, t, dana)
		laptop := openTierLaptop(ctx, t, dana.Owner())
		world := newTierPriceWorld(t, ctx, ledger)
		table := func() []*tierPriceModel {
			world.seller.stateLock.Lock()
			defer world.seller.stateLock.Unlock()
			return slices.Clone(world.seller.models)
		}
		const (
			gemma  = "E2B on phones · E4B on laptops · E4B on desktops"
			larger = "E2B on phones · E4B on laptops · 12B or 26B A4B on desktops"
		)

		// The first hour lists the design's prices of 2026-12-16.
		start := world.jobClock.Now()
		world.hour(ctx)
		first := world.read(ctx, laptop)
		before := table()
		first.requireModels(t, "the first list", before, nil)
		first.requireLocal(t, "Gemma 4", "32K", gemma, false)
		first.requireRates(t)
		first.requireCard(t, "the first list", start, before)
		if devices := first.list.LocalModel.Devices; len(devices) != 3 || devices[1].DeviceClass != "laptop" || devices[1].MemoryGib != 16 ||
			devices[0].ContextWindow != 32*tierKib || devices[1].ContextWindow != 32*tierKib || devices[2].ContextWindow != 32*tierKib || devices[2].MemoryGib != 16 {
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
		// and the model's place on the list follow it once the processes read the
		// policy that says so.
		world.publishPolicy(2, map[string][]sidecar.InferBenchCache{tierPriceQwen38: {
			{TaskType: "code", Strength: "strong", InputTokens: 3000, CachedTokens: 1200}, {TaskType: "research", Strength: "weak", InputTokens: 1000, CachedTokens: 800},
		}})
		world.awaitPolicy(ctx, 2)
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
		restore := controller.Testing_UseComputeTierLocalRelease(t, []byte(tierLargerLocalRelease))
		world.read(ctx, laptop).requireLocal(t, "Gemma 4", "32K–128K", larger, false)
		restore()
		restore = controller.Testing_UseComputeTierLocalRelease(t, []byte(tierOtherLocalRelease))
		world.read(ctx, laptop).requireLocal(t, "Juniper 2", "32K–96K", "S on phones · M on laptops · L on desktops", true)
		restore()
		world.read(ctx, laptop).requireLocal(t, "Gemma 4", "32K", gemma, false)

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
		closing.expect(tierSoloNetwork(dana, note))
		closing.tierUrSays("laptop", laptop, []string{"compute", "plan", "--prices"},
			append(world.read(ctx, laptop).names(), "Gemma 4  Local · free", gemma)...)
		closing.finish(ctx, t)
	})

	// A call is charged the prices of the catalog version it was admitted under.
	// It runs in a world of its own, with a seller that answers.
	charged := newTierWholeClose(t, "TIER-20", false)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newTierLedgerWorld(t, charged)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), ledger.HostsSettings().CaseTimeout)
		defer cancel()
		world := newDirectComputeWorld(t, ctx, ledger)
		early := world.addCallers(ctx, "dana", 1)[0]
		note := charged.tierNote(ctx, t, world.Networks()[0])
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
		first, second := tierSoloNetwork(world.Networks()[0], note), world.Networks()[1]
		first.statements = slices.Insert(first.statements, 0, "repo_create(vault) by laptop")
		charged.expect(first, &caseNetwork{
			network: second.T3Network, client: second.Owner().Follower().Client(), draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			deviceNames: map[sidecar.Id]string{second.Owner().Sidecar().Identity().SidecarId: "Sam's laptop"},
			statements:  []string{"repo_create(vault) by Sam's laptop"},
		})
		charged.finish(ctx, t)
	})
	qualification.finish(t)
}

// TIER-18. A visitor on ur.io/products, dana in her app and dana at her
// terminal read the same six plans in one order, at one price and by one name.
// The page makes the owner's claims in the owner's words, and its stack opens
// each layer uncovered, closes on the network, and stands still for a visitor
// who asked for less motion. A fault run drops the page's live reads, and it
// shows no price until a press reads them again.
func TestE2eUserTier18(t *testing.T) {
	requireUserSdkFixture(t)
	requireTierSite(t)
	closing := newTierWholeClose(t, "TIER-18", false)
	qualification := readTierQualification(t, "TIER-18", "node", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newTierLedgerWorld(t, closing)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), tierSiteTimeout)
		defer cancel()
		dana := ledger.addNetwork(ctx, "dana", 1, nil)
		note := closing.tierNote(ctx, t, dana)
		laptop := openTierLaptop(ctx, t, dana.Owner())
		// The test's stack has no pro.yml, and a plan without a price is shown without one.
		defer tierStoresSellPlans()()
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
		if qualification.chaos {
			site.requireUnread(t)
			qualification.faults++
			site.forget()
		}

		before, _ := site.feedReads()
		page := site.open(1280, 900, true)
		page.plans().requirePlans(t, sheet)
		page.requireStack(t)
		var tabs struct{ Tabs, Missed []string }
		page.evaluate(`tierPage.tabs()`, &tabs)
		if len(tabs.Tabs) < 3 || len(tabs.Missed) != 0 {
			t.Fatalf("of the phone's tabs %q a press misses %q", tabs.Tabs, tabs.Missed)
		}
		page.close()
		if answered, _ := site.feedReads(); answered != before+1 {
			t.Fatalf("one page read its plans %d times", answered-before)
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
		closing.expect(tierSoloNetwork(dana, note))
		names := []string{}
		for _, plan := range tierSheetPlans() {
			names = append(names, plan.name)
		}
		closing.tierUrSays("laptop", laptop, []string{"compute", "plan"}, names...)
		closing.finish(ctx, t)
	})
	qualification.finish(t)
}

// TIER-20, Also: the words only ur.io/products has. The page shows the list
// dana's app reads, live and in the owner's words, its raw prices behind a tap,
// and follows the seller's raise and the release's local model.
func TestE2eUserTier20Page(t *testing.T) {
	requireUserSdkFixture(t)
	requireTierSite(t)
	closing := newTierWholeClose(t, "TIER-20", false)
	qualification := readTierQualification(t, "TIER-20", "default", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newTierLedgerWorld(t, closing)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), tierSiteTimeout)
		defer cancel()
		dana := ledger.addNetwork(ctx, "dana", 1, nil)
		note := closing.tierNote(ctx, t, dana)
		laptop := openTierLaptop(ctx, t, dana.Owner())
		// The test's stack has no pro.yml, and the page shows the plans beside the prices.
		defer tierStoresSellPlans()()
		world := newTierPriceWorld(t, ctx, ledger)
		start := world.jobClock.Now()
		world.hour(ctx)
		site := openTierSite(t, world.apiOrigin(), world.T3().Api().Transport())
		if qualification.chaos {
			site.requireUnread(t)
			qualification.faults++
		}

		const (
			gemma    = "E2B on phones · E4B on laptops · E4B on desktops"
			contexts = "Context: phones, 16 GB laptops, and 16 GB desktops 32K"
		)
		show := func(label string) (*tierPriceReading, *tierPage) {
			reading := world.read(ctx, laptop)
			reads, _ := site.feedReads()
			site.forget()
			page := site.open(1280, 900, true)
			page.evaluate(fmt.Sprintf(`tierPage.until(() => tierPage.prices().models.length === %d)`, len(reading.list.Models)), nil)
			if now, _ := site.feedReads(); now == reads {
				t.Fatalf("%s: the page shows a list it did not read", label)
			}
			page.prices(t, false, "").requireModels(t, reading)
			t.Logf("TIER-20: %s", label)
			return reading, page
		}
		reading, page := show("the first list")
		// The plan comparison beside it says which plan runs what, and what each pays for it.
		word, err := laptop.compute.Tiers()
		page.plans().requirePlans(t, tierDecode[sidecar.ComputeTiers](t, "the app's plan sheet", word, err))
		shut := page.prices(t, false, "")
		shut.requireRates(t)
		shut.requireLocal(t, "Gemma 4", gemma, "32K", contexts, false)
		shut.requireCard(t, reading, start)
		open := page.prices(t, true, `[data-open] thead button`)
		open.requireModels(t, reading)
		open.requireLocal(t, "Gemma 4", gemma, "32K", contexts, false)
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

		// Another release's local models: larger ones on desktops, and one with remote harnesses.
		restore := controller.Testing_UseComputeTierLocalRelease(t, []byte(tierLargerLocalRelease))
		_, page = show("larger local models")
		page.prices(t, true, `[data-open] thead button`).requireLocal(t, "Gemma 4", "E2B on phones · E4B on laptops · 12B or 26B A4B on desktops",
			"32K–128K", "Context: phones and 16 GB laptops 32K · desktops up to 128K", false)
		page.close()
		restore()
		restore = controller.Testing_UseComputeTierLocalRelease(t, []byte(tierOtherLocalRelease))
		defer func() { restore() }()
		reading, page = show("another local model")
		page.prices(t, true, `[data-open] thead button`).requireLocal(t, "Juniper 2", "S on phones · M on laptops · L on desktops", "32K–96K",
			"Context: phones and 16 GB laptops 32K · desktops up to 96K", true)
		page.close()
		closing.expect(tierSoloNetwork(dana, note))
		closing.tierUrSays("laptop", laptop, []string{"compute", "plan", "--prices"},
			append(reading.names(), "Juniper 2  Local · free", "S on phones · M on laptops · L on desktops")...)
		closing.finish(ctx, t)
	})
	qualification.finish(t)
}

// TIER-19. Dana's hosted store is charged by the hour on her balance. Compute Mini holds 120 GB of hers, her search
// index included: a day of it is 0.197 credits, on the network's own line and from no budget, and 50 GB more cost more
// from the next hour. When her balance runs out the store goes read-only: she reads, exports and erases, and may add
// nothing. Her plan goes on, so no day is named for her files. On day 20 she tops up, writes again and has lost nothing.
func TestE2eUserTier19(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	closing := newTierWholeClose(t, "TIER-19", false)
	qualification := readUserTierStorageQualification(t, "TIER-19")
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserTierStorageSettings()
		settings.GrantNanoUsd, settings.PurchaseNanoUsd = 5*computeLedgerCredit, 10*computeLedgerCredit
		settings.Configure = closing.join
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		dana := newUserTierStorageOwner(ctx, t, world, binary)
		defer dana.phone.close(t)
		networkId := dana.network.NetworkId
		world.setPlan(ctx, networkId, computemodel.ComputeTierLevelMini)
		jobs := newUserTierStorageJobs(ctx, t, world)
		defer jobs.close()

		dana.repoId = dana.createRepo(ctx, "Film archive")
		reels := world.write(ctx, dana.laptop, dana.repoId, "reels", 1, 12)
		papers := dana.tierWritePapers(ctx, closing)
		// the phone's own list is stored and charged like any file, so it is there before the first count
		dana.tierAwaitPhoneList(ctx)
		index := dana.tierIndexNotes(ctx, dana.repoId)
		held := world.count(ctx, networkId)
		world.scale(held, 120)

		// 1. An hour passes, then a day. The hour's price is that of the bytes evs counted for it, to the nano-USD: on the
		// balance and in the reserve (balance.hour), and in the app and ur.
		balance := dana.balance()
		balance.hour(ctx)
		hour := balance.chargedNanoUsd
		if got := tierFineCredits(hour); got != "0.00822" {
			t.Fatalf("an hour of 120 GB is %s credits, want 0.00822", got)
		}
		if without := world.hourPrice(balance.heldByteCount - index); hour <= without {
			t.Fatalf("the search index's %d bytes cost nothing: %d nano-USD with them, %d without", index, hour, without)
		}
		dana.checkBalance(ctx, balance.nanoUsd)
		world.checkTierStorageSpend(ctx, dana.phone.app.Compute(), dana.tierCli(ctx), hour, 1)
		qualification.outage(t, world)
		for range 23 {
			balance.hour(ctx)
		}
		if got := tierFineCredits(24 * world.hourPrice(held)); got != "0.19726" {
			t.Fatalf("a day of 120 GB is %s credits, want 0.19726", got)
		}
		// Every hour cost what the store held then, which the network's own upkeep may have grown by a few bytes.
		world.checkTierStorageSpend(ctx, dana.phone.app.Compute(), dana.tierCli(ctx), balance.chargedNanoUsd, 24)

		// Dana adds 50 GB, and the next hour charges for them.
		reels = append(reels, world.write(ctx, dana.laptop, dana.repoId, "more-reels", 2, 5)...)
		balance.hour(ctx)
		grown := world.hourPrice(balance.heldByteCount)
		if got := tierFineCredits(grown); got != "0.01164" {
			t.Fatalf("an hour of 170 GB is %s credits, want 0.01164", got)
		}
		dana.checkBalance(ctx, balance.nanoUsd)
		world.checkTierStorageSpend(ctx, dana.phone.app.Compute(), dana.tierCli(ctx), balance.chargedNanoUsd, 25)

		// 3. Dana spends the rest on models. The laptop's whole daily budget is there for one call: no hour of storage
		// drew it.
		world.tierTopUp(ctx, networkId, "tier-19-models", tierDeviceDayNanoUsd-balance.nanoUsd)
		dana.call(ctx, tierDeviceDayNanoUsd)
		world.book(ctx, sidecar.Id(networkId), 1)
		runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
		suspendedAt := world.clock.Now()
		shown := world.appBalance(dana.phone.app)
		if shown.State != sidecar.ComputeAccountStateSuspended || shown.BalanceNanoUsd != 0 || shown.StorageDeleteTime != nil {
			t.Fatalf("with nothing left to spend the app shows %+v", shown)
		}
		if warning := world.appStorageWarning(dana.phone.app); warning != nil {
			t.Fatalf("the app warns of a deletion while the plan runs: %+v", warning)
		}
		if status := world.cliStatus(ctx, dana.cli, shown); !strings.Contains(status, "suspended") || strings.Contains(status, "due for deletion") {
			t.Fatalf("ur compute status does not say what the suspension does:\n%s", status)
		}
		dana.checkReadOnly(ctx, dana.repoId, reels[0])
		dana.tierAppRefused(ctx, dana.repoId)
		dana.tierExportPapers(ctx, closing, papers)
		dana.tierErasePaper(ctx, papers)

		// Nineteen days and more go by; on day 20 she tops up.
		for world.clock.Now().Before(suspendedAt.Add(20 * 24 * time.Hour)) {
			if !world.tierSuspendedHour(ctx, networkId, jobs) {
				t.Fatalf("the hour to %s was not paid", world.clock.Now())
			}
		}
		if warning := world.appStorageWarning(dana.phone.app); warning != nil || world.appBalance(dana.phone.app).StorageDeleteTime != nil {
			t.Fatalf("on day 20 the app names a day for her files: %+v", warning)
		}
		// Enough for the 30 days set aside anew and the days after.
		const topUp = 20 * computeLedgerCredit
		world.tierTopUp(ctx, networkId, "tier-19-day-20", topUp)
		runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
		shown = world.appBalance(dana.phone.app)
		if shown.State != sidecar.ComputeAccountStateActive || shown.BalanceNanoUsd != topUp || shown.StorageDeleteTime != nil ||
			world.appStorageWarning(dana.phone.app) != nil {
			t.Fatalf("after the top-up the app shows %+v", shown)
		}
		// The next hour takes the network off evs's over-limit list, which evs reads as it starts.
		world.passHour(ctx, networkId)
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		reels = append(reels, world.write(ctx, dana.laptop, dana.repoId, "after-the-top-up", 3, 1)...)

		// Past the 30 days that the first reserve would have paid, everything is there.
		for world.clock.Now().Before(suspendedAt.Add(32 * 24 * time.Hour)) {
			if !world.tierSuspendedHour(ctx, networkId, jobs) {
				t.Fatalf("the hour to %s was not paid", world.clock.Now())
			}
		}
		if deletedAt := world.storageDeletedAt(ctx, networkId); deletedAt != nil {
			t.Fatalf("the store was deleted at %s after the top-up", deletedAt)
		}
		dana.tierReadAll(ctx, dana.repoId, reels...)
		if shown = world.appBalance(dana.phone.app); shown.State != sidecar.ComputeAccountStateActive {
			t.Fatalf("on day 32 the app shows %+v", shown)
		}
		if _, _, absorbed := world.charged(ctx, networkId); absorbed != 0 {
			t.Fatalf("%d nano-USD of storage went unpaid", absorbed)
		}

		// Every file she wrote is one version, the refused ones are none, and her log has nothing about the 20 days.
		client, err := dana.laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		film, files := client.Repo(dana.repoId), []*caseRepoFile{}
		for _, path := range reels {
			files = append(files, &caseRepoFile{repo: film, path: path, versions: []*caseFileWrite{{"laptop", world.storage.FileByteCount}}})
		}
		for _, refused := range []string{"late.txt", "late-from-the-phone.txt"} {
			if _, err := film.ReadHead(ctx, &sidecar.EvsReadArgs{Path: refused, Fresh: true}, &bytes.Buffer{}); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
				t.Fatalf("the file the read-only store refused, %s, reads with %v", refused, err)
			}
		}
		files = append(files, &caseRepoFile{repo: papers.repo, path: tierPaperKept, versions: []*caseFileWrite{{"laptop", len(tierPaperKeptText)}}})
		closing.expect(&caseNetwork{
			network: dana.network.T3Network, client: dana.laptop.Follower().Client(), files: files,
			deviceNames: tierDeviceNames(dana.laptop, map[string]*sidecar.Sidecar{"phone": dana.phone.app.Core()}),
			statements: []string{
				"sidecar_admit by laptop", "repo_create by phone", "repo_grant by laptop", "repo_create by laptop", "repo_grant by laptop",
			},
		})
		closing.Screens().Says("laptop", "the exported papers", tierPaperKept, strings.TrimSpace(tierPaperKeptText), strings.TrimSpace(tierPaperErasedText))
		closing.tierAppSays("phone", "balance", dana.phone.app.Compute().Balance, `"state":"active"`)
		closing.finish(ctx, t)
	})
	qualification.report(t)
}

// TIER-19, the Team. acme holds 300 GB hosted and lets its balance run out for 31 days. While its Team goes on nothing is
// deleted and nobody is named a day. Then the Team ends too, and nothing pays for the files. Its Owner and Billing admin
// are told by mail at once, and again 30, 14, 7 and 1 days ahead, and a member is not; every laptop of the Team shows the
// day. Every file reads until then, and then the files are deleted.
func TestE2eUserTier19Team(t *testing.T) {
	requireUserSdkFixture(t)
	requireUserTierStorageCli(t)
	closing := newTierWholeClose(t, "TIER-19", false)
	qualification := readUserTierStorageQualification(t, "TIER-19")
	e2eTestEnv().Run(t, func(t testing.TB) {
		mailbox := &pay3BillingMailbox{}
		sender := controller.GetAWSMessageSender()
		controller.SetMessageSender(mailbox)
		defer controller.SetMessageSender(sender)
		storage := defaultUserTierStorageSettings()
		storage.CaseTimeout = 8 * time.Minute
		storage.Configure = func(settings *WorldSettings) {
			closing.join(settings)
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  downgrade_grace: {mode: on}")
		}
		world := newUserTierStorageWorld(t, storage)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount = "acme", 1
		// longer than the 31 days, by the worker's clock too
		settings.GrantPeriod = 60 * 24 * time.Hour
		// the days pass by the worker's clock, and a device asks api for its plan by its own
		settings.OwnerDeviceSettings = func(_ string, settings *sidecar.SidecarSettings) {
			settings.Storage.Device.LimitsRefreshInterval = userHome8LimitsInterval
		}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		// the Team's own plan stores nothing either, so the credit pays for all 300 GB (newUserTierStorageWorld), from the
		// first byte on
		settings.SidecarLimits["storage"] = 0
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		networkId := team.NetworkId
		const bought = 20 * computeLedgerCredit
		world.credit(ctx, networkId, computemodel.ComputeLotKindPurchase, bought)
		world.awaitCredited(ctx, networkId)
		dee := addUserPay6Member(ctx, t, team, "dee", bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 1)
		ben := addUserPay6Member(ctx, t, team, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		if err := team.AwaitServerRole(ctx, dee, model.NetworkMemberRoleBillingAdmin); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		for _, member := range []*WorldTeamMember{team.Owner, dee, ben} {
			world.awaitApiProjection(ctx, member.Devices()[0])
		}
		people := []*tierStorageMember{
			openTierStorageMember(ctx, t, world, team.Owner, "Ana", true),
			openTierStorageMember(ctx, t, world, dee, "Dee", true),
			openTierStorageMember(ctx, t, world, ben, "Ben", false),
		}
		billing := []string{team.Owner.Email, dee.Email}
		slices.Sort(billing)
		jobs := newUserTierStorageJobs(ctx, t, world)
		defer jobs.close()
		ana := tierTeamOwner(t, world, team)
		closing.tierNote(ctx, t, team.WorldNetwork)
		repoId, err := team.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, team.WorldNetwork, repoId)
		library := world.write(ctx, ana.laptop, repoId, "library", 1, 10)
		held := world.count(ctx, networkId)
		world.scale(held, 300)

		// The hour is charged on the Team's shared balance, and what is left of it goes on models.
		world.hour(ctx, networkId)
		hour, reserve := world.hourPrice(held), world.reservePrice(held)
		if got := tierFineCredits(hour); got != "0.02055" {
			t.Fatalf("an hour of 300 GB is %s credits, want 0.02055", got)
		}
		for _, person := range people {
			person.checkStorageSpend(ctx, t, world, hour, 1)
			if warning := world.appStorageWarning(person.laptop.app); warning != nil {
				t.Fatalf("%s is warned while acme pays: %+v", person.name, warning)
			}
		}
		if left := world.appBalance(people[0].laptop.app); left.BalanceNanoUsd != bought-hour-reserve || left.AvailableNanoUsd != left.BalanceNanoUsd {
			t.Fatalf("after the hour acme's balance is %+v with the reserve %+v, want %d", left, left.StorageReserve, bought-hour-reserve)
		}
		ana.call(ctx, bought-hour-reserve)
		world.book(ctx, sidecar.Id(networkId), 1)
		runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
		suspendedAt := world.clock.Now()
		if spent := world.appBalance(people[0].laptop.app); spent.State != sidecar.ComputeAccountStateSuspended || spent.StorageDeleteTime != nil {
			t.Fatalf("acme's store, suspended %s, shows %+v with the reserve %+v", suspendedAt, spent, spent.StorageReserve)
		}
		ana.checkReadOnly(ctx, repoId, library[0])

		// 4. The balance stays out for 31 days while the Team goes on. What was set aside pays for 30 of them, all but what the
		// last of them held beyond it, and the hours after cost nothing. Nothing is deleted, and nobody is told of a day.
		planEnd := newUserTierPlanEnd(world, ana, mailbox)
		planEnd.recipients, planEnd.files = billing, map[sidecar.Id][]string{repoId: library}
		planEnd.devices = []*sidecart3.T3Device{ana.laptop, dee.Devices()[0], ben.Devices()[0]}
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT network_name FROM network WHERE network_id = $1`, networkId).Scan(&planEnd.team))
		})
		paidUntil, unpaid := suspendedAt.Add(world.settings.StorageSuspendDeleteAfter), false
		for hours := range int64(31 * 24) {
			paid, now := world.tierSuspendedHour(ctx, networkId, jobs), world.clock.Now()
			if !paid && now.Before(paidUntil.Add(-24*time.Hour)) || paid && paidUntil.Before(now) {
				t.Fatalf("the hour to %s was paid %t, and what was set aside pays until %s", now, paid, paidUntil)
			}
			unpaid = unpaid || !paid && !paidUntil.Before(now)
			planEnd.pass(ctx)
			if hours%24 == 0 {
				for _, person := range people {
					person.checkNoWarning(ctx, t, world)
				}
				ana.tierReadAll(ctx, repoId, library[int(hours/24)%len(library)])
			}
			if hours == 15*24 {
				qualification.outage(t, world)
			}
		}
		if state := jobs.repo(ctx, networkId, repoId).GetState(); state != protocol.EvsRepoState_EVS_REPO_ACTIVE {
			t.Fatalf("after 31 days without a balance, and with its Team, acme's repo is %s", state)
		}

		// 5. The Team ends as well. Who may pay is told at once and before the day, and then the files go.
		planEnd.endTeam(ctx)
		planEnd.pass(ctx)
		if !slices.Equal(planEnd.toldDays, []int{90}) {
			t.Fatalf("at the Team's end the notices gave %v days", planEnd.toldDays)
		}
		ana.checkReadOnly(ctx, repoId, library[0])
		for _, person := range people {
			closing.Screens().Showed(person.name+"'s laptop", "ur compute status", person.checkNoWarning(ctx, t, world))
		}
		planEnd.runOut(ctx, jobs)
		if !slices.Equal(planEnd.toldDays, []int{90, 30, 14, 7, 1}) || planEnd.rounds != 1 {
			t.Fatalf("acme was told %v days ahead, in %d times of days", planEnd.toldDays, planEnd.rounds)
		}
		if object := jobs.repo(ctx, networkId, repoId); object.GetState() != protocol.EvsRepoState_EVS_REPO_SHREDDED {
			t.Fatalf("the deleted store kept the repo as %s", object.GetState())
		}
		// a device takes a deleted repo out of the log only while somebody pays for the storage again, as api last told it
		// (owner decision 1504)
		awaitPassiveVaultT3(t, ctx, "Ana's laptop to hear that acme's plan ended", func(context.Context) (bool, error) {
			return ana.laptop.Sidecar().StorageStatus().PlanEnd != nil, nil
		})
		// evs may answer from a repo's state for 5 s. The shred waited that out on the case's clock, which evs does not
		// run on, so evs starts again, and refuses the store by what became of it.
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		client, err := ana.laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		var body bytes.Buffer
		if _, err := client.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: library[0], Fresh: true}, &body); !sidecar.IsEvsRefusal(err, protocol.EvsRefusalCode_EVS_REFUSAL_SHREDDING) || body.Len() != 0 {
			t.Fatalf("the deleted store answered a read with %d bytes: %v", body.Len(), err)
		}
		if amount, _, absorbed := world.charged(ctx, networkId); absorbed != 0 || amount <= hour || hour+reserve < amount || unpaid && amount != hour+reserve {
			t.Fatalf("acme's storage cost %d nano-USD with %d unpaid, want an hour's %d and no more than the %d set aside", amount, absorbed, hour, reserve)
		}
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.laptop.Follower().Client(), draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			deviceNames: tierDeviceNames(ana.laptop, map[string]*sidecar.Sidecar{
				"Dee's laptop": dee.Devices()[0].Sidecar(), "Ben's laptop": ben.Devices()[0].Sidecar(),
			}),
			statements: []string{
				"repo_create(directory) by laptop", "member_admit by laptop", "sidecar_admit by laptop", "member_admit by laptop", "sidecar_admit by laptop",
				"repo_create by laptop", "repo_grant by laptop", "repo_create by laptop", "repo_grant by laptop",
			},
		})
		for _, person := range people {
			closing.Screens().Says(person.name+"'s laptop", "ur compute status", "suspended")
		}
		closing.finish(ctx, t)
	})
	qualification.report(t)
}

// TIER-22's routing: Sam's home server routes his LAN on his Community network exactly as on his Pro one, each route
// after his approval and for the device his policy names alone, and the Pro network's route outlives its plan.
func TestE2eUserTier22Routes(t *testing.T) {
	requireLoopbackOnly(t, "the hosted route fixture")
	closing := newTierClose(t, "TIER-22", false)
	run := readUserTierStorageQualification(t, "TIER-22")
	e2eTestEnv().Run(t, func(t testing.TB) {
		runUserTier22Routes(t, closing, run)
	})
	run.report(t)
}

// TIER-23. Hosted storage keeps 30 days of what the network holds set aside. Dana's 100 GB, 20 GB of it old versions
// of files she deleted, set aside 4.93 credits at the first hour. The hour's storage draws the reserve and the
// balance fills it again, the month's grant first. A model call, a web search and an enclave never touch it.
func TestE2eUserTier23(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	closing := newTierClose(t, "TIER-23", false)
	qualification := readUserTierStorageQualification(t, "TIER-23")
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserTierStorageSettings()
		settings.Configure = closing.join
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		dana := newUserTierStorageOwner(ctx, t, world, binary)
		defer dana.phone.close(t)
		networkId := dana.network.NetworkId
		closing.tierNote(ctx, t, dana.network)

		dana.repoId = dana.createRepo(ctx, "Studio archive")
		world.write(ctx, dana.laptop, dana.repoId, "sessions", 1, 8)
		old := world.write(ctx, dana.laptop, dana.repoId, "drafts", 2, 2)
		// the phone's own list is stored and charged like any file, so it is there before the first count
		dana.tierAwaitPhoneList(ctx)
		before := world.count(ctx, networkId)
		world.remove(ctx, dana.laptop, dana.repoId, old...)
		held := world.count(ctx, networkId)
		if held < before || held < int64(10*world.storage.FileByteCount) {
			t.Fatalf("the store counts %d bytes after the two files were deleted, %d before: their old versions are held", held, before)
		}
		// The case's 100 GB is what Dana's store really holds.
		world.scale(held, 100)
		if app := world.appBalance(dana.phone.app); app.StorageReserve != nil || app.BalanceNanoUsd != dana.credits {
			t.Fatalf("before the first hour the balance is %+v", app)
		}

		// 1. An hour passes.
		hour, reserve := world.hourPrice(held), world.reservePrice(held)
		if userTierStorageCredits(reserve) != "4.93" {
			t.Fatalf("100 GB sets %d nano-USD aside, not 4.93 credits", reserve)
		}
		world.hour(ctx, networkId)
		balance := dana.credits - hour - reserve
		dana.checkReserve(ctx, held, reserve, 0)
		status := dana.checkBalance(ctx, balance)
		if !strings.Contains(status, "Storage reserve  4.93") {
			t.Fatalf("ur compute status does not show the 4.93 credits set aside:\n%s", status)
		}
		qualification.outage(t, world)

		// The other services spend the same balance and leave the reserve alone.
		enclaveId, monthReserve := dana.reserveEnclave(ctx)
		balance -= monthReserve
		dana.checkBalance(ctx, balance)
		call, search := 40*computemodel.ComputeCreditNanoUsd/1000, 7*computemodel.ComputeCreditNanoUsd/1000
		dana.call(ctx, call)
		dana.search(ctx, search)
		dana.runEnclave(ctx, enclaveId)
		world.book(ctx, sidecar.Id(networkId), 3)
		balance -= call + search
		dana.checkReserve(ctx, held, reserve, 0)

		// 2. ur compute status lists the storage reserve beside the enclave's month.
		status = dana.checkBalance(ctx, balance)
		storageLine := strings.Index(status, "Storage reserve  4.93")
		enclaveLine := strings.Index(status, "Enclave "+enclaveId.String()+"  ")
		if storageLine < 0 || enclaveLine < 0 {
			t.Fatalf("ur compute status does not list both reserves:\n%s", status)
		}

		// The next hour draws the reserve and fills it again from the month's grant, not from what Dana bought.
		grant := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription)
		purchase := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindPurchase)
		world.hour(ctx, networkId)
		balance -= hour
		dana.checkReserve(ctx, held, reserve, hour)
		dana.checkBalance(ctx, balance)
		if left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription); left != grant-hour {
			t.Fatalf("the hour drew %d nano-USD of the month's grant, want %d", grant-left, hour)
		}
		if left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindPurchase); left != purchase || purchase != world.storage.PurchaseNanoUsd {
			t.Fatalf("the hour drew the credits Dana bought while her grant had some left: %d of %d", left, purchase)
		}
		if amount, count, absorbed := world.charged(ctx, networkId); amount != 2*hour || count != 2 || absorbed != 0 {
			t.Fatalf("two hours charged %d nano-USD in %d rows with %d absorbed, want %d", amount, count, absorbed, 2*hour)
		}

		checkUserTier23Pro(ctx, t, world, binary)
		checkUserTier23Community(ctx, t, world)
		closing.finish(ctx, t)
	})
	qualification.report(t)
}

// A network that fell from its compute plan and kept Pro keeps its 20 GB hosted on credits, and holds the same
// reserve: 0.99 credits.
func checkUserTier23Pro(ctx context.Context, t testing.TB, world *userTierStorageWorld, binary string) {
	t.Helper()
	// Ben holds few enough credits that a device's budget of calls for a day spends them all.
	storage, bens := *world.storage, *world
	storage.GrantNanoUsd, storage.PurchaseNanoUsd = 5*computemodel.ComputeCreditNanoUsd, 10*computemodel.ComputeCreditNanoUsd
	bens.storage = &storage
	world = &bens
	ben := newUserTierStorageOwner(ctx, t, world, binary)
	defer ben.phone.close(t)
	networkId := ben.network.NetworkId
	ben.repoId = ben.createRepo(ctx, "Client films")
	world.write(ctx, ben.laptop, ben.repoId, "films", 3, 2)
	ben.tierAwaitPhoneList(ctx)
	world.endPlan(ctx, networkId)
	if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Hosted || plan.Tier != model.NetworkTierPro {
		t.Fatalf("after the compute plan ended the network is on %s with a hosted store %t", plan.Tier, plan.Hosted)
	}
	held := world.count(ctx, networkId)
	reserve, hour := world.reservePrice(held), world.hourPrice(held)
	if userTierStorageCredits(reserve) != "0.99" {
		t.Fatalf("the Pro network's %d bytes set %d nano-USD aside, not 0.99 credits", held, reserve)
	}
	world.hour(ctx, networkId)
	ben.checkReserve(ctx, held, reserve, 0)
	left := ben.credits - hour - reserve
	ben.checkBalance(ctx, left)

	// What is set aside pays for storage alone. A call the balance and the reserve together would cover is refused, and
	// once the balance is spent the network is suspended with the 0.99 credits still beside it.
	refused, err := world.holdInference(ctx, ben.laptop, left+1)
	if err != nil || refused == nil || refused.Admitted || refused.Refusal == nil || refused.Refusal.Reason != computeledger.ComputeRefusalBalance {
		t.Fatalf("a call for one nano-USD more than the balance, which the reserve would have paid: %+v, %v", refused, err)
	}
	ben.call(ctx, left)
	world.book(ctx, sidecar.Id(networkId), 1)
	runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
	spent := world.appBalance(ben.phone.app)
	if spent.State != sidecar.ComputeAccountStateSuspended || spent.BalanceNanoUsd != 0 || spent.AvailableNanoUsd != 0 ||
		spent.StorageReserve == nil || spent.StorageReserve.AmountNanoUsd != reserve {
		t.Fatalf("with the balance spent beside the reserve the app shows %+v and the reserve %+v", spent, spent.StorageReserve)
	}
	ben.checkReserve(ctx, held, reserve, 0)
}

// A Community network keeps its files on its own island: the hosted store charges it nothing and sets nothing aside,
// even where it has credits.
func checkUserTier23Community(ctx context.Context, t testing.TB, world *userTierStorageWorld) {
	t.Helper()
	person, err := world.NewPerson(ctx, "sam")
	if err != nil {
		t.Fatal(err)
	}
	network, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: person.Name, NetworkId: person.PersonalNetworkId, OwnerUserId: person.UserId,
		OwnerMemberId: sidecar.Id(person.UserId), Root: person.PersonalRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
		t.Fatalf("Sam's network is on %s, not Community", tier)
	}
	// his laptop, online and unlocked, whose store is its own island as HOME-1's is
	laptop, _ := openUserHome1Desktop(ctx, t, world.space, strings.TrimPrefix(person.PersonalRoot, "Bearer "), "Sam's passphrase")
	defer laptop.close(t)
	credits := 5 * computemodel.ComputeCreditNanoUsd
	world.credit(ctx, network.NetworkId, computemodel.ComputeLotKindPurchase, credits)
	island := userHome1Files(t, laptop.app.Core().LocalStore())
	const text = "Sam's rehearsal notes, kept at home\n"
	if err := writeUserHome1File(island, "notes.txt", strings.NewReader(text)); err != nil {
		t.Fatal(err)
	}
	world.count(ctx, network.NetworkId)
	world.hour(ctx)
	// whatever the hour asked of his network's shard is on the ledger before it is read
	world.bookNetworks(ctx, sidecar.Id(network.NetworkId))
	// his account's own read: a laptop that filed nothing with the hosted service has no token of its own for it
	status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/compute/balance", person.PersonalRoot, nil)
	balance := &sidecar.ComputeBalance{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, balance) != nil ||
		balance.StorageReserve != nil || balance.BalanceNanoUsd != credits || balance.AvailableNanoUsd != credits {
		t.Fatalf("Sam's account shows the balance %s (HTTP %d, %v)", body, status, err)
	}
	if reserve := world.reserve(ctx, network.NetworkId); reserve != nil {
		t.Fatalf("the hosted store set %+v aside for files on Sam's island", reserve)
	}
	if amount, count, _ := world.charged(ctx, network.NetworkId); amount != 0 || count != 0 {
		t.Fatalf("the hosted store charged Sam's island %d nano-USD in %d hours", amount, count)
	}
	if string(readUserHome1File(t, island, "notes.txt")) != text {
		t.Fatal("Sam's island lost his notes")
	}
}

// TIER-24. The reserve follows what the store holds, hour by hour. Dana adds 40 GB to her 100 and 1.97 credits more
// are set aside. She drops a deleted file's 30 GB of history: for the 7 days she can cancel nothing changes, and the
// hour after its segments go gives 1.48 credits back to her balance. A second drop meets a preservation hold, which
// keeps its bytes in the store: neither the charge nor the reserve counts them, and Dana can't tell the two apart.
func TestE2eUserTier24(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	closing := newTierClose(t, "TIER-24", false)
	qualification := readUserTierStorageQualification(t, "TIER-24")
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserTierStorageSettings()
		// the days of the window bring log pages, which count once evacuation packs them: about 100 KB
		settings.FileByteCount = 16 * 1024 * 1024
		settings.Configure = func(worldSettings *WorldSettings) {
			closing.join(worldSettings)
		}
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		dana := newUserTierStorageOwner(ctx, t, world, binary)
		defer dana.phone.close(t)
		networkId := dana.network.NetworkId
		closing.tierNote(ctx, t, dana.network)
		retention := newUserTierStorageRetention(ctx, t, world)
		defer retention.close()

		// Dana's 100 GB: 60 live, and two deleted files' old versions, 30 GB of one and 10 of the other.
		const renderPath, masterPath = "renders/scene.bin", "masters/take.bin"
		studioId, clientId := dana.createRepo(ctx, "Studio"), dana.createRepo(ctx, "Client masters")
		world.write(ctx, dana.laptop, studioId, "sessions", 1, 6)
		world.writeVersions(ctx, dana.laptop, studioId, renderPath, 2, 3)
		world.writeVersions(ctx, dana.laptop, clientId, masterPath, 3, 1)
		world.remove(ctx, dana.laptop, studioId, renderPath)
		world.remove(ctx, dana.laptop, clientId, masterPath)
		world.scale(world.count(ctx, networkId), 100)
		// 140 GB is 6.904 credits, so near the next hundredth that the log's own pages would reach it: a GB is a thousandth
		// larger here, and the files' own bytes are held to the byte below
		world.settings.StorageGbByteCount += world.settings.StorageGbByteCount / 1000
		balance := dana.balance()
		balance.hour(ctx)
		if userTierStorageCredits(balance.reserveNanoUsd) != "4.93" {
			t.Fatalf("100 GB set %d nano-USD aside, not 4.93 credits", balance.reserveNanoUsd)
		}
		grant := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription)

		// 1. She adds 40 GB and an hour passes.
		world.write(ctx, dana.laptop, studioId, "footage", 4, 4)
		before := balance.reserveNanoUsd
		balance.hour(ctx)
		if userTierStorageCredits(balance.reserveNanoUsd) != "6.90" || userTierStorageCredits(balance.reserveNanoUsd-before) != "1.97" {
			t.Fatalf("40 GB more moved the reserve from %d to %d nano-USD, want 1.97 credits more to 6.90", before, balance.reserveNanoUsd)
		}
		// The month's grant pays before what she bought.
		if left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription); left != grant-world.hourPrice(balance.heldByteCount) {
			t.Fatalf("the hour left %d nano-USD of the grant's %d", left, grant)
		}
		if left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindPurchase); left != world.storage.PurchaseNanoUsd {
			t.Fatalf("the hour drew the credits Dana bought: %d left of %d", left, world.storage.PurchaseNanoUsd)
		}
		aside := tierReserveStatusLine(tierReserveHour{heldBytes: balance.heldByteCount, target: balance.reserveNanoUsd, amount: balance.reserveNanoUsd})
		if status := dana.checkBalance(ctx, balance.nanoUsd); !strings.Contains(status, aside) {
			t.Fatalf("ur compute status does not show %q:\n%s", aside, status)
		}

		// 2 and 3. She drops both files' histories; a hold stands on the second repo.
		hold, err := placeEvsConcurrencyHold(ctx, world.World, networkId, []sidecar.Id{clientId}, 60*24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		renderId, _ := retention.drop(ctx, dana.phone, studioId, renderPath, 3)
		masterId, _ := retention.drop(ctx, dana.phone, clientId, masterPath, 1)
		studioAppId, clientAppId := userTierStorageAppId(t, studioId), userTierStorageAppId(t, clientId)
		pending := userStoreRetentionDrop(ctx, t, dana.phone.app.GetEvs(), studioAppId, renderId, "pending")
		cutoff := time.UnixMilli(pending.NotBeforeMillis)
		if window := cutoff.Sub(time.Now()); window < 7*24*time.Hour-world.storage.CaseTimeout || 7*24*time.Hour < window {
			t.Fatalf("the drop can be cancelled for %s, not 7 days", window)
		}
		// What the files hold is counted, and set aside for, to the byte all the while. Their records, which evacuation packs
		// meanwhile, are not: a night may count some twice (§20.7). They are a few KB for each file, which here stands for
		// 10 GB. Nor is a small file without versions, as her devices write for each other: it rides in its push's
		// record until evacuation writes it to the store as a segment (§11.13's staged row). Nothing else adds one.
		files := func() map[string]int64 {
			held := userStoreRetentionSegments(ctx, t, &retention.host, studioId)
			maps.Copy(held, userStoreRetentionSegments(ctx, t, &retention.host, clientId))
			return held
		}
		windowFiles, stagedCount := files(), 0
		windowReserveNanoUsd, window, recordsMax := balance.reserveNanoUsd, world.storedByFamily(ctx, networkId), world.reservePrice(int64(world.storage.FileByteCount)/16)
		if window.SegmentByteCount < int64(14*world.storage.FileByteCount) {
			t.Fatalf("the network's 14 files take %d bytes of the store", window.SegmentByteCount)
		}
		for day := range 7 {
			// the ledger's clock runs ahead of the drops' own, so each day is counted back from the window's end
			world.clock.AdvanceTo(cutoff.Add(-time.Duration(6-day)*24*time.Hour - 90*time.Minute))
			stagedCount += retention.evacuate(ctx, studioId).StagedWrittenCount
			for _, repoId := range []sidecar.Id{studioId, clientId} {
				if early := retention.runDrops(ctx, repoId); early.Ended || len(early.Moved) != 0 {
					t.Fatalf("day %d of the window: the drop job already moved %+v", day+1, early)
				}
			}
			balance.hour(ctx)
			if held := files(); !maps.Equal(held, windowFiles) {
				t.Fatalf("day %d of the window: the files hold the segments %v, not the %v they had", day+1, held, windowFiles)
			}
			added := world.storedByFamily(ctx, networkId).SegmentByteCount - window.SegmentByteCount
			if added < 0 || int64(stagedCount)*sidecar.EvsStagedSegmentMaxByteCount < added {
				t.Fatalf("day %d of the window: the network's segments hold %d bytes more than the %d they had, with %d small files written out of their records",
					day+1, added, window.SegmentByteCount, stagedCount)
			}
			if moved := balance.reserveNanoUsd - windowReserveNanoUsd; moved < 0 || recordsMax < moved {
				t.Fatalf("day %d of the window: the reserve moved from %d to %d nano-USD", day+1, windowReserveNanoUsd, balance.reserveNanoUsd)
			}
		}
		qualification.outage(t, world)

		// The eighth day: evacuation's horizon passes and the first history's segments go.
		segments := userStoreRetentionSegments(ctx, t, &retention.host, clientId)
		before = balance.reserveNanoUsd
		collected := world.collectDrop(ctx, t, retention, studioId, cutoff)
		if collected.Moved[evsservice.DropStateDone] != 1 {
			t.Fatalf("the first drop ended as %+v", collected)
		}
		balance.hour(ctx)
		if userTierStorageCredits(before-balance.reserveNanoUsd) != "1.48" {
			t.Fatalf("30 GB of dropped history gave back %d nano-USD, not 1.48 credits", before-balance.reserveNanoUsd)
		}

		// The second drop's segment stays under the hold, out of the next hour's charge and reserve.
		before = balance.reserveNanoUsd
		held := world.collectDrop(ctx, t, retention, clientId, cutoff)
		if held.Moved[evsservice.DropStateHeld] != 1 {
			t.Fatalf("the second drop did not meet the hold: %+v", held)
		}
		if kept := userStoreRetentionSegments(ctx, t, &retention.host, clientId); !maps.Equal(kept, segments) || len(kept) == 0 {
			t.Fatalf("the hold kept %d of the repo's %d segments", len(kept), len(segments))
		}
		balance.hour(ctx)
		if userTierStorageCredits(before-balance.reserveNanoUsd) != "0.49" {
			t.Fatalf("the held 10 GB gave back %d nano-USD, not 0.49 credits", before-balance.reserveNanoUsd)
		}
		// Dana reads the two drops alike, and her balance says nothing else happened.
		evs := dana.phone.app.GetEvs()
		render := userStoreRetentionDrop(ctx, t, evs, studioAppId, renderId, "done")
		master := userStoreRetentionDrop(ctx, t, evs, clientAppId, masterId, "done")
		if render.FreedBytes != 3*master.FreedBytes || master.FreedBytes < int64(world.storage.FileByteCount) {
			t.Fatalf("the app says the drops freed %d and %d bytes, want three files and one", render.FreedBytes, master.FreedBytes)
		}
		status := dana.checkBalance(ctx, balance.nanoUsd)
		for line := range strings.Lines(strings.ToLower(status)) {
			// the holds on the balance's own line are those of unsettled calls
			if !strings.HasPrefix(line, "balance ") && strings.Contains(line, "hold") || strings.Contains(line, "preserv") {
				t.Fatalf("ur compute status tells Dana of the hold:\n%s", status)
			}
		}
		// What came back came back as credits: no lot was refunded, and the hours alone drew them.
		if refunded := world.sum(ctx, `SELECT coalesce(sum(refunded_nano_usd), 0)::bigint FROM compute_lot WHERE network_id = $1`, networkId); refunded != 0 {
			t.Fatalf("%d nano-USD went back to a card", refunded)
		}
		amount, _, absorbed := world.charged(ctx, networkId)
		left := world.lotLeft(ctx, networkId, computemodel.ComputeLotKindSubscription) + world.lotLeft(ctx, networkId, computemodel.ComputeLotKindPurchase)
		if left != dana.credits-amount || absorbed != 0 {
			t.Fatalf("the lots hold %d nano-USD after %d of storage from %d, %d absorbed", left, amount, dana.credits, absorbed)
		}
		if err := hold.release(ctx); err != nil {
			t.Fatal(err)
		}
		closing.finish(ctx, t)
	})
	qualification.report(t)
}

// TIER-25. A network that deletes data and stops paying keeps its retention paid. acme holds 200 GB with 9.86 credits
// set aside, deletes a 50 GB repo and spends the rest of its balance. The deleted bytes stay charged for the 7 days
// they are kept. The store goes read-only at suspension, and its plan ends with a payment that failed. Every hour of the
// 30 days that follow comes out of the reserve, the balance never falls below zero, and with every hour charged nothing is
// left. The files stay all the same, at nobody's cost: our servers keep them 90 days from when neither the plan nor credit
// paid, tell acme the day at once and again 30, 14, 7 and 1 days before it, and delete them then.
func TestE2eUserTier25(t *testing.T) {
	runUserTier25(t, 0)
}

// TIER-25 where the worker is down for three hours of the 30 days. An hour no run reached is not charged afterwards
// (§48.11), so the reserve still holds those hours at the deletion, and what is left goes back to the balance with the
// first hour after acme pays again.
func TestE2eUserTier25MissedHours(t *testing.T) {
	runUserTier25(t, 3)
}

// TIER-25 with missedHourCount hours of the last suspension that no worker charges.
func runUserTier25(t *testing.T, missedHourCount int) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	closing := newTierClose(t, "TIER-25", false)
	qualification := readUserTierStorageQualification(t, "TIER-25")
	e2eTestEnv().Run(t, func(t testing.TB) {
		mailbox := &pay3BillingMailbox{}
		sender := controller.GetAWSMessageSender()
		controller.SetMessageSender(mailbox)
		defer controller.SetMessageSender(sender)
		settings := defaultUserTierStorageSettings()
		settings.GrantNanoUsd, settings.PurchaseNanoUsd = 5*computemodel.ComputeCreditNanoUsd, 10*computemodel.ComputeCreditNanoUsd
		// an hour of the worker's for each of more than 37 days, and the days after them
		settings.CaseTimeout = 8 * time.Minute
		settings.Configure = func(worldSettings *WorldSettings) {
			closing.join(worldSettings)
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  downgrade_grace: {mode: on}")
		}
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		acme := newUserTierStorageOwner(ctx, t, world, binary)
		defer acme.phone.close(t)
		networkId := acme.network.NetworkId
		closing.tierNote(ctx, t, acme.network)
		world.setPlan(ctx, networkId, computemodel.ComputeTierLevelMini)
		// The worker starts on the hour, so its looks for a store to delete fall with the hourly charges.
		world.clock.AdvanceTo(world.clock.Now().Truncate(time.Hour).Add(time.Hour))
		jobs := newUserTierStorageJobs(ctx, t, world)
		defer jobs.close()

		libraryId, campaignId := acme.createRepo(ctx, "Library"), acme.createLaptopRepo(ctx)
		library := world.write(ctx, acme.laptop, libraryId, "library", 1, 15)
		planEnd := newUserTierPlanEnd(world, acme, mailbox)
		planEnd.files = map[sidecar.Id][]string{libraryId: library}
		world.write(ctx, acme.laptop, campaignId, "campaign", 2, 5)
		world.scale(world.count(ctx, networkId), 200)
		balance := acme.balance()
		balance.hour(ctx)
		if userTierStorageCredits(balance.reserveNanoUsd) != "9.86" {
			t.Fatalf("200 GB set %d nano-USD aside, not 9.86 credits", balance.reserveNanoUsd)
		}

		// 1. acme deletes the 50 GB repo, whose bytes stay held, and spends the balance to nothing.
		deletedAt := jobs.deleteRepo(ctx, acme, campaignId)
		held := balance.heldByteCount
		if after := world.count(ctx, networkId); after < held || held+int64(world.storage.FileByteCount) < after {
			t.Fatalf("the store counts %d bytes once the repo was deleted, %d before: its bytes stay held, and are counted once", after, held)
		}
		acme.call(ctx, balance.nanoUsd)
		world.book(ctx, sidecar.Id(networkId), 1)
		runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)

		// 2. The store is read-only: evs refuses a new file and still gives the old. The plan still runs, so no day is set for
		// the files, and neither the app nor ur names one.
		shown := world.appBalance(acme.phone.app)
		if shown.State != sidecar.ComputeAccountStateSuspended || shown.BalanceNanoUsd != 0 || shown.StorageDeleteTime != nil {
			t.Fatalf("with nothing left to spend the app shows %+v", shown)
		}
		if warning := world.appStorageWarning(acme.phone.app); warning != nil {
			t.Fatalf("the app warns of a deletion while the plan runs: %+v", warning)
		}
		if status := world.cliStatus(ctx, acme.cli, shown); !strings.Contains(status, "suspended") || strings.Contains(status, "due for deletion") {
			t.Fatalf("ur compute status does not say what the suspension does:\n%s", status)
		}
		acme.checkReadOnly(ctx, libraryId, library[0])
		planEnd.pass(ctx)

		// 3. The plan's payment fails, and it ends. Nothing pays now, so the 90 days start, and acme is told the day at once.
		planEnd.endPlans(ctx)
		planEnd.pass(ctx)
		if !slices.Equal(planEnd.toldDays, []int{90}) {
			t.Fatalf("at the plan's end the notices gave %v days", planEnd.toldDays)
		}
		acme.checkReadOnly(ctx, libraryId, library[0])

		// 4. Hour by hour through the 30 days that the reserve pays. The first hour past them costs nothing.
		end := world.runDown(ctx, acme, jobs, planEnd, balance.reserveNanoUsd, deletedAt, missedHourCount)
		qualification.outage(t, world)
		if (0 < end.leftNanoUsd) != (0 < missedHourCount) {
			t.Fatalf("%d nano-USD were left of the reserve with %d of its hours missed", end.leftNanoUsd, missedHourCount)
		}
		if state := jobs.repo(ctx, networkId, campaignId).GetState(); state != protocol.EvsRepoState_EVS_REPO_SHREDDED {
			t.Fatalf("the repo that acme deleted is %s", state)
		}

		// 5. The files stay for the rest of the 90 days and go on the day that every notice named. What the shred gave back
		// had paid for a while, after which the days began anew.
		goneAt := planEnd.runOut(ctx, jobs)
		if !slices.Equal(planEnd.toldDays, []int{90, 30, 14, 7, 1}) || planEnd.planEnd.unpaid.Before(end.suspendedAt) {
			t.Fatalf("the notices of the days since %s came %v days ahead, the last suspension %s", planEnd.planEnd.unpaid, planEnd.toldDays, end.suspendedAt)
		}
		for _, repoId := range []sidecar.Id{libraryId, campaignId} {
			if object := jobs.repo(ctx, networkId, repoId); object.GetState() != protocol.EvsRepoState_EVS_REPO_SHREDDED {
				t.Fatalf("the deletion kept a repo as %s", object.GetState())
			}
		}

		// 6. Nothing of the storage was ever unpaid, and none of it cost anything past the reserve's days.
		reserve, after := world.reserve(ctx, networkId), world.appBalance(acme.phone.app)
		if reserve.AmountNanoUsd != end.leftNanoUsd || after.BalanceNanoUsd != 0 || after.State != sidecar.ComputeAccountStateSuspended {
			t.Fatalf("at the deletion the reserve holds %d nano-USD of the %d left and the app shows %+v", reserve.AmountNanoUsd, end.leftNanoUsd, after)
		}
		amount, _, absorbed := world.charged(ctx, networkId)
		if absorbed != 0 || amount != reserve.DrawnNanoUsd+balance.firstNanoUsd {
			t.Fatalf("storage came to %d nano-USD with %d drawn from the reserve and %d absorbed", amount, reserve.DrawnNanoUsd, absorbed)
		}

		// 7. acme adds credit, well past the $1 under which an account counts as low (DESIGN-COMPUTE §9.9), also after
		// what is set aside. The next hour sets aside what the settings that stayed need, and gives the rest back.
		const topUp = 20 * computeLedgerCredit
		world.tierTopUp(ctx, networkId, "tier-25-after", topUp)
		runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
		world.passHour(ctx, networkId)
		left := world.stored(ctx, networkId)
		charge := world.hourPrice(left)
		reserve, after = world.reserve(ctx, networkId), world.appBalance(acme.phone.app)
		if reserve.AmountNanoUsd != world.reservePrice(left) || after.BalanceNanoUsd != topUp+end.leftNanoUsd-charge-reserve.AmountNanoUsd ||
			after.State != sidecar.ComputeAccountStateActive {
			t.Fatalf("with %d nano-USD added to the %d left, the reserve holds %d and the app shows %+v for %d bytes", topUp, end.leftNanoUsd, reserve.AmountNanoUsd, after, left)
		}
		if total, _, absorbed := world.charged(ctx, networkId); absorbed != 0 || total != amount+charge {
			t.Fatalf("the hour after the top-up cost %d nano-USD with %d absorbed, want %d", total-amount, absorbed, charge)
		}
		t.Logf("the last suspension began %s, the files went %s, after %d times of days, and the reserve paid %d nano-USD with %d left over",
			end.suspendedAt, goneAt, planEnd.rounds, amount-balance.firstNanoUsd, end.leftNanoUsd)
		closing.finish(ctx, t)
	})
	qualification.report(t)
}

// TIER-21, the hosted store: dana's 200 MiB repo pushed over a connection that drops once, fetched on her phone, and a
// file acme's member downloads. Each network's transfer balance pays for the octets evs read and wrote for it, once
// for every time they crossed, and dana's credits pay for the bytes kept and nothing for the crossing.
func TestE2eUserTier21(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock Git")
	}
	closing := newTierClose(t, "TIER-21", false)
	binDir := t.TempDir()
	installLifeGitHelper(t, binDir, binary)
	qualification := readUserTierStorageQualification(t, "TIER-21")
	e2eTestEnv().Run(t, func(t testing.TB) {
		const fileCount, fileByteCount = 56, 200*1024*1024/56 + 1
		meter := newUserTierTransferMeter()
		settings := defaultUserTierStorageSettings()
		settings.FileByteCount = fileByteCount
		settings.Configure = func(settings *WorldSettings) {
			closing.join(settings)
			settings.EvsUsage = meter.EvsUsageRecorder
		}
		world := newUserTierStorageWorld(t, settings)
		defer world.close()
		ctx, cancel := world.StepContext(t.Context(), world.storage.CaseTimeout)
		defer cancel()
		front := newUserTierTransferFront(t, world.World)
		// a plaintext size in the clear would tell evs what it does not store
		front.forbidBytes("a file's plaintext size", []byte(strconv.Itoa(fileByteCount)))
		dana := newUserTierStorageOwner(ctx, t, world, binary)
		defer dana.phone.close(t)
		danaId := dana.network.NetworkId
		closing.tierNote(ctx, t, dana.network)
		world.setPlan(ctx, danaId, computemodel.ComputeTierLevelMini)
		repoId := dana.createRepo(ctx, "Photo library")

		// 1. The laptop pushes the repo with git. Its connection drops once, 1 MiB into a segment, and the push is retried.
		laptop := newUserStoreGitDevice(ctx, t, dana.laptop, gitBinary, binDir)
		laptop.run("clone", "--quiet", "ur://"+laptop.label+"/id:"+repoId.String(), laptop.cloneDir)
		laptop.mount(repoId, "Dana")
		paths := make([]string, 0, fileCount)
		sums := make([][sha256.Size]byte, 0, fileCount)
		for index := range fileCount {
			body := make([]byte, fileByteCount)
			// seeded, so a run repeats byte for byte, and no compression shrinks it
			if _, err := rand.NewChaCha8([32]byte{21, byte(index)}).Read(body); err != nil {
				t.Fatal(err)
			}
			path := fmt.Sprintf("photo-%02d.raw", index)
			if err := os.WriteFile(filepath.Join(laptop.cloneDir, path), body, 0o600); err != nil {
				t.Fatal(err)
			}
			if index == 0 {
				front.forbidBytes("a photo's own bytes", body[:32])
			}
			paths, sums = append(paths, path), append(sums, sha256.Sum256(body))
		}
		laptop.git("add", "--all")
		laptop.git("commit", "--quiet", "-m", "Add the photo library")
		storedBefore := world.count(ctx, danaId)
		beforePush := front.settled(ctx, meter, danaId)
		unreadBefore := front.unreadOf(danaId)
		const cutAfter = 1024 * 1024
		front.cutNextUpload(cutAfter)
		if output, err := laptop.command("-C", laptop.cloneDir, "push", "origin", "HEAD:refs/heads/main").CombinedOutput(); err != nil {
			t.Logf("the push stopped with its connection, so Dana pushed again: %v, %s", err, output)
			laptop.git("push", "origin", "HEAD:refs/heads/main")
		}
		if front.cut() != cutAfter {
			t.Fatalf("the push's connection dropped after %d bytes, want %d", front.cut(), cutAfter)
		}
		pushed := front.settled(ctx, meter, danaId).minus(beforePush)
		stored := world.count(ctx, danaId) - storedBefore
		segments := front.segmentByteCount()
		if segments < fileCount*fileByteCount || pushed.requestBody <= segments || pushed.requestHead == 0 || pushed.responseHead == 0 || pushed.responseBody == 0 {
			t.Fatalf("the push crossed as %+v for %d bytes of segments", pushed, segments)
		}
		// The upload that was cut counts for what evs read of it, and again in full when it was sent once more.
		first := front.cut() - (front.unreadOf(danaId) - unreadBefore)
		if first <= 0 || pushed.requestBody < segments+first {
			t.Fatalf("evs read %d bytes of the upload that was cut, and metered %d bytes for that and %d bytes of segments", first, pushed.requestBody, segments)
		}
		// the laptop replays its own push from evs, once, and no segment twice for the files it holds
		if segments*11/10 < pushed.responseBody {
			t.Fatalf("the push of %d bytes of segments brought %d bytes back", segments, pushed.responseBody)
		}
		// what evs was told each object is, is what it keeps
		if stored < segments || pushed.requestBody < stored {
			t.Fatalf("evs keeps %d bytes of the %d uploaded as segments, after %d crossed", stored, segments, pushed.requestBody)
		}

		// Her phone fetches the repo: every photo, whole.
		beforeFetch := front.settled(ctx, meter, danaId)
		boundId, err := sdk.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		for index, path := range paths {
			if file := userFindRead(ctx, t, dana.phone.app.GetEvs(), boundId, path, 0); sha256.Sum256(file.Data) != sums[index] {
				t.Fatalf("the phone fetched %s with %d other bytes", path, len(file.Data))
			}
		}
		fetched := front.settled(ctx, meter, danaId).minus(beforeFetch)
		if fetched.responseBody < fileCount*fileByteCount || segments*11/10 < fetched.responseBody || fetched.requestBody == 0 {
			t.Fatalf("the phone's fetch crossed as %+v", fetched)
		}
		qualification.outage(t, world)

		// 4. A member of acme downloads a file from acme's hosted store.
		acme, err := world.AddTeamNetwork(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		acmeId := acme.NetworkId
		file := newUserTierTeamFile(ctx, t, world, acme, 1024*1024)
		defer file.phone.close(t)
		beforeDownload := front.settled(ctx, meter, acmeId)
		danaCount, _ := meter.of(danaId)
		sharedId, err := sdk.ParseId(file.repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		if read := userFindRead(ctx, t, file.phone.app.GetEvs(), sharedId, file.path, 0); !bytes.Equal(read.Data, file.body) {
			t.Fatalf("the member's phone downloaded %d other bytes", len(read.Data))
		}
		downloaded := front.settled(ctx, meter, acmeId).minus(beforeDownload)
		if downloaded.responseBody < int64(len(file.body)) {
			t.Fatalf("the member's download crossed as %+v for %d bytes", downloaded, len(file.body))
		}

		// Every byte of it left the two transfer balances, by the usage batches, exactly.
		danaPaid := world.settleTransfer(ctx, meter, danaId)
		if danaPaid < danaCount.total() || danaCount.total() < pushed.total()+fetched.total() {
			t.Fatalf("dana's balance paid for %d bytes of a push of %d and a fetch of %d", danaPaid, pushed.total(), fetched.total())
		}
		if acmePaid := world.settleTransfer(ctx, meter, acmeId); acmePaid < downloaded.total() {
			t.Fatalf("acme's shared balance paid for %d bytes of a download of %d", acmePaid, downloaded.total())
		}

		// Dana's credits pay the hour of the bytes kept, and the app and ur show no charge for the crossing.
		world.scale(world.count(ctx, danaId), 100)
		balance := dana.balance()
		balance.hour(ctx)
		world.checkStorageSpend(ctx, dana, world.hourPrice(balance.heldByteCount))
		t.Logf("dana's transfer balance paid %d bytes for a push of %+v and a fetch of %+v, with %+v left before their end",
			danaPaid, pushed, fetched, front.leftOf(danaId))
		closing.finish(ctx, t)
	})
	qualification.report(t)
}

// TIER-1. On Pro alone, a remote model, a web search and an enclave the balance can't cover each open the plans with the
// smallest that covers it chosen, once a day; the plan taken lets both actions go on, and a local model never asks.
func TestE2eUserTier1(t *testing.T) {
	runUserTierNoPlan(t)
}

// TIER-2. A spent compute plan's refusal offers the next one, sold where the plan was sold, with the old month's unused
// part given back once.
func TestE2eUserTier2(t *testing.T) {
	runUserTierUpgrade(t)
}

// TIER-3. At Compute Ultra a refused call offers credits where the build may sell them, and elsewhere says when the
// month's 70 credits renew.
func TestE2eUserTier3(t *testing.T) {
	runUserTierRenewal(t)
}

// TIER-4. The plan sheet comes only for a call the balance can't cover: never for a local model, an agent's own
// budget or a wait for open holds, and once a day after Not now.
func TestE2eUserTier4(t *testing.T) {
	runUserTierNeeded(t)
}

// TIER-5's person-visible purchase rules: credits in $5 steps at a dollar each, only through URnetwork's own
// checkout, with §9.11's limits stopping a purchase before any money moves.
func TestE2eUserTier5(t *testing.T) {
	runUserTierCredits(t)
}

// TIER-22. Sam's Community network verifies sam.example and serves blog.sam.example on the TLS edge, its CAA set naming
// his own ACME account as a Team's does, and the check of mail records covers the domain in his app and in ur.
func TestE2eUserTier22(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	closing := newTierCertsClose(t, "TIER-22")
	run := readUserTierStorageQualification(t, "TIER-22")
	e2eTestEnv().Run(t, func(t testing.TB) {
		runUserTier22Domain(t, closing, binary, run)
	})
	run.report(t)
}

// TIER-22's step down: Sam's Pro network serves two hosts of his domain. On Community, which includes one, only the one
// past it is held back.
func TestE2eUserTier22Downgrade(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newTierCertsClose(t, "TIER-22")
	run := readUserTierStorageQualification(t, "TIER-22")
	e2eTestEnv().Run(t, func(t testing.TB) {
		runUserTier22Downgrade(t, closing, run)
	})
	run.report(t)
}

// TIER-22's mail: Sam sends from hi@sam.example on Community, and his sixth message of the day waits for the next one
// at the plan's five connections a day. A new network's first message from its own domain waits for its account's
// verification.
func TestE2eUserTier22Mail(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newTierClose(t, "TIER-22", false)
	run := readUserTierStorageQualification(t, "TIER-22")
	e2eTestEnv().Run(t, func(t testing.TB) {
		runUserTier22Mail(t, closing, run)
	})
	run.report(t)
}
