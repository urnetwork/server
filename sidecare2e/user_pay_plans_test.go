//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-6 follows the personal App Store plan and the shipped monthly Team
// Stripe plan, whose seats are bought up front and bound who can join
// (user_pay_seats_test.go).
// Records, publishes and sends, and a downgrade's 14 days, are in
// user_pay_limits_test.go, on the DNS, TLS and SMTP stacks they need.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	connectprotocol "github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/taskworker/work"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// the first three seats together, and one further seat
	userPay6BasePrice     = "price_fixture_team_seats"
	userPay6SeatPrice     = "price_fixture_team_seat"
	userPay6ProPrice      = "price_fixture_pro"
	userPay6StripeSession = "cs_fixture_team"
	userPay6Subscription  = "sub_fixture_team"
	userPay6FirstInvoice  = "in_fixture_team_first"
	userPay6IncludedSeats = 3
	userPay6MonthlyCents  = 1000
	// What the limits route reports of storage: no plan limit while our servers hold the network's log, which they do until
	// its person moved it home (owner decision 1188), and beside it what the plan stores there without credit (owner
	// decision 1341): Pro's amount, nothing once a plan ended, and no end for a network that never had one.
	userPay6HostedStorage    = -1
	userPay6ProStorage       = 1024 * 1024
	userPay6EndedPlanStorage = 0
	userPay6NoPlanStorage    = -1
	// twice what Pro includes
	userPay6StoredBytes = 2 * userPay6ProStorage
	// The plans' concurrent_clients: two for Community, and one more for Sam's Pro.
	userPay6FreeDevices = 2
	userPay6ProDevices  = 3
	// Ana's two, and one of each other person on her team who has any.
	userPay6TeamDevices = 7
)

// Sam crosses the live device and transfer limits after a signed Pro purchase
// and the hosted storage limit after a compute plan's, and loses each
// allowance on its refund. A second market's Pro
// outlives the first's refund. Ana buys the configured Team price, and her team
// grows from three people to five, each past the third waiting until one more
// seat is approved and paid. A sixth person waits for the seat of one who goes.
func TestE2eUserPay6(t *testing.T) {
	stock := readUserPay6StockRun(t)
	requireUserHomeDowngradePrivateNetwork(t)
	closing := newTierClose(t, "PAY-6", true)
	newWorld := func(t testing.TB) *computeLedgerWorld { return newUserPay6ClosedWorld(t, closing) }
	child, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		runUserPay6Plans(ctx, world, stock)
		closing.finish(ctx, world.t)
		if stock != nil {
			stock.evidence.EvsTotal = world.Block(WorldBlockEvs).RunCount()
		}
	})
	stock.report(t, child, ranChild)
	if stock != nil && ranChild {
		faults := 0
		if stock.chaos {
			faults = 1
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"PAY-6","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
			stock.seed, stock.chaos, faults)
	}
}

// The compute world whose networks start on Community, with a free transfer
// allowance a few contracts spend, heard by closing.
func newUserPay6ClosedWorld(t testing.TB, closing *caseClose) *computeLedgerWorld {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.CaseClose = closing
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	configureComputeLedgerWorld(settings, "")
	settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
	settings.T3.NetworkBalanceByteCount = int64(userPay6FreeTransfer())
	world := attachComputeLedgerWorld(t, NewWorld(t, settings))
	if err := world.Start(worldBlockComputeLedger); err != nil {
		world.Close()
		t.Fatalf("start compute: %v", err)
	}
	return world
}

// Community's transfer allowance, more than any one contract.
func userPay6FreeTransfer() model.ByteCount {
	return 2*controller.MaxContractTransferByteCount + controller.MaxContractTransferByteCount/2
}

func runUserPay6Plans(ctx context.Context, world *computeLedgerStripeFixture, companion *userPay6Companion) {
	defer model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{
		"config_bases_per_min": 6000,
	})()
	defer model.Testing_SetSidecarLimits(model.NetworkTierPro, map[string]int64{
		"config_bases_per_min": 6000,
	})()
	defer model.Testing_SetEnforceConcurrentClients(true)()
	defer model.Testing_SetConcurrentClientsLimit(userPay6FreeDevices, userPay6TeamDevices)()
	// a contract takes at most an eighth of what is left (§20.6), so Pro's allowance holds the largest one twice over
	defer worldInstallTeamData(int64(16 * controller.MaxContractTransferByteCount))()
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name = "ana-plan"
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	defer worldInstallTeamLimits(teamSettings.SidecarLimits)()
	defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{
		BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats, SeatQuotas: []string{"data"},
	})()
	world.t.Log("PAY-6 Sam reaches each plan's limits and buys Pro, then a compute plan, through the signed App Store route")
	func() {
		// a Team has Pro's number of devices, so Sam's small one is Pro's only while Sam's part runs
		defer model.Testing_SetConcurrentClientsLimit(userPay6FreeDevices, userPay6ProDevices)()
		checkUserPay6PersonalTier(ctx, world, companion)
	}()
	world.t.Log("PAY-6 the App Store and Stripe both bill one person")
	checkUserPay6TwoMarkets(ctx, world)
	world.t.Log("PAY-6 Ana buys the monthly Team plan through the private Stripe Checkout")
	team := buyUserPay6Team(ctx, world, teamSettings)
	if closing := world.World.settings.CaseClose; closing != nil {
		closing.tierNote(ctx, world.t, team.WorldNetwork)
	}
	world.t.Log("PAY-6 a team of five buys its five seats in one checkout")
	checkUserPay6FiveSeats(ctx, world)
	companion.stage(userPay6TeamInvoice)
	world.t.Log("PAY-6 Ana's team grows past its three seats and buys two more, up front")
	checkUserPay6TeamSeats(ctx, world, team)
	companion.stage(userPay6TeamGrowth)
	world.t.Log("PAY-6 another Ana buys the three-seat team in the App Store, and adds seats on the web")
	checkUserPay6StoreTeam(ctx, world)
	companion.stage(userPay6StoreTeam)
}

// Our servers hold Sam's log, from before networks kept their own. Pro lifts his
// device and transfer limits and stores what it includes with us; past that a
// write is refused, which a compute plan's credit then pays for. Each refund
// brings the limits it lifted back.
func checkUserPay6PersonalTier(ctx context.Context, world *computeLedgerStripeFixture, companion *userPay6Companion) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	defer model.Testing_SetNetworkStorageIncluded(userPay6ProStorage, userPay6EndedPlanStorage)()
	signingStore := world.markets.AppStore
	appSettings := computetest.DefaultFakeStoresSettings().AppStore
	const planId = "supporter_monthly_26"
	computePlanId := sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
	sam, err := world.AddNetworkBeforeMove(ctx, "sam-plan", userPay6FreeDevices, nil)
	if err != nil {
		t.Fatal(err)
	}
	laptop, phone := sam.Clients[0], sam.Clients[1]
	root := "Bearer " + session.NewByJwt(sam.NetworkId, sam.OwnerUserId, "sam-plan", false, false).Testing_Sign()
	subscribe := func(productId string, price int64) *computetest.FakeAppleTransaction {
		t.Helper()
		purchase, err := signingStore.Subscribe(&computetest.FakeApplePurchase{
			ProductId: productId, SubscriptionGroupId: "fixture-pro", AppAccountToken: sam.NetworkId.String(),
			Payer: "Sam fixture buyer", Price: price,
		})
		if err != nil {
			t.Fatal(err)
		}
		signed, err := signingStore.SignedTransaction(purchase.TransactionId)
		if err != nil {
			t.Fatal(err)
		}
		for attempt, want := range []string{controller.VerifyPurchaseStatusCredited, controller.VerifyPurchaseStatusAlreadyCredited} {
			if companion != nil && attempt == 0 {
				requireUserPay6SdkCredit(ctx, world, root, signed, want)
				continue
			}
			status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", root,
				&controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
			report := &controller.VerifyStorePurchaseResult{}
			if err != nil || status != http.StatusOK || json.Unmarshal(body, report) != nil || report.Status != want {
				t.Fatalf("report Sam's %s purchase (HTTP %d, status %q, want %q, %v)", productId, status, report.Status, want, err)
			}
		}
		return purchase
	}
	refund := func(purchase *computetest.FakeAppleTransaction) {
		t.Helper()
		if err := signingStore.Refund(purchase.TransactionId); err != nil {
			t.Fatal(err)
		}
		notice := signingStore.Notifications().Last("REFUND")
		for range 2 {
			postUserHomeDowngradeAppleEvent(ctx, t, world.World, notice)
			requireUserPay6Limits(ctx, t, world.World, phone, model.NetworkTierFree, userPay6FreeDevices, sidecar.QuotaStorageRuleStays, userPay6EndedPlanStorage)
		}
		requireUserHomeDowngradeExit(ctx, t, sam.NetworkId, model.NetworkTierPro)
		requireUserPay6TransferEnd(ctx, t, world.World, laptop, phone)
	}

	requireUserPay6Limits(ctx, t, world.World, laptop, model.NetworkTierFree, userPay6FreeDevices, sidecar.QuotaStorageRuleStays, userPay6NoPlanStorage)
	repoId, err := sam.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	writer := userHomeDowngradeRepo(t, laptop, repoId)
	reader := userHomeDowngradeRepo(t, phone, repoId)
	requireUserPay6DeviceRefusal(ctx, t, sam, userPay6FreeDevices, true)
	provideUserPay6(ctx, t, world.World, phone)
	// Each contract takes an eighth of what is left, down to the smallest contract, and the transfer is refused once less
	// than that is left (§20.6). evs meters what it carried on the same allowance, a batch at a time.
	metered := userPay6MeteredTransfer(ctx, t, sam)
	spent := model.ByteCount(0)
	for {
		byteCount := requestUserPay6Contract(ctx, t, world.World, laptop, phone)
		if byteCount == 0 {
			break
		}
		if spent += byteCount; userPay6FreeTransfer() < metered+spent {
			t.Fatalf("Community's contracts hold %d bytes beside %d metered, of its %d", spent, metered, userPay6FreeTransfer())
		}
	}
	if left := userPay6FreeTransfer() - userPay6MeteredTransfer(ctx, t, sam) - spent; controller.MinContractTransferByteCount <= left {
		t.Fatalf("Community refused a transfer with %d bytes left, enough for a contract of %d", left, controller.MinContractTransferByteCount)
	}
	t.Log("PAY-6 Community refused another device and a transfer")
	companion.stage(userPay6CommunityRefusal)

	restoreVerifier := handlers.Testing_InstallAppleComputeVerifier(signingStore.RootCertificate(), appSettings.BundleId,
		appSettings.AppAppleId, appSettings.Environment, planId)
	defer func() { restoreVerifier() }()
	plan := subscribe(planId, 9990)
	requireUserPay6Limits(ctx, t, world.World, phone, model.NetworkTierPro, userPay6ProDevices, sidecar.QuotaStorageRuleStays, userPay6ProStorage)
	devices, err := sam.AddSidecars(ctx, 1, nil)
	if err != nil || len(devices) != 1 {
		t.Fatalf("Pro did not admit a third device (%v)", err)
	}
	if err := sam.Admit(ctx, devices); err != nil {
		t.Fatal(err)
	}
	requireUserPay6DeviceRefusal(ctx, t, sam, userPay6ProDevices, false)
	if byteCount := requestUserPay6Contract(ctx, t, world.World, laptop, phone); byteCount != controller.MaxContractTransferByteCount {
		t.Fatalf("Pro granted a contract of %d bytes, want %d", byteCount, controller.MaxContractTransferByteCount)
	}
	// Feed the real quota writer an exact hosted-byte count, so the fixture meets the limit without storing it.
	const path, contents = "paid-plan.txt", "Sam's shared synthetic plan notebook."
	// Sam has no credit, so nothing is set aside of what the part above Pro's amount costs.
	unpaid := &sidecar.QuotaRefusal{
		LimitKey: model.QuotaLimitKeyComputeBalance, Upgrade: true,
		Limit: computemodel.DefaultComputeLedgerSettings().StorageRetentionTargetNanoUsd(userPay6StoredBytes - userPay6ProStorage),
	}
	refreshUserPay6Storage(ctx, t, world.World, sam.NetworkId, unpaid)
	requireUserPay6StorageRefusal(ctx, t, writer, reader, path, unpaid)
	refund(plan)
	t.Log("PAY-6 Pro lifted Sam's device and transfer limits, stored what it includes and no more, and its refund took them back")
	companion.stage(userPay6ProRefund)

	restoreVerifier()
	restoreVerifier = handlers.Testing_InstallAppleComputeVerifier(signingStore.RootCertificate(), appSettings.BundleId,
		appSettings.AppAppleId, appSettings.Environment, computePlanId)
	computePlan := subscribe(computePlanId, 14_990)
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, signingStore.Notifications().Last("SUBSCRIBED/INITIAL_BUY"))
	requireUserPay6Limits(ctx, t, world.World, phone, model.NetworkTierPro, userPay6ProDevices, "", userPay6ProStorage)
	// Community's empty allowance marked the network spent, and evs takes no write from a spent network. taskworker's
	// pass, every minute, takes the mark off once a balance has room (§20.6).
	passed, err := work.QuotaSpentPass(&work.QuotaSpentPassArgs{}, session.NewLocalClientSession(ctx, "", nil))
	if err != nil || passed.ClearedCount != 1 {
		t.Fatalf("the spent pass after the purchase: %+v, %v", passed, err)
	}
	refreshUserPay6Storage(ctx, t, world.World, sam.NetworkId, nil)
	written := requireUserHomeDowngradeWrite(ctx, t, writer, path, contents)
	requireUserHomeDowngradeRead(ctx, t, reader, path, contents, written, laptop.Sidecar().Identity().SidecarId)
	t.Log("PAY-6 a compute plan's credit pays for what Sam stores past Pro's amount")
	companion.stage(userPay6PaidWrite)
	companion.checkpointAt(ctx, world, userPay6PaidWrite, phone, laptop, reader, path, contents, written, model.NetworkTierPro)

	if err := signingStore.Downgrade(computePlan.OriginalTransactionId, "community-fixture"); err != nil {
		t.Fatal(err)
	}
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, signingStore.Notifications().Last("DID_CHANGE_RENEWAL_PREF/DOWNGRADE"))
	requireUserHomeDowngradeTier(ctx, t, sam.NetworkId, model.NetworkTierPro)
	companion.stage(userPay6PendingDowngrade)
	companion.checkpointAt(ctx, world, userPay6PendingDowngrade, phone, laptop, reader, path, contents, written, model.NetworkTierPro)
	refund(computePlan)
	requireUserHomeDowngradeRead(ctx, t, reader, path, contents, written, laptop.Sidecar().Identity().SidecarId)
	if model.NetworkHasOpenAbuseCase(ctx, sam.NetworkId) {
		t.Fatal("normal quota exhaustion or a signed refund opened an abuse case")
	}
	companion.stage(userPay6RefundRead)
	companion.checkpointAt(ctx, world, userPay6RefundRead, phone, laptop, reader, path, contents, written, model.NetworkTierFree)
}

// Omar pays the App Store for Pro and then buys it by card too. A payment is
// always taken (owner, 2026-12-22): the page to pay opens, and the month it sells
// is credited once and starts where the App Store's ends, so one allowance of data
// is there between them. Another plan by card is refused, though the first still
// waits. The App Store's refund has the card's month begin, and Omar keeps Pro.
func checkUserPay6TwoMarkets(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	const name, subscriptionId, invoiceId = "omar-two-markets", "sub_fixture_pro", "in_fixture_pro_first"
	const cents = 999
	omar, err := world.AddNetworkBeforeMove(ctx, name, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	networkId := omar.NetworkId
	store := openUserPay6AppStore(t, world.World, omar, name)
	purchase := store.subscribe(ctx)

	started := server.NowUtc().Truncate(time.Second)
	ends := started.AddDate(0, 1, 0)
	stripeSubscription := map[string]any{
		"id": subscriptionId, "object": "subscription", "status": "active", "customer": "cus_fixture_pro",
		"metadata": map[string]string{"network_id": networkId.String()},
	}
	mux := http.NewServeMux()
	answer := func(route string, value any) {
		mux.HandleFunc(route, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(value)
		})
	}
	answer("GET /v1/subscriptions/"+subscriptionId, stripeSubscription)
	answer("GET /v1/invoices/"+invoiceId, map[string]any{
		"id": invoiceId, "object": "invoice", "status": "paid", "billing_reason": "subscription_create", "paid": true, "currency": "usd",
		"amount_paid": cents, "total": cents, "created": started.Unix(), "customer": map[string]any{"id": "cus_fixture_pro", "object": "customer"},
		"subscription": stripeSubscription,
		"lines": map[string]any{"object": "list", "data": []map[string]any{{
			"id": "il_fixture_pro", "type": "subscription", "subscription": subscriptionId, "amount": cents, "currency": "usd",
			"price": map[string]string{"id": userPay6ProPrice}, "period": map[string]int64{"start": started.Unix(), "end": ends.Unix()},
		}}},
	})
	// the page to pay, open until Omar has paid there
	const sessionId = "cs_fixture_pro"
	page := func(paid bool) map[string]any {
		session := map[string]any{
			"id": sessionId, "object": "checkout.session", "status": "open", "payment_status": "unpaid", "mode": "subscription", "ui_mode": "hosted",
			"url": "https://checkout.stripe.example/c/" + sessionId, "client_reference_id": networkId.String(), "created": started.Unix(),
		}
		if paid {
			session["status"], session["payment_status"] = "complete", "paid"
			session["subscription"], session["invoice"], session["customer"] = subscriptionId, invoiceId, "cus_fixture_pro"
		}
		return session
	}
	paid := atomic.Bool{}
	forms := make(chan url.Values, 8)
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case forms <- r.PostForm:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(page(false))
	})
	mux.HandleFunc("GET /v1/checkout/sessions/"+sessionId, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(page(paid.Load()))
	})
	private := httptest.NewServer(mux)
	defer private.Close()
	defer installUserPay6Stripe(t, private)()

	checkout := func() *controller.StripeCreateCheckoutSessionResult {
		t.Helper()
		status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/stripe/create-checkout-session", store.root,
			&controller.StripeCreateCheckoutSessionArgs{ItemId: controller.StripeItemProMonthly, StorefrontCountry: "US", UiMode: controller.StripeUiModeHosted})
		result := &controller.StripeCreateCheckoutSessionResult{}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, result) != nil {
			t.Fatalf("a Pro checkout answered HTTP %d (%v)", status, err)
		}
		return result
	}
	requireCheckoutRefused := func() {
		t.Helper()
		if result := checkout(); result.Error == nil || result.Error.Code != controller.PurchaseErrorCodeAlreadySubscribed || len(forms) != 0 {
			t.Fatalf("a second Pro checkout by card answered %+v, with %d sessions opened", result.Error, len(forms))
		}
	}
	// the card's month, as it is credited
	cardMonth := func() (from time.Time, to time.Time) {
		t.Helper()
		term := model.GetProTerm(ctx, networkId, model.SubscriptionMarketStripe, invoiceId)
		if term == nil {
			t.Fatal("the paid month by card is credited nowhere")
		}
		return term.StartTime, term.PaidEndTime
	}

	storeEnd := model.GetPaidProCoverEnd(ctx, networkId, server.NowUtc())
	if storeEnd == nil || !storeEnd.After(started) {
		t.Fatalf("the App Store's month ends at %v", storeEnd)
	}
	if result := checkout(); result.Error != nil || result.CheckoutUrl != "https://checkout.stripe.example/c/"+sessionId || len(forms) != 1 {
		t.Fatalf("Pro by card beside the App Store's answered %+v at %q, with %d sessions opened", result.Error, result.CheckoutUrl, len(forms))
	}
	if form := <-forms; form.Get("mode") != "subscription" || form.Get("line_items[0][price]") != userPay6ProPrice || form.Get("line_items[0][quantity]") != "1" ||
		form.Has("line_items[1][price]") || form.Get("client_reference_id") != networkId.String() ||
		form.Get("subscription_data[metadata][network_id]") != networkId.String() || form.Has("subscription_data[trial_period_days]") {
		t.Fatalf("the page to pay for Pro by card sells %v", form)
	}
	paid.Store(true)
	for range 2 {
		deliverUserPay6Invoice(ctx, world, "evt_fixture_pro_first", controller.StripeEventInvoiceObject{
			Id: invoiceId, Total: cents, Customer: "cus_fixture_pro", Currency: "usd", BillingReason: "subscription_create",
		}, started)
		allowances := 0
		for _, balance := range model.GetActiveTransferBalances(ctx, networkId) {
			if balance.GrantKind == model.GrantKindPro && balance.StartBalanceByteCount == model.Pro().TierFor(model.NetworkTierPro).Data {
				allowances++
			}
		}
		from, to := cardMonth()
		if allowances != 1 || !from.Equal(*storeEnd) || to.Sub(from) != ends.Sub(started) {
			t.Fatalf("with two markets paid there are %d allowances, the App Store's month ends at %s and the card's runs from %s to %s, want %s long",
				allowances, storeEnd, from, to, ends.Sub(started))
		}
	}
	requireCheckoutRefused()
	if err := store.store.Refund(purchase.TransactionId); err != nil {
		t.Fatal(err)
	}
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, store.store.Notifications().Last("REFUND"))
	// the hourly task, which has a month that waits begin once nothing paid runs before it
	refunded := server.NowUtc()
	model.RebaseQueuedGiftYears(ctx, refunded)
	if from, to := cardMonth(); from.After(server.NowUtc()) || to.Sub(from) != ends.Sub(started) {
		t.Fatalf("the App Store's month went back at %s, and the card's runs from %s to %s", refunded, from, to)
	}
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierPro)
	if at, _, ended := model.NetworkDowngradeTime(ctx, networkId); ended {
		t.Fatalf("the App Store's refund started a downgrade at %s while Stripe bills Pro", at)
	}
	requireCheckoutRefused()
}

// The phone offers its own network's devices a route, as its client does when
// it connects, through the public control route.
func provideUserPay6(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device) {
	t.Helper()
	secret := sha256.Sum256(device.Sidecar().Identity().SidecarId.Bytes())
	callUserPay6Control(ctx, t, world, device, &connectprotocol.Provide{Keys: []*connectprotocol.ProvideKey{{
		Mode: connectprotocol.ProvideMode_Network, ProvideSecretKey: secret[:],
	}}})
}

// Asks for the largest contract from one of Sam's devices to another. Answers
// its bytes, zero for a refusal, which must be the balance's.
func requestUserPay6Contract(ctx context.Context, t testing.TB, world *World, from, to *sidecart3.T3Device) model.ByteCount {
	t.Helper()
	frames := callUserPay6Control(ctx, t, world, from, &connectprotocol.CreateContract{
		DestinationId: to.Sidecar().Identity().ClientId.Bytes(), TransferByteCount: uint64(controller.MaxContractTransferByteCount),
	})
	if len(frames) != 1 {
		t.Fatalf("the contract request was answered with %d frames", len(frames))
	}
	message, err := connect.FromFrame(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	result, ok := message.(*connectprotocol.CreateContractResult)
	if !ok || (result.Contract == nil) == (result.Error == nil) {
		t.Fatalf("the contract request was answered %T %v", message, message)
	}
	if result.Error != nil {
		if *result.Error != connectprotocol.ContractError_InsufficientBalance {
			t.Fatalf("the transfer was refused for %s, not its balance", *result.Error)
		}
		return 0
	}
	stored := &connectprotocol.StoredContract{}
	if err := proto.Unmarshal(result.Contract.StoredContractBytes, stored); err != nil || stored.TransferByteCount == 0 {
		t.Fatalf("read the granted contract: %+v, %v", stored, err)
	}
	return model.ByteCount(stored.TransferByteCount)
}

// Requires that a plan which has just ended grants from no contract asked for once api's cached balances have aged out
// (§20.6), which is as long as one may still be granted from them.
func requireUserPay6TransferEnd(ctx context.Context, t testing.TB, world *World, from, to *sidecart3.T3Device) {
	t.Helper()
	bound := time.Now().Add(model.DefaultRelayedReservationSettings().DrawOrderCacheTtl)
	retry := time.NewTicker(250 * time.Millisecond)
	defer retry.Stop()
	for {
		late := bound.Before(time.Now())
		byteCount := requestUserPay6Contract(ctx, t, world, from, to)
		if byteCount == 0 {
			return
		}
		if late {
			t.Fatalf("the refunded plan still granted a contract of %d bytes past its cached balance", byteCount)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-retry.C:
		}
	}
}

// The bytes the services have debited network's transfer allowance.
func userPay6MeteredTransfer(ctx context.Context, t testing.TB, network *WorldNetwork) model.ByteCount {
	t.Helper()
	state, err := caseTransferLedger(ctx, []*sidecart3.T3Network{network.T3Network})
	if err != nil {
		t.Fatalf("read the services' debits: %v", err)
	}
	metered := int64(0)
	for _, line := range state.Lines {
		if line.Account == network.Name {
			metered -= line.Amount
		}
	}
	return model.ByteCount(metered)
}

// Has a device send connect one control message, and returns the frames of the answer.
func callUserPay6Control(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, message proto.Message) []*connectprotocol.Frame {
	t.Helper()
	frame, err := connect.ToFrame(message, connect.DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := proto.Marshal(&connectprotocol.Pack{Frames: []*connectprotocol.Frame{frame}})
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/connect/control", device.Bearer(),
		&controller.ConnectControlArgs{Pack: base64.StdEncoding.EncodeToString(pack)})
	result := &controller.ConnectControlResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, result) != nil || result.Error != nil {
		t.Fatalf("%s's control request (HTTP %d, %+v, %v)", device.Name, status, result.Error, err)
	}
	encoded, err := base64.StdEncoding.DecodeString(result.Pack)
	if err != nil {
		t.Fatal(err)
	}
	answered := &connectprotocol.Pack{}
	if err := proto.Unmarshal(encoded, answered); err != nil {
		t.Fatal(err)
	}
	return answered.Frames
}

// Drains stored-byte deltas before setting the fixture count, then starts
// EVS with the independently checked quota snapshot for the effective tier.
// At what Pro includes nothing is refused, whatever want is past it.
func refreshUserPay6Storage(ctx context.Context, t testing.TB, world *World, networkId server.Id, want *sidecar.QuotaRefusal) {
	t.Helper()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	for _, stored := range []struct {
		byteCount int64
		refusal   *sidecar.QuotaRefusal
	}{{byteCount: userPay6ProStorage}, {byteCount: userPay6StoredBytes, refusal: want}} {
		if err := model.SetNetworkStoredByteCount(ctx, networkId, stored.byteCount); err != nil {
			t.Fatal(err)
		}
		refusal, err := worldStorageOverLimit(ctx, networkId)
		if err != nil || (refusal == nil) != (stored.refusal == nil) || (refusal != nil && *refusal != *stored.refusal) {
			t.Fatalf("storage quota with %d bytes after EVS drained was %+v, want %+v (%v)", stored.byteCount, refusal, stored.refusal, err)
		}
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
}

// Requires the 402 refusal to carry the checked server quota fields.
func requireUserPay6StorageRefusal(ctx context.Context, t testing.TB, writer, reader *sidecar.EvsRepo, path string, want *sidecar.QuotaRefusal) {
	t.Helper()
	const text = "This new fixture file would increase hosted storage."
	written, err := writer.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))})
	refused, ok := sidecar.EvsErrorOf(err)
	if written != nil || !ok || refused.Status != http.StatusPaymentRequired || refused.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_PAYMENT ||
		refused.Quota == nil {
		t.Fatalf("the hosted write did not return a typed upgradeable storage refusal (acknowledged %t, %v)", written != nil, err)
	}
	quota := refused.Quota
	details := sidecar.QuotaRefusal{
		LimitKey: quota.GetLimitKey(), Limit: quota.GetLimit(), Used: quota.GetUsed(),
		Upgrade: quota.GetUpgrade(), RetryAfterMs: quota.GetRetryAfterMs(),
	}
	if details != *want || refused.RetryAfter != 0 {
		t.Fatalf("EVS storage quota was %+v with retry %s, want %+v", details, refused.RetryAfter, *want)
	}
	requireUserPay6Sentence(t, err, &details, "Your network's compute balance can't cover more storage on URnetwork's servers. Adding credit lifts this.")
	assertUserHomeUpgradeAbsent(ctx, t, reader, path)
}

// Reads the actual tier's enforced caps with the enrolled device credential, and that the network's connected devices
// are counted. The tier and its device cap change with the plan. Our servers hold the network's log on every plan, by the
// rule storageRule, "" for the plan's own, and included is what the plan stores there without credit, left out for a
// Team, whose amount follows its seats. Rule and amount are in a snapshot that api keeps for a few seconds (§20.7), so a
// read that starts after a whole snapshot's life must have them.
func requireUserPay6Limits(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, tier model.NetworkTier, devices int64, storageRule string, included ...int64) {
	t.Helper()
	snapshotTtl := model.GetNetworkDowngradeGraceSettings().SnapshotTtl
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for begin := time.Now(); ; {
		fresh := snapshotTtl <= time.Since(begin)
		status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", device.Bearer(), nil)
		limits := &sidecar.QuotaLimits{}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil {
			t.Fatalf("read %s plan limits (HTTP %d, %v): %s", tier, status, err, body)
		}
		stores := limits.StorageRule == storageRule && (len(included) == 0 || limits.StorageIncluded == included[0])
		if !limits.Enforced || limits.Tier != string(tier) || limits.Limits[sidecar.QuotaLimitKeyConcurrentClients] != devices ||
			limits.Limits["storage"] != userPay6HostedStorage || limits.StorageHosted == nil || !*limits.StorageHosted || fresh && !stores {
			t.Fatalf("read %s plan limits, want %d devices and %d bytes included by the rule %q, a snapshot's life after the plan %t: %s", tier, devices, included,
				storageRule, fresh, body)
		}
		if limits.DevicesConnected == nil || *limits.DevicesConnected < 1 {
			t.Fatalf("read %s plan limits with no connected device counted, though %s is", tier, device.Name)
		}
		if stores {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("read %s plan limits: %v", tier, ctx.Err())
		case <-ticker.C:
		}
	}
}

// Requires that one more device of the network's owner is refused at the plan's limit of devices connected at once.
// Pro lifts Community's, which upgrade says, and answers 402. None lifts Pro's own number, which a Team has too, and it
// answers 429 (§20.7).
func requireUserPay6DeviceRefusal(ctx context.Context, t testing.TB, network *WorldNetwork, limit int64, upgrade bool) {
	t.Helper()
	wantStatus := http.StatusTooManyRequests
	if upgrade {
		wantStatus = http.StatusPaymentRequired
	}
	added, err := network.AddSidecars(ctx, 1, nil)
	var refusal *sidecar.SidecarApiError
	if len(added) != 0 || !errors.As(err, &refusal) || refusal.Status != wantStatus || refusal.QuotaRefusal == nil {
		t.Fatalf("enrollment at the %d-device cap was not refused with HTTP %d and the quota (added %d, %v)", limit, wantStatus, len(added), err)
	}
	want := sidecar.QuotaRefusal{LimitKey: sidecar.QuotaLimitKeyConcurrentClients, Limit: limit, Used: limit, Upgrade: upgrade}
	if *refusal.QuotaRefusal != want || refusal.RetryAfterMs != 0 {
		t.Fatalf("enrollment quota was %+v with retry %d ms, want %+v", *refusal.QuotaRefusal, refusal.RetryAfterMs, want)
	}
	// api's refusal is the sentence that a person reads
	words := fmt.Sprintf("Devices connected: %d of %d. Disconnect URnetwork on another device, then try again.", limit, limit)
	if upgrade {
		words = fmt.Sprintf("Devices connected: %d of %d. Disconnect URnetwork on another device, or change to a bigger plan.", limit, limit)
	}
	if refusal.Error() != words || !strings.Contains(err.Error(), words) {
		t.Fatalf("the device limit reads %q in %v, want %q", refusal.Error(), err, words)
	}
}

// Buys Team on a network the published Team creation route has just created.
// The first invoice must grant the tier before Ana can bootstrap her devices.
func buyUserPay6Team(ctx context.Context, world *computeLedgerStripeFixture, settings *WorldTeamSettings) *WorldTeam {
	t := world.t
	t.Helper()
	defer model.Testing_SetEscrowDrawOrder(true)()
	ownerPerson, err := world.NewPerson(ctx, settings.Name)
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-create", ownerPerson.PersonalRoot,
		&model.CreateNetworkTeamArgs{NetworkName: worldTeamNetworkName(settings.Name)})
	created := &model.CreateNetworkTeamResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, created) != nil || created.Error != nil ||
		created.NetworkId == nil || created.MemberId == nil {
		t.Fatalf("create Ana's Team network (HTTP %d, %v)", status, err)
	}
	networkId := *created.NetworkId
	owner := &WorldTeamMember{
		WorldPerson: ownerPerson, MemberId: sidecar.Id(*created.MemberId), Role: bridge.MemberRole_MEMBER_ROLE_OWNER,
		Root: worldTeamCredential(networkId, created.NetworkName, ownerPerson.UserId, *created.MemberId),
	}
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierFree)
	payUserPay6TeamInvoice(ctx, world, networkId, owner.Root)
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierTeam)
	network, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: settings.Name, NetworkId: networkId, OwnerUserId: owner.UserId, OwnerMemberId: owner.MemberId, Root: owner.Root,
	})
	if err != nil {
		t.Fatal(err)
	}
	clients, err := network.AddSidecars(ctx, settings.OwnerDeviceCount, nil)
	if err != nil || len(clients) != settings.OwnerDeviceCount {
		t.Fatalf("enroll Ana's phone and laptop after the Team invoice (%v)", err)
	}
	if err := network.Bootstrap(ctx, clients[0]); err != nil {
		t.Fatal(err)
	}
	owner.devices = clients[:1]
	team := &WorldTeam{
		WorldNetwork: &WorldNetwork{T3Network: network, Clients: clients[:1]}, settings: settings, world: world.World,
		Owner: owner, networkName: created.NetworkName, members: []*WorldTeamMember{owner},
	}
	// her first device files the Team's directory and record by itself, before her other devices' admissions, so the log's
	// order is the same in every run
	if err := team.awaitTeamRepos(ctx, clients[0]); err != nil {
		t.Fatal(err)
	}
	if err := network.Admit(ctx, clients[1:]); err != nil {
		t.Fatal(err)
	}
	owner.devices, team.Clients = clients, clients
	requireUserPay6Limits(ctx, t, world.World, team.Owner.Devices()[0], model.NetworkTierTeam, userPay6TeamDevices, "")
	return team
}

// A person makes their network a team and buys five seats in one checkout: the
// first three together and two further ones, all paid at once, with the data of
// five and room for four more people.
func checkUserPay6FiveSeats(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	t.Helper()
	const seats = userPay6IncludedSeats + 2
	owner, err := world.NewPerson(ctx, "ana-five")
	if err != nil {
		t.Fatal(err)
	}
	networkId, root := makeUserPay6Team(ctx, world, owner)
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierFree)
	defer model.Testing_SetEscrowDrawOrder(true)()
	payUserPay6TeamOrder(ctx, world, &userPay6TeamOrder{
		networkId: networkId, seats: seats, subscriptionId: "sub_fixture_team_five", invoiceId: "in_fixture_team_five_first",
	}, startUserPay6TeamCheckout(ctx, world, root, &controller.TeamCheckoutArgs{Seats: seats}))
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierTeam)
	read := requireUserPay6SeatCounts(ctx, t, world.World, root, seats, seats, 1, 0)
	if len(read.Subscriptions) != 1 || read.Subscriptions[0].Market != string(model.SubscriptionMarketStripe) || read.Seats.Least != userPay6IncludedSeats {
		t.Fatalf("five seats bought at once read as %d subscriptions, of which %d seats stay", len(read.Subscriptions), read.Seats.Least)
	}
}

// Makes the person's own network a team, and answers it with their credential
// as its Owner.
func makeUserPay6Team(ctx context.Context, world *computeLedgerStripeFixture, person *WorldPerson) (networkId server.Id, root string) {
	t := world.t
	t.Helper()
	networkId = person.PersonalNetworkId
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-create", person.PersonalRoot, &model.CreateNetworkTeamArgs{})
	created := &model.CreateNetworkTeamResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, created) != nil || created.Error != nil ||
		created.NetworkId == nil || *created.NetworkId != networkId || created.MemberId == nil {
		t.Fatalf("%s makes their network a team: HTTP %d %s (%v)", person.Name, status, body, err)
	}
	return networkId, worldTeamCredential(networkId, created.NetworkName, person.UserId, *created.MemberId)
}

// Ana, Ben and Cleo hold the first three seats; an Auditor and a Billing admin
// hold none. The two admins invite one more person each at the same moment, and
// both joins wait, reaching nothing, until a seat is bought and paid up front.
// Ana and Fay, who may buy, buy the same seat at the same moment: it is bought
// once and lets in who joined first. A seat that somebody leaves goes to the
// person who waits, and one that nobody holds stays paid until it is removed.
func checkUserPay6TeamSeats(ctx context.Context, world *computeLedgerStripeFixture, team *WorldTeam) {
	t := world.t
	t.Helper()
	defer worldRunConfigLogEffects(team.world.T3().Context())()
	ana := team.Owner.Devices()[0]
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), 1)
	ben := addUserPay6Member(ctx, t, team, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	if _, err := team.SetAdmins(ctx, ana, []*WorldTeamMember{ben}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	cleo := addUserPay6Member(ctx, t, team, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), userPay6IncludedSeats)
	// the seats are full: an Auditor and a Billing admin join all the same
	auditor := addUserPay6Member(ctx, t, team, "auditor", bridge.MemberRole_MEMBER_ROLE_AUDITOR, 1)
	fay := addUserPay6Member(ctx, t, team, "fay", bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 0)
	state := ana.Follower().VerifiedState()
	if state == nil || state.Member(auditor.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_AUDITOR ||
		state.Member(fay.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN {
		t.Fatal("the Owner's signed membership state did not carry the Auditor and Billing admin roles")
	}
	for member, role := range map[*WorldTeamMember]model.NetworkMemberRole{auditor: model.NetworkMemberRoleAuditor, fay: model.NetworkMemberRoleBillingAdmin} {
		if err := team.AwaitServerRole(ctx, member, role); err != nil {
			t.Fatalf("mirror %s's signed role (%v)", member.Name, err)
		}
	}
	now := server.NowUtc()
	requireUserPay6RecentClients(ctx, t, team.NetworkId, now, map[*WorldTeamMember]int64{
		team.Owner: 2, ben: 1, cleo: 1, auditor: 1, fay: 0,
	})
	requireUserPay6Seats(ctx, t, team, now, userPay6IncludedSeats)
	requireUserPay6SeatCounts(ctx, t, world.World, team.Owner.Root, userPay6IncludedSeats, userPay6IncludedSeats, userPay6IncludedSeats, 0)
	t.Log("PAY-6 the first three seats hold the Owner, an Admin and a Member, the Auditor and the Billing admin none")
	requireUserPay6RaiseRefused(ctx, t, team, auditor, bridge.MemberRole_MEMBER_ROLE_AUDITOR, userPay6IncludedSeats, userPay6IncludedSeats)
	t.Log("PAY-6 the Auditor is made no Member while every seat is taken")
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	requireUserPay6SeatMeter(ctx, t, team.NetworkId, day, userPay6IncludedSeats)

	store, closeStore := openUserPay6SeatStore(ctx, t, team.NetworkId)
	defer closeStore()
	people := make([]*WorldPerson, 2)
	for i, name := range []string{"dee", "eli"} {
		person, err := team.world.NewPerson(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		people[i] = person
	}
	type invitationAnswer struct {
		person *WorldPerson
		invite *WorldTeamInvite
		err    error
	}
	start := make(chan struct{})
	invited := make(chan invitationAnswer, len(people))
	for i, admin := range []*WorldTeamMember{team.Owner, ben} {
		go func() {
			<-start
			person := people[i]
			invite, err := team.Invite(ctx, admin, admin.Devices()[0], person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
			invited <- invitationAnswer{person: person, invite: invite, err: err}
		}()
	}
	close(start)
	waiting, invites := []*WorldTeamMember{}, []*WorldTeamInvite{}
	for range people {
		select {
		case answer := <-invited:
			if answer.err != nil {
				t.Fatal(answer.err)
			}
			if !answer.invite.SeatsFull {
				t.Fatalf("%s's invitation does not say that every seat is taken", answer.person.Name)
			}
			member, err := team.Accept(ctx, answer.person, answer.invite)
			if err != nil {
				t.Fatal(err)
			}
			if !member.WaitingForSeat {
				t.Fatalf("%s joined past the Team's paid seats", member.Name)
			}
			requireUserPay6Waiting(ctx, t, world.World, team, member)
			waiting, invites = append(waiting, member), append(invites, answer.invite)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	t.Log("PAY-6 the fourth and the fifth person wait for a seat")
	checkUserPay6SeatReaders(ctx, t, world.World, team, []*WorldTeamMember{ben, cleo, auditor}, fay, waiting)
	checkUserPay6SeatApprovals(ctx, world, store, team, fay, waiting)
	for i, member := range waiting {
		admitUserPay6Member(ctx, t, team, member, invites[i], 1)
	}
	t.Log("PAY-6 each seat was bought once, charged for the rest of the period and gave one waiting person their place")

	requireUserPay6Seats(ctx, t, team, server.NowUtc(), 5)
	requireUserPay6SeatMeter(ctx, t, team.NetworkId, day.AddDate(0, 0, 1), 5)
	// a phone and a laptop of one person are two of the plan's devices and one of its seats
	requireUserPay6DeviceRefusal(ctx, t, team.WorldNetwork, userPay6TeamDevices, false)
	last := waiting[1]
	if _, err := team.RemoveMember(ctx, team.Owner, ana, last); err != nil {
		t.Fatal(err)
	}
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), 4)
	requireUserPay6SeatMeter(ctx, t, team.NetworkId, day.AddDate(0, 0, 2), 4)
	// the seat they left is free: it goes to one of two people who hold none, and comes back with their old role
	if _, err := team.ChangeRole(ctx, ana, auditor, bridge.MemberRole_MEMBER_ROLE_MEMBER); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, auditor, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	requireUserPay6RaiseRefused(ctx, t, team, fay, bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 5, 5)
	if _, err := team.ChangeRole(ctx, ana, auditor, bridge.MemberRole_MEMBER_ROLE_AUDITOR); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, auditor, model.NetworkMemberRoleAuditor); err != nil {
		t.Fatal(err)
	}
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), 4)
	t.Log("PAY-6 the Auditor is made a Member with the seat the last person left, and the Billing admin is not")
	checkUserPay6FreedSeat(ctx, world, team, ben)
	checkUserPay6SeatRemoval(ctx, t, world.World, store, team, ben)
	// a seat is held by a person, not by their being at work
	requireUserPay6Seats(ctx, t, team, server.NowUtc().Add(model.DefaultTeamUsageSettings().SeatActiveWindow+time.Hour), 4)
}

// The Owner cannot make member, whose role takes no seat, a Member while none
// of the limit seats that renew is free: the plan says so in the words a join
// waits with, their device signs nothing, and api refuses the statement of a
// device that signs it all the same. The log and the seats stay as they are.
func requireUserPay6RaiseRefused(ctx context.Context, t testing.TB, team *WorldTeam, member *WorldTeamMember, role bridge.MemberRole, limit int64, used int64) {
	t.Helper()
	ana := team.Owner.Devices()[0]
	before := ana.Follower().Client().Pin().GetVersion()
	want := &sidecar.QuotaRefusal{LimitKey: model.TeamSeatLimitKey, Limit: limit, Used: used, Upgrade: true}
	plan, err := ana.Sidecar().PlanMemberRole(ctx, member.MemberId, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Seats == nil || *plan.Seats != *want || plan.Held() == nil || plan.Held().Error() != sidecar.LimitSentence(want) {
		t.Fatalf("the plan that makes %s a Member names the seats %+v: %v", member.Name, plan.Seats, plan.Held())
	}
	var seatsErr *sidecar.TeamSeatsError
	if _, err := team.ChangeRole(ctx, ana, member, bridge.MemberRole_MEMBER_ROLE_MEMBER); !errors.As(err, &seatsErr) {
		t.Fatalf("%s was made a Member past the Team's paid seats: %v", member.Name, err)
	}
	_, err = team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
		MemberId: member.MemberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
	})
	if refusal := sidecar.TeamSeatsRefusalOf(err); refusal == nil || *refusal != *want {
		t.Fatalf("api answers the statement that makes %s a Member: %v", member.Name, err)
	}
	state := ana.Follower().VerifiedState()
	if after := ana.Follower().Client().Pin().GetVersion(); after != before || state == nil || state.Member(member.MemberId).GetRole() != role {
		t.Fatalf("a refused change moved the log from %d to %d, where %s is %s", before, after, member.Name, state.Member(member.MemberId).GetRole())
	}
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), used)
}

// Who may read and who may buy: the Owner and the Billing admin read the seats,
// their price and who waits. An Admin's settings say how many wait, and not who.
// No other role reads the billing, asks for a price, changes the seats or opens
// a checkout. others are an Admin first, then people of the other roles.
func checkUserPay6SeatReaders(ctx context.Context, t testing.TB, world *World, team *WorldTeam, others []*WorldTeamMember, fay *WorldTeamMember, waiting []*WorldTeamMember) {
	t.Helper()
	// the page shows the web's prices while its checkout sells
	defer model.Testing_SetEscrowDrawOrder(true)()
	const usd = userPay6MonthlyCents / 100
	waitingCount := int64(len(waiting))
	for _, reader := range []*WorldTeamMember{team.Owner, fay} {
		read := requireUserPay6SeatCounts(ctx, t, world, reader.Root, userPay6IncludedSeats, userPay6IncludedSeats, userPay6IncludedSeats, waitingCount)
		if offer := read.Offer; offer == nil || offer.FirstSeats != userPay6IncludedSeats || len(offer.Web) != 1 ||
			offer.Web[0].Term != controller.TeamTermMonth || offer.Web[0].FirstSeatsUsd != usd || offer.Web[0].SeatUsd != usd {
			t.Fatalf("%s reads that seats are sold as %+v, want the first %d and each further one at $%d a month", reader.Name, offer, userPay6IncludedSeats, usd)
		}
		if len(read.Seats.WaitingMembers) != len(waiting) {
			t.Fatalf("%s reads %d people waiting, want %d", reader.Name, len(read.Seats.WaitingMembers), len(waiting))
		}
		for i, wait := range read.Seats.WaitingMembers {
			if since, waits := userPay6WaitingRow(ctx, t, wait.MemberId); wait.MemberId != server.Id(waiting[i].MemberId) || wait.Email == nil ||
				*wait.Email != waiting[i].Email || !waits || !wait.WaitTime.Equal(since) {
				t.Fatalf("%s reads %+v waiting in place %d, want %s since %s", reader.Name, wait, i, waiting[i].Name, since)
			}
		}
	}
	if roles := model.TeamSeatApproverRoles(); !slices.Equal(roles, []model.NetworkMemberRole{model.NetworkMemberRoleOwner, model.NetworkMemberRoleBillingAdmin}) {
		t.Fatalf("a join that waits is told that %v may add a seat", roles)
	}

	for i, member := range others {
		status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/network/team-settings", member.Root, nil)
		settings := &model.GetNetworkTeamSettingsResult{}
		switch {
		case err != nil || i != 0 && status != http.StatusForbidden:
			t.Fatalf("%s reads the Team's settings with HTTP %d (%v)", member.Name, status, err)
		case i != 0:
		case status != http.StatusOK || json.Unmarshal(body, settings) != nil || settings.Seats == nil ||
			*settings.Seats != model.NetworkTeamSeats{Paid: userPay6IncludedSeats, Used: userPay6IncludedSeats, Waiting: waitingCount}:
			t.Fatalf("the Admin %s reads the seats %+v with HTTP %d", member.Name, settings.Seats, status)
		}
		for _, wait := range waiting {
			if bytes.Contains(body, []byte(wait.Email)) || bytes.Contains(body, []byte(wait.MemberId.String())) {
				t.Fatalf("%s, who reads no billing, reads that %s waits", member.Name, wait.Name)
			}
		}
		for _, refused := range []struct {
			method string
			path   string
			args   any
		}{
			{http.MethodGet, "/network/team-billing", nil},
			{http.MethodPost, "/network/team-seats-quote", &controller.TeamSeatsQuoteArgs{Seats: userPay6IncludedSeats + 1}},
			{http.MethodPost, "/network/team-seats", &controller.TeamSeatsArgs{
				Seats: userPay6IncludedSeats + 1, FromSeats: userPay6IncludedSeats, FromNextSeats: userPay6IncludedSeats, Currency: "usd",
			}},
			{http.MethodPost, "/network/team-checkout", &controller.TeamCheckoutArgs{Seats: userPay6IncludedSeats + 1}},
		} {
			if status, _, err := world.T3().Api().Call(ctx, refused.method, refused.path, member.Root, refused.args); err != nil || status != http.StatusForbidden {
				t.Fatalf("%s asked %s %s and was answered HTTP %d (%v)", member.Name, refused.method, refused.path, status, err)
			}
		}
	}
}

// Ana and Fay read the same price and buy at the same moment: the seat is
// bought once, for the person who joined first, and the other is told that the
// seats changed. The same purchase again charges nothing, and one more seat lets
// the last person in.
func checkUserPay6SeatApprovals(ctx context.Context, world *computeLedgerStripeFixture, store *userPay6SeatStore, team *WorldTeam, fay *WorldTeamMember, waiting []*WorldTeamMember) {
	t := world.t
	t.Helper()
	period := store.subscription.AnchorTime
	month := period.Sub(period.AddDate(0, -1, 0))
	const firstSeats = userPay6IncludedSeats + 1
	approvers := []*WorldTeamMember{team.Owner, fay}
	quotes := make([]*controller.TeamSeatsQuote, len(approvers))
	for i, approver := range approvers {
		before := server.NowUtc().Unix()
		quote := quoteUserPay6Seats(ctx, t, world.World, approver.Root, firstSeats)
		cents := userPay6SeatCents(1, period.Sub(time.Unix(quote.ProrationTime, 0)), month)
		if quote.AmountNow != cents || cents <= 0 || userPay6MonthlyCents < cents || quote.Currency != "usd" ||
			quote.ProrationTime < before || server.NowUtc().Unix() < quote.ProrationTime {
			t.Fatalf("%s's quote is %d %s now, from %d, want %d usd", approver.Name, quote.AmountNow, quote.Currency, quote.ProrationTime, cents)
		}
		if quote.FromSeats != userPay6IncludedSeats || quote.FromNextSeats != userPay6IncludedSeats || quote.Seats != firstSeats ||
			quote.Term != controller.TeamTermMonth || !quote.RenewTime.Equal(period) {
			t.Fatalf("%s's quote is %+v, want %d seats after %d, renewed monthly at %s", approver.Name, quote, firstSeats, userPay6IncludedSeats, period)
		}
		quotes[i] = quote
	}
	if charges := store.charged(); len(charges) != 0 {
		t.Fatalf("a quote alone made %d charges", len(charges))
	}

	start := make(chan struct{})
	answers := make([]*controller.TeamSeatsResult, len(approvers))
	var approving sync.WaitGroup
	for i, approver := range approvers {
		approving.Go(func() {
			<-start
			status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-seats", approver.Root, userPay6SeatsArgs(quotes[i]))
			answer := &controller.TeamSeatsResult{}
			if err == nil && status == http.StatusOK && json.Unmarshal(body, answer) == nil {
				answers[i] = answer
			}
		})
	}
	close(start)
	approving.Wait()
	buyer := -1
	for i, answer := range answers {
		switch {
		case answer == nil:
			t.Fatalf("%s's purchase was not answered", approvers[i].Name)
		case answer.Error == nil:
			if 0 <= buyer {
				t.Fatal("two purchases of one need were both made")
			}
			buyer = i
		case answer.Error.Code != controller.TeamSeatsErrorCodeChanged && answer.Error.Code != controller.TeamSeatsErrorCodeBusy:
			t.Fatalf("%s's purchase answered %+v", approvers[i].Name, answer.Error)
		}
	}
	if buyer < 0 || answers[buyer].Seats != firstSeats || answers[buyer].NextSeats != firstSeats {
		t.Fatalf("no purchase left the Team %d seats: %+v", firstSeats, answers)
	}
	if answers[buyer].AdmittedCount != 1 {
		t.Fatalf("the bought seat let in %d who waited, want 1", answers[buyer].AdmittedCount)
	}
	charges := store.charged()
	if len(charges) != 1 || charges[0].cents != quotes[buyer].AmountNow || store.seats() != 1 {
		t.Fatalf("two purchases left %d charges and %d further seats", len(charges), store.seats())
	}
	requireUserPay6SeatCounts(ctx, t, world.World, fay.Root, firstSeats, firstSeats, firstSeats, 1)
	if _, waits := userPay6WaitingRow(ctx, t, server.Id(waiting[0].MemberId)); waits {
		t.Fatalf("%s joined first and still waits", waiting[0].Name)
	}
	requireUserPay6Waiting(ctx, t, world.World, team, waiting[1])
	// the same purchase again, as after an answer that was lost, and the other's old price
	for i, approver := range approvers {
		if again := changeUserPay6Seats(ctx, t, world.World, approver.Root, quotes[i]); again.Error == nil || again.Error.Code != controller.TeamSeatsErrorCodeChanged {
			t.Fatalf("%s's price of seats that changed since answered %+v", approver.Name, again)
		}
	}
	if charges := store.charged(); len(charges) != 1 || store.seats() != 1 {
		t.Fatalf("the old prices left %d charges and %d further seats", len(charges), store.seats())
	}
	requireUserPay6SeatCounts(ctx, t, world.World, fay.Root, firstSeats, firstSeats, firstSeats, 1)

	const seats = firstSeats + 1
	other := approvers[1-buyer]
	quote := quoteUserPay6Seats(ctx, t, world.World, other.Root, seats)
	if bought := changeUserPay6Seats(ctx, t, world.World, other.Root, quote); bought.Error != nil || bought.Seats != seats || bought.NextSeats != seats || bought.AdmittedCount != 1 {
		t.Fatalf("the second seat's purchase answered %+v", bought)
	}
	if _, waits := userPay6WaitingRow(ctx, t, server.Id(waiting[1].MemberId)); waits {
		t.Fatalf("%s still waits after the second seat", waiting[1].Name)
	}
	charges = store.charged()
	if len(charges) != 2 || charges[1].cents != quote.AmountNow || charges[1].from != 1 || charges[1].to != 2 {
		t.Fatalf("the second seat left %d charges", len(charges))
	}
	for _, charge := range charges {
		store.deliver(ctx, world, charge)
	}
	store.requireSeatGrants(ctx, t)
	requireUserPay6SeatCounts(ctx, t, world.World, team.Owner.Root, seats, seats, seats, 0)
}

// The two admins invite two people at the same moment, for whom one of the five
// seats is left: one has it, with no device, and the other waits and has no
// access. The seat of the one who goes is theirs at once, and the seats' job
// finds nobody left to seat. They go too, so the Team keeps a free seat.
func checkUserPay6FreedSeat(ctx context.Context, world *computeLedgerStripeFixture, team *WorldTeam, ben *WorldTeamMember) {
	t := world.t
	t.Helper()
	const paid = userPay6IncludedSeats + 2
	// the device of the person who went last may count until the exchange lets it go
	defer model.Testing_SetConcurrentClientsLimit(userPay6FreeDevices, userPay6TeamDevices+1)()
	type joinAnswer struct {
		member *WorldTeamMember
		invite *WorldTeamInvite
		err    error
	}
	start := make(chan struct{})
	joins := make(chan joinAnswer, 2)
	for name, admin := range map[string]*WorldTeamMember{"gus": team.Owner, "hana": ben} {
		person, err := team.world.NewPerson(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			invite, err := team.Invite(ctx, admin, admin.Devices()[0], person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
			if err != nil {
				joins <- joinAnswer{err: err}
				return
			}
			member, err := team.Accept(ctx, person, invite)
			joins <- joinAnswer{member: member, invite: invite, err: err}
		}()
	}
	close(start)
	var seated, waiting *joinAnswer
	for range 2 {
		select {
		case join := <-joins:
			if join.err != nil {
				t.Fatal(join.err)
			}
			pending := model.GetNetworkMember(ctx, server.Id(join.member.MemberId)).Pending
			if pending != join.member.WaitingForSeat {
				t.Fatalf("%s was told that they wait %t, and waits %t", join.member.Name, join.member.WaitingForSeat, pending)
			}
			held := &seated
			if pending {
				held = &waiting
			}
			if *held != nil {
				t.Fatal("two people joined for the last seat, and not one of them waits")
			}
			*held = &join
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	admitUserPay6Member(ctx, t, team, seated.member, seated.invite, 0)
	requireUserPay6RecentClients(ctx, t, team.NetworkId, server.NowUtc(), map[*WorldTeamMember]int64{seated.member: 0})
	requireUserPay6SeatCounts(ctx, t, world.World, team.Owner.Root, paid, paid, paid, 1)
	requireUserPay6Waiting(ctx, t, world.World, team, waiting.member)
	t.Log("PAY-6 a Member with no device has the last seat, and the sixth person waits and has no access")

	ana := team.Owner.Devices()[0]
	if _, err := team.RemoveMember(ctx, team.Owner, ana, seated.member); err != nil {
		t.Fatal(err)
	}
	if _, waits := userPay6WaitingRow(ctx, t, server.Id(waiting.member.MemberId)); waits {
		t.Fatalf("%s still waits for the seat that %s left", waiting.member.Name, seated.member.Name)
	}
	requireUserPay6SeatCounts(ctx, t, world.World, team.Owner.Root, paid, paid, paid, 0)
	jobSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	if result, err := controller.RefreshTeamSeats(&controller.RefreshTeamSeatsArgs{}, jobSession); err != nil || result.AdmittedCount != 0 {
		t.Fatalf("the freed seat was given twice (%+v, %v)", result, err)
	}
	requireUserPay6SeatCounts(ctx, t, world.World, team.Owner.Root, paid, paid, paid, 0)
	admitUserPay6Member(ctx, t, team, waiting.member, waiting.invite, 1)
	t.Log("PAY-6 the person who waited has the freed seat and a device")
	if _, err := team.RemoveMember(ctx, team.Owner, ana, waiting.member); err != nil {
		t.Fatal(err)
	}
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), paid-1)
}

// The seat of a person who left stays paid. An Admin removes no seat, a seat
// that someone holds is never removed, nor one of the first three, and a free
// one stops at the period's end with nothing given back.
func checkUserPay6SeatRemoval(ctx context.Context, t testing.TB, world *World, store *userPay6SeatStore, team *WorldTeam, ben *WorldTeamMember) {
	t.Helper()
	const paid, held = userPay6IncludedSeats + 2, userPay6IncludedSeats + 1
	charges := len(store.charged())
	requireUserPay6SeatCounts(ctx, t, world, team.Owner.Root, paid, paid, held, 0)
	remove := func(root string, seats int64) (int, *controller.TeamSeatsResult) {
		return callUserPay6Seats[controller.TeamSeatsResult](ctx, t, world, root, http.MethodPost, "/network/team-seats",
			&controller.TeamSeatsArgs{Seats: seats, FromSeats: paid, FromNextSeats: paid, Currency: "usd"})
	}
	if status, _ := remove(ben.Root, held); status != http.StatusForbidden {
		t.Fatalf("an Admin removed a seat with HTTP %d", status)
	}
	if status, refused := remove(team.Owner.Root, held-1); status != http.StatusOK || refused.Error == nil || refused.Error.Code != controller.TeamSeatsErrorCodeInUse ||
		refused.Error.MinSeats != held || !strings.HasPrefix(refused.Error.Message, fmt.Sprintf("%d people hold a seat.", held)) {
		t.Fatalf("removing a held seat answered HTTP %d, %+v", status, refused.Error)
	}
	if status, refused := remove(team.Owner.Root, userPay6IncludedSeats-1); status != http.StatusOK || refused.Error == nil ||
		refused.Error.Code != controller.TeamCheckoutErrorCodeSeatsTooFew || refused.Error.MinSeats != userPay6IncludedSeats {
		t.Fatalf("removing one of the first seats answered HTTP %d, %+v", status, refused.Error)
	}
	requireUserPay6SeatCounts(ctx, t, world, team.Owner.Root, paid, paid, held, 0)
	quote := quoteUserPay6Seats(ctx, t, world, team.Owner.Root, held)
	if quote.AmountNow != 0 || quote.FromSeats != paid || quote.FromNextSeats != paid || !quote.RenewTime.Equal(store.subscription.AnchorTime) {
		t.Fatalf("the removal's quote is %+v, want nothing charged and the seats until %s", quote, store.subscription.AnchorTime)
	}
	if removed := changeUserPay6Seats(ctx, t, world, team.Owner.Root, quote); removed.Error != nil || removed.Seats != paid || removed.NextSeats != held {
		t.Fatalf("removing the free seat answered %+v", removed)
	}
	// the same press again names seats that changed since
	if again := changeUserPay6Seats(ctx, t, world, team.Owner.Root, quote); again.Error == nil || again.Error.Code != controller.TeamSeatsErrorCodeChanged {
		t.Fatalf("the same removal again answered %+v", again)
	}
	requireUserPay6SeatCounts(ctx, t, world, team.Owner.Root, paid, held, held, 0)
	if store.seats() != 1 || len(store.charged()) != charges {
		t.Fatalf("after the removal the processor renews %d further seats and made %d charges, want 1 and %d", store.seats(), len(store.charged()), charges)
	}
}

// Creates and accepts a signed role invitation from the Team Owner's device.
func addUserPay6Member(ctx context.Context, t testing.TB, team *WorldTeam, name string, role bridge.MemberRole, deviceCount int) *WorldTeamMember {
	t.Helper()
	member, _ := addUserPay6InvitedMember(ctx, t, team, name, role, deviceCount)
	return member
}

// addUserPay6Member with the invitation, by which the first device of a person who has none yet joins later.
func addUserPay6InvitedMember(ctx context.Context, t testing.TB, team *WorldTeam, name string, role bridge.MemberRole, deviceCount int) (*WorldTeamMember, *WorldTeamInvite) {
	t.Helper()
	person, err := team.world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, team.Owner.Devices()[0], person.Email, role)
	if err != nil {
		t.Fatal(err)
	}
	return enrollUserPay6Member(ctx, t, team, person, invite, deviceCount), invite
}

// Files membership through the owner and enrolls the requested real clients.
func enrollUserPay6Member(ctx context.Context, t testing.TB, team *WorldTeam, person *WorldPerson, invite *WorldTeamInvite, deviceCount int) *WorldTeamMember {
	t.Helper()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	admitUserPay6Member(ctx, t, team, member, invite, deviceCount)
	return member
}

// Files the membership of a person whose join was accepted, and enrolls the
// requested clients.
func admitUserPay6Member(ctx context.Context, t testing.TB, team *WorldTeam, member *WorldTeamMember, invite *WorldTeamInvite, deviceCount int) {
	t.Helper()
	if _, err := team.AdmitMember(ctx, team.Owner.Devices()[0], member); err != nil {
		t.Fatal(err)
	}
	if _, err := team.AddMemberDevices(ctx, member, invite, deviceCount); err != nil {
		t.Fatal(err)
	}
}

// Witnesses each fixture person's recent clients independently of their role
// so a missing client cannot stand in for the Auditor's seat exclusion.
func requireUserPay6RecentClients(ctx context.Context, t testing.TB, networkId server.Id, at time.Time, wantCounts map[*WorldTeamMember]int64) {
	t.Helper()
	counts := map[server.Id]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT owner.member_id, COUNT(*)
			FROM network_client client
			JOIN network_client_owner owner ON owner.client_id = client.client_id
			WHERE client.network_id = $1 AND owner.member_id IS NOT NULL AND $2 < client.auth_time AND client.auth_time <= $3
			GROUP BY owner.member_id`, networkId, at.Add(-model.DefaultTeamUsageSettings().SeatActiveWindow), at)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var memberId server.Id
				var count int64
				server.Raise(rows.Scan(&memberId, &count))
				counts[memberId] = count
			}
		})
	})
	for member, want := range wantCounts {
		if got := counts[server.Id(member.MemberId)]; got != want {
			t.Fatalf("the Team has %d recent clients for %s, want %d", got, member.Name, want)
		}
	}
}

// The seats the Team's people hold at the supplied instant.
func requireUserPay6Seats(ctx context.Context, t testing.TB, team *WorldTeam, at time.Time, want int64) {
	t.Helper()
	if got := userPay6HeldSeats(ctx, team.NetworkId, at); got != want {
		roles, err := worldNetworkMemberRoles(ctx, team.NetworkId)
		if err != nil {
			t.Fatalf("%d people hold a seat, want %d (read mirrored roles: %v)", got, want, err)
		}
		memberRoles := map[string]string{}
		for _, member := range team.Members() {
			memberRoles[member.Name] = roles[server.Id(member.MemberId)]
		}
		t.Fatalf("%d people hold a seat, want %d (mirrored fixture roles %v)", got, want, memberRoles)
	}
}

// Runs and retries the real daily usage rollup at that day's simulated close:
// the day keeps how many seats were held, and no meter bills one, since seats
// are bought up front.
func requireUserPay6SeatMeter(ctx context.Context, t testing.TB, networkId server.Id, day time.Time, want int64) {
	t.Helper()
	for range 2 {
		if _, err := model.RollupTeamServiceUsage(ctx, day, nil, 100, day.AddDate(0, 0, 1).Add(time.Minute)); err != nil {
			t.Fatalf("roll up Team seats for %s (%v)", day.Format(time.DateOnly), err)
		}
	}
	var rows, held int64
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(SUM(quantity), 0)::bigint FROM network_service_usage
			WHERE network_id = $1 AND usage_day = $2 AND meter = $3`, networkId, day, model.TeamMeterSeats).Scan(&rows, &held))
	})
	if rows != 1 || held != want {
		t.Fatalf("%s keeps %d rows of %d held seats, want one of %d", day.Format(time.DateOnly), rows, held, want)
	}
	for _, report := range model.GetStripeMeterReports(ctx, networkId, day) {
		if report.Meter == model.TeamMeterSeats {
			t.Fatalf("a meter bills %d seats of %s, which are bought up front", report.Value, day.Format(time.DateOnly))
		}
	}
}

// How many of a Team's seats are in use at a time.
func userPay6HeldSeats(ctx context.Context, networkId server.Id, at time.Time) int64 {
	return model.GetTeamSeats(ctx, networkId, at).Used
}

// One Team's purchase at the private Stripe: the seats its checkout is to sell,
// and what Stripe names its subscription and first invoice.
type userPay6TeamOrder struct {
	networkId      server.Id
	seats          int64
	subscriptionId string
	invoiceId      string
}

// The purchase of the first three seats alone.
func newUserPay6TeamOrder(networkId server.Id) *userPay6TeamOrder {
	return &userPay6TeamOrder{networkId: networkId, seats: userPay6IncludedSeats, subscriptionId: userPay6Subscription, invoiceId: userPay6FirstInvoice}
}

// The seats past the first three, each a price of its own.
func (self *userPay6TeamOrder) furtherSeats() int64 {
	return self.seats - userPay6IncludedSeats
}

// Extends the private store with the recurring price and invoice shapes that
// FakeStripe's one-time Checkout does not serve. The webhook goes through
// the public verifier and the API's normal Team subscription writer.
func payUserPay6TeamInvoice(ctx context.Context, world *computeLedgerStripeFixture, networkId server.Id, root string) {
	world.t.Helper()
	payUserPay6TeamInvoiceFrom(ctx, world, networkId, startUserPay6TeamCheckout(ctx, world, root, &controller.TeamCheckoutArgs{}))
}

// Starts the Checkout that root's person asks the public route for.
func startUserPay6TeamCheckout(ctx context.Context, world *computeLedgerStripeFixture, root string, args *controller.TeamCheckoutArgs) func() (*controller.TeamCheckoutResult, error) {
	return func() (*controller.TeamCheckoutResult, error) {
		status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-checkout", root, args)
		result := &controller.TeamCheckoutResult{}
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("the Checkout route answered HTTP %d", status)
		}
		return result, json.Unmarshal(body, result)
	}
}

// The same first invoice, for the Checkout that checkout starts.
func payUserPay6TeamInvoiceFrom(ctx context.Context, world *computeLedgerStripeFixture, networkId server.Id,
	checkout func() (*controller.TeamCheckoutResult, error),
) {
	world.t.Helper()
	payUserPay6TeamOrder(ctx, world, newUserPay6TeamOrder(networkId), checkout)
}

// Sells order by the Checkout that checkout starts, and delivers its first
// invoice twice.
func payUserPay6TeamOrder(ctx context.Context, world *computeLedgerStripeFixture, order *userPay6TeamOrder,
	checkout func() (*controller.TeamCheckoutResult, error),
) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	networkId := order.networkId
	forms := make(chan url.Values, 1)
	invoices := make(chan map[string]any, 1)
	private := startUserPay6TeamOrderStripe(world, order, forms, invoices)
	defer private.Close()
	defer installUserPay6Stripe(t, private)()
	started := server.NowUtc().Truncate(time.Second)
	result, err := checkout()
	if err != nil {
		t.Fatalf("start the hosted Team Checkout: %v", err)
	}
	if result.Error != nil || result.UiMode != "hosted" ||
		result.SessionId != userPay6StripeSession || result.CheckoutUrl != "https://checkout.stripe.example/c/"+userPay6StripeSession {
		code := ""
		if result.Error != nil {
			code = result.Error.Code
		}
		t.Fatalf("start the hosted Team Checkout (code %q)", code)
	}
	var form url.Values
	select {
	case form = <-forms:
	case <-ctx.Done():
		t.Fatalf("read the Stripe Checkout request (%v)", ctx.Err())
	}
	anchorUnix, err := strconv.ParseInt(form.Get("subscription_data[billing_cycle_anchor]"), 10, 64)
	anchor := time.Unix(anchorUnix, 0).UTC()
	customerId := form.Get("customer")
	if err != nil || !anchor.After(started) || anchor.Hour() != 0 || customerId == "" || form.Get("mode") != "subscription" ||
		form.Get("client_reference_id") != networkId.String() || form.Get("subscription_data[metadata][team]") != "1" ||
		form.Get("subscription_data[metadata][network_id]") != networkId.String() || form.Get("line_items[0][price]") != userPay6BasePrice ||
		form.Get("line_items[0][quantity]") != "1" {
		t.Fatal("Stripe Checkout did not buy the first three seats together, with the correct network identity")
	}
	furtherSeats := order.furtherSeats()
	if furtherSeats == 0 && form.Has("line_items[1][price]") || 0 < furtherSeats && (form.Get("line_items[1][price]") != userPay6SeatPrice ||
		form.Get("line_items[1][quantity]") != strconv.FormatInt(furtherSeats, 10)) || form.Has("line_items[2][price]") {
		t.Fatalf("Stripe Checkout sells %s of %q past the first three seats, want %d", form.Get("line_items[1][quantity]"), form.Get("line_items[1][price]"), furtherSeats)
	}
	// The external invoice bills the checkout's short initial period once: the
	// first seats' price, and one for each further seat.
	monthlyCents := userPay6MonthlyCents * time.Duration(1+furtherSeats)
	firstCents := max(1, int(monthlyCents*anchor.Sub(started)/anchor.AddDate(0, 1, 0).Sub(anchor)))
	invoices <- userPay6Invoice(order, customerId, started, anchor, firstCents)
	var firstGrantId server.Id
	for attempt := range 2 {
		deliverUserPay6Invoice(ctx, world, "evt_"+order.invoiceId, controller.StripeEventInvoiceObject{
			Id: order.invoiceId, Total: firstCents, Customer: customerId, Currency: "usd", BillingReason: "subscription_create",
		}, started)
		grantId := requireUserPay6TeamInvoiceCredit(ctx, t, order, customerId, started, anchor, firstCents)
		if attempt == 0 {
			firstGrantId = grantId
		} else if grantId != firstGrantId {
			t.Fatal("replaying the signed invoice replaced the active Team grant")
		}
		t.Logf("PAY-6 Team invoice delivery %d left one renewal and one active grant for %d gross cents", attempt+1, firstCents)
	}
}

// Points the API's Stripe calls at one private server, with the prices and
// return addresses its checkouts need. The answer restores them.
func installUserPay6Stripe(t testing.TB, private *httptest.Server) func() {
	t.Helper()
	popConfig := server.Config.PushSimpleResource("stripe.yml", fmt.Appendf(nil, `compute:
  product_id: prod_integration
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
checkout:
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
subscription_prices:
  monthly: %s
team_prices:
  seats_month: %s
  seat_month: %s
`, userPay6ProPrice, userPay6BasePrice, userPay6SeatPrice))
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL: stripe.String(private.URL), HTTPClient: private.Client(), MaxNetworkRetries: stripe.Int64(0),
	}))
	restoreOrigin, err := controller.Testing_UseLoopbackStripeOrigin(private.URL)
	if err != nil {
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		popConfig()
		t.Fatal(err)
	}
	return func() {
		restoreOrigin()
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		popConfig()
	}
}

// Posts Stripe's signed invoice.paid to the public webhook route.
func deliverUserPay6Invoice(ctx context.Context, world *computeLedgerStripeFixture, eventId string, invoice controller.StripeEventInvoiceObject, created time.Time) {
	world.t.Helper()
	deliverUserPay6Event(ctx, world, eventId, "invoice.paid", invoice, created)
}

// Posts one signed event of Stripe's to the public webhook route.
func deliverUserPay6Event(ctx context.Context, world *computeLedgerStripeFixture, eventId string, eventType string, object any, created time.Time) {
	t := world.t
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"id": eventId, "object": "event", "type": eventType, "created": created.Unix(), "data": map[string]any{"object": object},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, world.apiOrigin()+"/pay/stripe", bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Stripe-Signature", computetest.FakeStripeSignature(server.NowUtc(), encoded, world.stripe.WebhookSecret()))
	response, err := world.apiClient().Do(request)
	if err != nil {
		t.Fatalf("deliver the signed event %s: %v", eventId, err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("deliver the signed event %s: HTTP %d", eventId, response.StatusCode)
	}
}

// Checks the billed window, the active transfer allowance and the revenue
// recorded for the first invoice after each signed delivery.
func requireUserPay6TeamInvoiceCredit(ctx context.Context, t testing.TB, order *userPay6TeamOrder, customerId string,
	start, anchor time.Time, grossCents int) server.Id {
	t.Helper()
	networkId := order.networkId
	paidNetwork, ok := model.GetStripeInvoiceNetworkId(ctx, order.invoiceId)
	subscription := model.GetLiveTeamSubscription(ctx, networkId)
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe)
	if !ok || paidNetwork != networkId || subscription == nil || subscription.SubscriptionId != order.subscriptionId ||
		subscription.CustomerId != customerId || !subscription.AnchorTime.Equal(anchor) || !subscription.StartTime.Equal(start) ||
		renewal == nil || renewal.TransactionId != order.invoiceId || !renewal.StartTime.Equal(start) || !renewal.EndTime.Equal(anchor) ||
		len(model.GetTeamSubscriptions(ctx, networkId)) != 1 {
		t.Fatal("the signed invoice did not leave one Team contract for the paid billing window")
	}
	if seats := model.GetTeamSeats(ctx, networkId, server.NowUtc()); seats.Paid != order.seats || seats.Waiting != 0 || seats.Fixed {
		t.Fatalf("the signed invoice of %d seats left %+v", order.seats, *seats)
	}
	var grant *model.TransferBalance
	for _, balance := range model.GetActiveTransferBalances(ctx, networkId) {
		switch balance.GrantKind {
		case model.GrantKindTeamCredit:
			t.Fatal("the unpriced transfer overage opened a Team credit line")
		case model.GrantKindTeam:
			if grant != nil {
				t.Fatal("the Team invoice left multiple active transfer grants")
			}
			grant = balance
		}
	}
	if grant == nil {
		t.Fatal("the Team invoice left no active transfer grant")
	}
	// each seat adds Pro's data for its part of the month
	data := userPay6SeatData(order.seats, start, anchor)
	grantEnd := anchor.Add(model.ProGrantGrace)
	if !grant.Pro || grant.StartBalanceByteCount != data || grant.NetRevenue != 0 ||
		!grant.StartTime.Equal(start) || !grant.EndTime.Equal(grantEnd) {
		t.Fatalf("the active Team grant had %d bytes, pro=%t, direct revenue=%d and window %s to %s, want %d bytes, pro=true, zero direct revenue and %s to %s",
			grant.StartBalanceByteCount, grant.Pro, grant.NetRevenue, grant.StartTime, grant.EndTime, data, start, grantEnd)
	}

	// The active balance view does not read subsidy revenue. Check the
	// grant's subsidy and the renewal's billed revenue at their ledger rows.
	var subsidy, booked model.NanoCents
	var renewalCount int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT subsidy_net_revenue_nano_cents FROM transfer_balance
			WHERE network_id = $1 AND balance_id = $2`, networkId, grant.BalanceId).Scan(&subsidy))
		server.Raise(conn.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(SUM(net_revenue_nano_cents), 0)::bigint FROM subscription_renewal
			WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4`,
			networkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe, order.invoiceId).Scan(&renewalCount, &booked))
	})
	// A cent is 10 million of the ledger's units. Team keeps 70% of what the
	// seats cost after the same fees used for a paid subscription.
	wantRevenue := model.NanoCents(grossCents) * 7_000_000
	if renewalCount != 1 || booked != wantRevenue || subsidy != wantRevenue {
		t.Fatalf("the Team invoice recorded %d renewal rows, billed net %d and grant subsidy %d, want one renewal and %d in each revenue field",
			renewalCount, booked, subsidy, wantRevenue)
	}
	return grant.BalanceId
}

// Uses FakeStripe for customer creation and script answers for only the new
// recurring routes. Every request ends within two private HTTP listeners.
func startUserPay6TeamStripe(world *computeLedgerStripeFixture, networkId server.Id, checkout chan<- url.Values, invoices chan map[string]any) *httptest.Server {
	return startUserPay6TeamOrderStripe(world, newUserPay6TeamOrder(networkId), checkout, invoices)
}

// startUserPay6TeamStripe for the seats and the ids of order.
func startUserPay6TeamOrderStripe(world *computeLedgerStripeFixture, order *userPay6TeamOrder, checkout chan<- url.Values, invoices chan map[string]any) *httptest.Server {
	mux := http.NewServeMux()
	proxy := httputil.NewSingleHostReverseProxy(world.route.fake)
	proxy.Transport = world.route.local
	mux.Handle("POST /v1/customers", proxy)
	write := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	for _, route := range []string{"GET /v1/checkout/sessions", "GET /v1/subscriptions", "GET /v1/subscriptions/search"} {
		mux.HandleFunc(route, func(w http.ResponseWriter, _ *http.Request) {
			write(w, map[string]any{"object": "list", "data": []any{}, "has_more": false})
		})
	}
	serveUserPay6Prices(mux)
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid fixture Checkout form", http.StatusBadRequest)
			return
		}
		select {
		case checkout <- r.PostForm:
		default:
			http.Error(w, "the fixture has one Checkout", http.StatusConflict)
			return
		}
		write(w, map[string]any{
			"id": userPay6StripeSession, "object": "checkout.session", "status": "open", "mode": "subscription", "ui_mode": "hosted",
			"url": "https://checkout.stripe.example/c/" + userPay6StripeSession, "metadata": map[string]string{"team": "1"},
			"client_reference_id": order.networkId.String(),
		})
	})
	mux.HandleFunc("GET /v1/invoices/"+order.invoiceId, func(w http.ResponseWriter, r *http.Request) {
		select {
		case invoice := <-invoices:
			invoices <- invoice
			write(w, invoice)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("GET /v1/subscriptions/"+order.subscriptionId, func(w http.ResponseWriter, _ *http.Request) {
		item := func(itemId string, priceId string, quantity int64) map[string]any {
			return map[string]any{"id": itemId, "object": "subscription_item", "quantity": quantity, "price": map[string]string{"id": priceId}}
		}
		items := []map[string]any{item(userPay6BaseItem, userPay6BasePrice, 1)}
		if furtherSeats := order.furtherSeats(); 0 < furtherSeats {
			items = append(items, item(userPay6SeatItem, userPay6SeatPrice, furtherSeats))
		}
		write(w, map[string]any{
			"id": order.subscriptionId, "object": "subscription", "status": "active",
			"metadata": map[string]string{"network_id": order.networkId.String(), "team": "1"},
			"items":    map[string]any{"object": "list", "data": items},
		})
	})
	return httptest.NewServer(mux)
}

// Supplies the provider's expanded short initial invoice, with a line for the
// first seats and one for the further. The event uses this fixture charge
// amount.
func userPay6Invoice(order *userPay6TeamOrder, customerId string, start, end time.Time, cents int) map[string]any {
	line := func(id string, priceId string, quantity int, amount int) map[string]any {
		return map[string]any{
			"id": id, "type": "subscription", "subscription": order.subscriptionId, "amount": amount, "quantity": quantity,
			"currency": "usd", "price": map[string]string{"id": priceId},
			"period": map[string]int64{"start": start.Unix(), "end": end.Unix()},
		}
	}
	furtherSeats := int(order.furtherSeats())
	furtherCents := cents * furtherSeats / (1 + furtherSeats)
	lines := []map[string]any{line("il_"+order.invoiceId+"_seats", userPay6BasePrice, 1, cents-furtherCents)}
	if 0 < furtherSeats {
		lines = append(lines, line("il_"+order.invoiceId+"_seat", userPay6SeatPrice, furtherSeats, furtherCents))
	}
	return map[string]any{
		"id": order.invoiceId, "object": "invoice", "status": "paid", "billing_reason": "subscription_create",
		"paid": true, "currency": "usd", "amount_paid": cents, "total": cents, "created": start.Unix(),
		"customer": map[string]any{"id": customerId, "object": "customer"},
		"subscription": map[string]any{
			"id": order.subscriptionId, "object": "subscription", "status": "active", "customer": customerId,
			"metadata": map[string]string{"network_id": order.networkId.String(), "team": "1"},
		},
		"lines": map[string]any{"object": "list", "data": lines},
	}
}
